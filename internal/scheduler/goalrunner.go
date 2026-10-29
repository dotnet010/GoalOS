// Package scheduler — GoalRunner v0.1.0。
// Goal 级调度器。管理 Goal 生命周期（Draft→Running→Completed/Failed）。
// 处理暂停/恢复/终止。调用 PipelineRunner.Run(graph)。
// per-Goal 单线程控制环——每个 Goal 状态转换在单一 goroutine 中串行。
//
// 设计依据：05 架构文档 §3.1、R276。

package scheduler

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
)

// GoalRunner 管理单个 Goal 的生命周期。
// per-Goal 单线程控制环。并发控制指令通过 Event Bus 核心状态通道同步串行化。
type GoalRunner struct {
	goal           Goal
	bus            *eventbus.EventBus
	store          *statestore.Store
	pipelineRunner *PipelineRunner
	goalAnchor     *GoalAnchorTracker

	mu         sync.Mutex
	state      GoalStatus
	waitReason string // H16: "approval"|"dependency"|"resource"

	// settle —— `GoalSettlementRequested` 的挂起槽位（S3b A 项缺口 1，2026-09-12）。
	// 事件 handler 只登记、不触碰状态；主循环在自己的 goroutine 内取用并走唯一入口。
	settle settleSlot

	// planFails —— 规划失败计数（S3b A 项缺口 2，2026-09-12）。
	// 依 `07:305`/`:1125`：GoalRunner 计数 `MissionGraphRejected` 达 3 次 ⇒ 发
	// `GoalNeedsReview(reason=plan_failed)`。handler 只计数+发布，**不触碰 state**。
	planFails planFailCounter
}

// WaitReason 类型安全常量 (H16)。
type WaitReason string

const (
	WaitApproval   WaitReason = "approval"
	WaitDependency WaitReason = "dependency"
	WaitResource   WaitReason = "resource"
)

// Goal 是 GoalRunner 的输入。
type Goal struct {
	ID           string
	Title        string
	Description  string
	ArtifactPath string // A4: 产出物目录路径
	State        string // A4: 当前 Goal 状态
}

// GoalOutputDir 返回 Goal 的产出物目录——**全仓唯一判定源**（§三-AW）。
//
// 规格依据：`07:291` 在 GoalCompleted payload 里注册 `artifact_path: string # ~/Goals/<目标名>/`
// （`05:609` / `05:3123` / `08:549` 三处同形：沙箱仅可见 `~/Goals/<目标名>/`）。
//
// **为何必须收成单一函数**：此前该公式在 `pipelinerunner.go:237` 内联一份，
// 而 GoalCompleted 载荷所需的路径**没有任何生产供数点** ⇒ 两处各写各的、契约必填字段恒空。
// 收成一处后，流水线（WorkspaceDir）与终态载荷（ArtifactPath）取的是**同一个值**。
func GoalOutputDir(goalID string) string {
	return os.Getenv("HOME") + "/Goals/" + goalID + "/output"
}

// GoalFromCreatedEvent 由 GoalCreated 事件构造 Goal —— **生产唯一创建入口**。
//
// **缺陷背景（§三-AW，2026-09-14）**：`cmd/goalos/main.go:195` 原先内联
// `Goal{ID: evt.GoalID, Title: …}` 字面量，**不含 ArtifactPath**；
// 而 `Goal.ArtifactPath` 全仓**再无第二个写入点** ⇒ 恒为空串
// ⇒ `GoalCompletedPayloadV2.Validate()`（`pkg/events/payload.go:277-279`
// 「`ArtifactPath` is required」）必失败 ⇒ `publishGoalCompleted` 返回 error
// ⇒ `finalizeGoal` 改判 Failed（`goalrunner_finalize.go:74-79`）
// ⇒ **`GoalCompleted` 在生产中永远发不出**（Completed 分支不可达）。
//
// **为何要收成函数而不是继续内联**：内联字面量**不可被测试逐字覆盖**——
// `finalizeGoal` 的既有测试**全部自填 `ArtifactPath`**，于是"测试全绿、生产必红"。
// 收成创建入口后，测试可直接驱动**生产的那一条创建路径**。
func GoalFromCreatedEvent(evt events.Event) Goal {
	return Goal{
		ID:           evt.GoalID,
		Title:        fmt.Sprint(evt.Payload["title"]),
		ArtifactPath: GoalOutputDir(evt.GoalID),
	}
}

// NewGoalRunner 创建 GoalRunner。
func NewGoalRunner(goal Goal, bus *eventbus.EventBus, store *statestore.Store, pr *PipelineRunner, ga *GoalAnchorTracker) *GoalRunner {
	return &GoalRunner{
		goal:           goal,
		bus:            bus,
		store:          store,
		pipelineRunner: pr,
		goalAnchor:     ga,
		state:          StatusDraft,
	}
}

// Execute 是 GoalRunner 的主入口——per-Goal 单线程控制环。
// 阻塞直到 Goal 达到终态（Completed/Failed）。
func (gr *GoalRunner) Execute() error {
	gr.setState(StatusRunning)

	// ── S3b A 项缺口 1（2026-09-12）：订阅「收尾评估信号」──────────────────
	// `GoalSettlementRequested` 是**信号**（非终态事件）：由主循环覆盖不到的触发源
	// （超时类）发出，本消费端**仅登记**，由主循环在自身 goroutine 内取用并走
	// **唯一入口** `finalizeGoal()`。契约见 `goalrunner_settlement.go`。
	if gr.bus != nil {
		if subID := gr.bus.SubscribeForGoal(gr.goal.ID, events.TypeGoalSettlementRequested,
			func(evt events.Event) error {
				trigger, _ := evt.Payload["trigger"].(string)
				reason, _ := evt.Payload["reason"].(string)
				return gr.handleGoalSettlementRequested(trigger, reason)
			}); subID != 0 {
			defer gr.bus.Unsubscribe(subID)
		}
		// 缺口 2：`MissionGraphRejected` → 计数 3 次 → `GoalNeedsReview(plan_failed)`
		// （`07:305`/`:1125` 明文；此前该链**从未建造**——本包无订阅、missionengine 直发 GoalFailed）。
		if subID := gr.bus.SubscribeForGoal(gr.goal.ID, events.TypeMissionGraphRejected,
			func(evt events.Event) error {
				reason, _ := evt.Payload["error"].(string)
				return gr.handleMissionGraphRejected(reason)
			}); subID != 0 {
			defer gr.bus.Unsubscribe(subID)
		}
	}

	// G1: 循环直到终态（Completed/Failed），含 Paused 恢复
	for gr.state != StatusCompleted && gr.state != StatusFailed {
		// ── 收尾信号处理（迭代边界；主循环 goroutine 内）──────────────────
		if done := gr.settleIfRequested(); done {
			return nil
		}
		// 加载最新 MissionGraph（可能因 REPLAN 而更新）
		// S1-7（2026-09-12）：改走 loadResumeState —— 必须**并入快照中的 PipelineState**，
		// 否则写侧落 snapshots/、读侧取 state.json，两路径不相交（见该函数注释）。
		state, err := gr.loadResumeState()
		if err != nil {
			return fmt.Errorf("goalrunner: load state: %w", err)
		}

		// 调用 PipelineRunner 执行 Action 原语管线
		result, err := gr.pipelineRunner.Run(gr.goal.ID, state)
		if err != nil {
			return fmt.Errorf("goalrunner: pipeline: %w", err)
		}

		switch result.Status {
		case PipelineCompleted:
			// ── S3b A 项「终态发布归一」（2026-09-12）────────────────────────────
			// **终态一律经唯一入口 `finalizeGoal`**（内部即 `terminalGate`，见
			// `goalrunner_finalize.go`）。原实现把「终态门 + 发布前置校验」内联在此，
			// 形成与其它路径**并存的第二套判据**——S3b 侦察已证实
			// `scheduler.go` 的两处 GoalCompleted 判据与主循环**互不一致**且**都不查产出物**。
			// 该性质由 `s3b_finalize_single_entry_test.go` 以 AST 全仓扫描锁定。
			_ = gr.finalizeGoal(TriggerPipelineCompleted, "")
			return nil

		case PipelineFailed:
			gr.setState(StatusFailed)
			gr.publishGoalFailed(result.Error)
			return nil

		case PipelineWaiting:
			// Wait 原语触发。保存 PipelineState 到 Snapshot
			gr.waitReason = result.WaitReason
			gr.savePipelineState(result.PipelineState)

			// 订阅唤醒事件并等待
			evt := gr.waitForWakeup(result)
			// G2: WaitTimeout→GoalFailed，不无限等待
			if evt.Type == "WaitTimeout" {
				gr.setState(StatusFailed)
				gr.publishGoalFailed("wait timeout: " + result.WaitReason)
				return nil
			}
			log.Printf("[GoalRunner] goal=%s woken by %s", gr.goal.ID, evt.Type)
			continue

		case PipelinePaused:
			// 用户暂停
			gr.setState(StatusPaused)
			gr.savePipelineState(result.PipelineState)
			gr.waitForResume()
			gr.setState(StatusRunning)
			continue
		}
	}
	return nil
}

// setState 更新 Goal 状态（线程安全）。
func (gr *GoalRunner) setState(s GoalStatus) {
	gr.mu.Lock()
	defer gr.mu.Unlock()
	gr.state = s
}

// State 返回当前 Goal 状态。
func (gr *GoalRunner) State() GoalStatus {
	gr.mu.Lock()
	defer gr.mu.Unlock()
	return gr.state
}

// loadResumeState 取**恢复用** state —— S1-7（2026-09-12）：并入快照中的 PipelineState。
//
// **规格依据（决定修复方向，不得反向修）**：
//   - `05:3370` 逐字：`state.json` ← 「投影状态。**可重建缓存**」
//   - `05:3371` 逐字：`snapshots/` ← 「……**PipelineState 作为 StateSnapshot 的字段持久化
//     （不作为独立文件）**」
//
// ⇒ PipelineState 的规范落点是**快照**，不是 state.json。故本函数 =「读投影 + 并入快照的
//
//	执行位置」。**不得**改用「让 `LoadState` 返回 PipelineState」的修法（违反 05:3371）。
//
// **缺陷背景（S1-7，K 顾问诊断，2026-09-12 复核仍在）**：`state.json` 的唯一生产写者
//
//	（`scheduler.go:314-316`）**只写 `NodeIDs`** ⇒ 单取 `LoadState` 必得
//	`PipelineState == nil` ⇒ `pipelinerunner.go:138` 的恢复分支**恒不可达** ⇒
//	「恢复能力」从未被任何一次真实运行触碰过。
func (gr *GoalRunner) loadResumeState() (*statestore.GoalState, error) {
	state, err := gr.store.LoadState(gr.goal.ID)
	if err != nil {
		return nil, err
	}
	// 快照缺席 / 读取失败 ⇒ **不阻断**（首跑无快照属正常）：PipelineState 保持 nil，
	// 由 `pipelinerunner.go:138` 走「首次执行」分支 —— 与既有语义一致。
	if snap, serr := gr.store.LoadLatestSnapshot(gr.goal.ID); serr == nil && snap != nil && snap.PipelineState != nil {
		state.PipelineState = snap.PipelineState
	}
	return state, nil
}

// savePipelineState 持久化 PipelineSnapshot 到 Snapshot。
// S'-12 改名映射表：执行位置快照唯一类型=statestore.PipelineSnapshot——
// 直接持久化（无跨包转换）。
func (gr *GoalRunner) savePipelineState(ps *statestore.PipelineSnapshot) error {
	state, err := gr.store.LoadState(gr.goal.ID)
	if err != nil {
		return fmt.Errorf("goalrunner: load state for snapshot: %w", err)
	}
	state.PipelineState = ps
	if err := gr.store.SaveSnapshot(gr.goal.ID, state); err != nil {
		return fmt.Errorf("goalrunner: save snapshot: %w", err)
	}
	// R-1376 双写契约可观测性：SaveSnapshot 以 LastAppliedSeq 命名快照文件，
	// 同一 seq 重写同名文件——消费方（契约测试/恢复路径）经 LoadLatestSnapshot
	// 读到的即是本次重写后的值。LastAppliedSeq 不在此递增（事件序号归
	// statestore.Append 唯一分配，R-1393）。
	log.Printf("[GoalRunner] goal=%s pipeline snapshot saved (wait_reason=%s timeout_at=%s)",
		gr.goal.ID, ps.WaitReason, ps.TimeoutAt)
	return nil
}

// waitForWakeup 等待外部唤醒事件。
// 订阅对应事件类型，阻塞直到事件到达或超时。
func (gr *GoalRunner) waitForWakeup(result *PipelineResult) events.Event {
	// R-1376 唤醒集闭合：订阅集并入拒绝族事件（非单一事件类型）
	eventTypes := wakeupEventSetForReason(result.WaitReason)
	ch := make(chan events.Event, 1)

	subIDs := make([]eventbus.SubscriptionID, 0, len(eventTypes))
	for _, eventType := range eventTypes {
		subID := gr.bus.SubscribeForGoal(gr.goal.ID, eventType, func(evt events.Event) error {
			ch <- evt
			return nil
		})
		subIDs = append(subIDs, subID)
	}
	defer func() {
		for _, subID := range subIDs {
			gr.bus.Unsubscribe(subID)
		}
	}()

	// 超时处理：Wait 不是永久阻塞。超时→返回 TimeoutEvent。
	// R-1376 唤醒集闭合：订阅必须建立后才允许超时计时生效——time.After 在 select
	// 求值时即创建计时器，若 goroutine 尚未完成 SubscribeForGoal 注册就已超时，
	// 后到的唤醒事件会丢失（已订阅但无人接收）。故先建立订阅，再以订阅完成时刻
	// 为基准计算剩余超时窗口。
	timeout := 5 * time.Minute
	if result.PipelineState != nil && result.PipelineState.TimeoutAt != "" {
		if t, err := time.Parse(time.RFC3339, result.PipelineState.TimeoutAt); err == nil {
			timeout = time.Until(t)
		}
	}
	if timeout < 0 {
		timeout = 0
	}

	select {
	case evt := <-ch:
		// R-1376/R-1379 wait_more 决策路径：UserDecisionReceived{decision:"wait_more"} 事件
		// 投递 GoalRunner——双重写=延长 governance 计时器+重写 PipelineState.TimeoutAt
		//（同一 approval_timeout 窗口）。
		if evt.Type == events.TypeUserDecisionReceived {
			// Event.Payload=map[string]interface{}（非 interface）——直接访问
			if decision, ok := evt.Payload["decision"].(string); ok && decision == "wait_more" {
				// 延长 PipelineState.TimeoutAt（同一 approval_timeout 窗口）
				if result.PipelineState != nil && result.PipelineState.TimeoutAt != "" {
					if t, err := time.Parse(time.RFC3339, result.PipelineState.TimeoutAt); err == nil {
						result.PipelineState.TimeoutAt = t.Add(gr.pipelineRunner.approvalTimeout).Format(time.RFC3339)
						// 双重写=延长+持久化（R-1376 双写契约——快照中 TimeoutAt 必须被重写）。
						// 持久化失败必须暴露——静默吞错违反 check-error-swallow，且 R-1376
						// "双写必须生效"要求失败可观测（写盘失败=契约未履行）。
						if err := gr.savePipelineState(result.PipelineState); err != nil {
							log.Printf("[GoalRunner] goal=%s wait_more snapshot persist failed: %v", gr.goal.ID, err)
						}
					}
				}
			}
		}
		return evt
	case <-time.After(timeout):
		log.Printf("[GoalRunner] goal=%s wait timeout after %v", gr.goal.ID, timeout)
		return events.Event{
			Type:   "WaitTimeout",
			GoalID: gr.goal.ID,
			Source: "goalrunner",
			Payload: map[string]interface{}{
				"wait_reason": gr.waitReason,
				"timeout":     timeout.String(),
			},
		}
	}
}

// waitForResume 等待用户恢复指令。
func (gr *GoalRunner) waitForResume() {
	ch := make(chan events.Event, 1)
	subID := gr.bus.SubscribeForGoal(gr.goal.ID, events.TypeGoalResumed, func(evt events.Event) error {
		ch <- evt
		return nil
	})
	defer gr.bus.Unsubscribe(subID)
	<-ch
}

// publishGoalCompleted 发布 GoalCompleted 事件。
// v0.2.2 W8 B15: Two-Phase Commit——Publish 前检查 events.jsonl 防止重复。
// 返回 error 时调用方**必须阻断终态**（W-07：原实现 Validate 失败降级为 map payload
// 继续发布 ⇒ 违规的 GoalCompleted 照发，终端仍显示"已完成"）。
func (gr *GoalRunner) publishGoalCompleted() error {
	// B15 Phase 1: 检查是否已发布（幂等保护）
	if state, err := gr.store.LoadState(gr.goal.ID); err == nil && state.InternalState == "completed" {
		log.Printf("[GoalRunner] GoalCompleted skipped: %s already completed in events.jsonl", gr.goal.ID)
		return nil
	}
	payload := GoalCompletedPayloadTyped{
		GoalID:       gr.goal.ID,
		ArtifactPath: gr.goal.ArtifactPath,
	}
	if err := payload.Validate(); err != nil {
		// W-07（2026-09-11）：**不再降级**。G5 的"回退 map payload 确保事件不丢失"以
		// 牺牲载荷契约为代价换取事件投递——但校验失败恰恰意味着该终态不正当（如
		// GoalState 冲突），此时"确保事件不丢失"等于**确保违规终态被记录**。
		// 改为向上返回 error，由 Execute 转 Failed 终态。
		return fmt.Errorf("GoalCompleted payload 校验失败: %w", err)
	}
	gr.bus.Publish(events.Event{
		Type:    events.TypeGoalCompleted,
		GoalID:  gr.goal.ID,
		Source:  "goalrunner",
		Payload: typedPayloadToMap(payload),
	})
	return nil
}

// terminalGate 终态门（W-07 · 兑现 05:872-911 `allEssentialCompleted() && artifactsNonEmpty()`）。
//
// 判据（缺一不得判完成）：
//  1. workspace 目录存在且可读
//  2. 目录内含**至少一个非零大小常规文件**（产出非空；空目录与全零字节均不算）
//  3. `ArtifactPath` 非空时**必须真实存在**（`os.Stat`）——原实现的 ArtifactPath 是
//     `fmt.Sprintf` 拼出来的字符串，全仓无一处校验其存在
//
// **边界（诚实标注，不夸大）**：05:872-911 的终态门为三合一的第三项「WAL 无未决断点」
// 属 WAL 真相层（B1/B2 线），本函数**不覆盖**——待 `VerifyWAL` 落地后接入（B1-2 已列）。
func (gr *GoalRunner) terminalGate() error {
	dir := gr.pipelineRunner.WorkspaceDir()
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("终态门拒绝：workspace 目录未设置，无法验证物理产物（05 §3.19.2）")
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("终态门拒绝：workspace 目录不可用 %s: %v", dir, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("终态门拒绝：读取 workspace 失败 %s: %w", dir, err)
	}
	nonEmpty := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, ierr := e.Info(); ierr == nil && info.Size() > 0 {
			nonEmpty++
		}
	}
	if nonEmpty == 0 {
		return fmt.Errorf("终态门拒绝：workspace 无有效产物（非零大小文件数=0）——" +
			"「动作全终局」不等于「目标完成」，不得判 Completed（05:872-911 artifactsNonEmpty）")
	}
	if ap := strings.TrimSpace(gr.goal.ArtifactPath); ap != "" {
		if _, serr := os.Stat(ap); serr != nil {
			return fmt.Errorf("终态门拒绝：ArtifactPath 不存在 %s: %v", ap, serr)
		}
	}
	return nil
}

// publishGoalFailed 发布 GoalFailed 事件（失败终态）。
// v0.2.2 W8 B15: Two-Phase Commit——Publish 前检查幂等。
func (gr *GoalRunner) publishGoalFailed(reason string) {
	// B15 Phase 2: 检查是否已发布（幂等保护）
	if state, err := gr.store.LoadState(gr.goal.ID); err == nil && state.InternalState == "failed" {
		log.Printf("[GoalRunner] GoalFailed skipped: %s already failed in events.jsonl", gr.goal.ID)
		return
	}
	payload := GoalFailedPayload{
		GoalID: gr.goal.ID,
		Reason: reason,
	}
	if err := payload.Validate(); err != nil {
		// G6: Validate 失败时回退到 map payload 确保事件不丢失
		log.Printf("[GoalRunner] GoalFailed typed payload validation failed: %v — falling back to map payload", err)
		gr.bus.Publish(events.Event{
			Type:    events.TypeGoalFailed,
			GoalID:  gr.goal.ID,
			Source:  "goalrunner",
			Payload: map[string]interface{}{"goal_id": gr.goal.ID, "reason": reason},
		})
		return
	}
	gr.bus.Publish(events.Event{
		Type:    events.TypeGoalFailed,
		GoalID:  gr.goal.ID,
		Source:  "goalrunner",
		Payload: typedPayloadToMap(payload),
	})
}

// wakeupEventSetForReason — 唤醒集闭合（R-1376——拒绝族入唤醒集）。
// 契约：waitForWakeup 订阅集并入拒绝族事件（ActionRejected/SecurityIncident/GoalNeedsReview/
// ActionCancelled）——拒绝族事件发布后 waitForWakeup 在超时前被唤醒（非静默超时）。
func wakeupEventSetForReason(reason string) []string {
	switch reason {
	case "approval":
		// 审批唤醒集=批准+拒绝族+wait_more 决策（R-1376 唤醒集闭合+R-1379 wait_more 投递）
		return []string{
			events.TypeUserApprovedAction,   // 批准
			events.TypeActionRejected,       // 拒绝（Governance 拒绝）
			events.TypeSecurityIncident,     // 安全事件（guard 族）
			events.TypeGoalNeedsReview,      // 需要审查（GoalNeedsReview）
			events.TypeActionCancelled,      // 取消（ActionCancelled）
			events.TypeUserDecisionReceived, // wait_more 决策（R-1379——wait_more 经事件投递 GoalRunner）
		}
	case "dependency":
		return []string{events.TypeActionCompleted}
	case "post_exec":
		// R-1594（会议 #247——05 §3.3 等待条件→唤醒事件映射表权威行；修正包任务 3.5）：
		// post_exec=等待 Action 执行结局——完成/失败/取消三结局+用户恢复 全部入集
		return []string{
			events.TypeActionCompleted,
			events.TypeActionFailed,
			events.TypeActionCancelled,
			events.TypeGoalResumed,
		}
	case "resource":
		return []string{events.TypeResourceAvailable}
	default:
		return []string{events.TypeGoalResumed}
	}
}
