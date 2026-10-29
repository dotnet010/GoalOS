// Package scheduler — PipelineRunner v0.2.2。
// Action 级执行引擎。对每个 Action 执行 Check→Exec→Decide 三原语管线。
// Wait 为 PipelineRunner 中间状态（非 Primitive）。Decide 路径收敛为 CONTINUE/ESCALATE。
//
// 设计依据：05 架构文档 §3.1、会议 #79 E1、会议 #107。
package scheduler

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/goalos/goalos/internal/errorcategory"
	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/governance"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
)

// PipelineStatus 是 PipelineRunner 的返回状态。
type PipelineStatus string

const (
	PipelineCompleted PipelineStatus = "completed"
	PipelineFailed    PipelineStatus = "failed"
	PipelineWaiting   PipelineStatus = "waiting"
	PipelinePaused    PipelineStatus = "paused"
)

// S'-12 改名映射表（会议 #200/R-1255，任务 3.26 完成态）:
//   - 原 scheduler.RunState → PipelineState 枚举（四值顺序按 D1: Check/Exec/Wait/Decide）
//   - 原 scheduler.ResumePrimitive → PipelinePrimitive 四值（补 exec——语义=重执行
//     该动作节点，R-1112）
//   - 原 scheduler.PipelineState（struct）→ 并入 statestore.PipelineSnapshot
//     （字段重叠合并——执行位置快照的唯一类型）
//
// Go 类型层唯一类型与别名关系：PipelineState 与 PipelinePrimitive 均为
// governance.PipelinePhase 四值枚举的别名（状态代数矩阵 Pipeline 维单一权威，
// R-1136/D1——无终态，循环性质）。
type (
	PipelineState     = governance.PipelinePhase // 状态机循环状态四值（check/exec/wait/decide）
	PipelinePrimitive = governance.PipelinePhase // 恢复原语四值（补 exec——R-1112 重执行）
)

const (
	StateCheck  = governance.PipelineCheck
	StateExec   = governance.PipelineExec
	StateWait   = governance.PipelineWait
	StateDecide = governance.PipelineDecide
)

// PipelinePrimitive 四值恢复原语（S'-12——原 ResumePrimitive 三值并入四值枚举）。
const (
	ResumeFromCheck  = governance.PipelineCheck
	ResumeFromExec   = governance.PipelineExec // 补 exec——语义=重执行该动作节点（R-1112）
	ResumeFromDecide = governance.PipelineDecide
	ResumeFromWait   = governance.PipelineWait
)

// PipelineResult 是 PipelineRunner.Run() 的返回值。
// PipelineState 字段类型=S'-12 改名后唯一类型 statestore.PipelineSnapshot。
type PipelineResult struct {
	Status        PipelineStatus
	Error         string
	WaitReason    string
	PipelineState *statestore.PipelineSnapshot
}

// CheckResult 是 Check 原语的返回结果。
type CheckResult string

const (
	CheckPASS   CheckResult = "PASS"
	CheckWARN   CheckResult = "WARN"
	CheckBLOCK  CheckResult = "BLOCK"
	CheckREJECT CheckResult = "REJECT"
)

// DecidePath 是 Decide 原语的路径选择。
type DecidePath string

const (
	DecideCONTINUE DecidePath = "CONTINUE"
	DecideESCALATE DecidePath = "ESCALATE"
	// H3: RETRY/REPLAN/ABORT 已废除（会议 #107）
)

// PipelineRunner 是 Action 级执行引擎（v0.1.0 重写）。
type PipelineRunner struct {
	bus        *eventbus.EventBus
	store      *statestore.Store
	state      *statestore.PipelineSnapshot
	multiLLM   *MultiLLMVerifier
	retryCount map[string]int
	// ⚠️ `wakeupCh chan struct{}`（原 `// R-765: Wait 唤醒通道`）**已于 2026-09-12 物理删除**。
	// 依据：**零生产发送方**（全库仅此字段声明 + `NewPipelineRunner` 的 make + 一处接收
	// `case <-pr.wakeupCh`，**无任何 send**）⇒ 该 `case` 分支**自建成起即不可达**，
	// 属铁律 5「完整实现 + 零调用」形态。接线需先定义「什么事件应唤醒 Pre-Exec Wait」，
	// 而 `05 §3.3` 两张唤醒表（含 R-1594 **权威表**「代码对齐本表，drift=缺陷」：approval /
	// post_exec / dependency / resource / default）**均无 CheckBLOCK/Pre-Exec 行** ⇒ 触发条件
	// 规格未定义，不在本次修复成本内 ⇒ 按铁律 5 取「删除」而非「接线」。
	// **遗留义务（已登记待裁）**：R-765 原文含「Check BLOCK→Wait→**重新 Check**→Exec」，
	// 删除后该转换在代码中无载体 ⇒ R-765 该句需经决议修订或另立工单（见 PROGRESS.md）。
	pluginCache   *PluginCache      // R-737: Fan-Out 本地 Plugin cache
	actionCodeMu  sync.RWMutex      // ActionCompleted 各发布方与 Check 共用同一把锁
	actionCode    map[string]string // CR-K3: actionID→code for MultiLLM check
	workspaceDir  string            // R-837: Goal workspace output dir
	currentGoalID string            // R-840: 当前 Goal ID
	// approvalTimeout 是 Wait 状态的最长等待时长（R-1384/R-1343: 单一计时权威）。
	// 来源：policy.approval_timeout 配置（daemon.yaml），与 Governance 审批超时同源。
	// Daemon 构造时经 SetApprovalTimeout 注入；缺省 300s。
	approvalTimeout time.Duration

	// ── W-09d：Check 原语 Gate 评估的**输入面**（2026-09-12）────────────────
	//
	// `gateSpecProvider` 提供 Action 关联的 `GateSpec[]`（`05:1109` `[MUST]` 输入形态）；
	// `gateResolver` 把 GateSpec 绑定到 Gate 实现（`05:2030-2033` 的评估者归属）。
	//
	// ⚠️ **两者缺省均为 nil ⇒ 生产环境列表恒为空**——`GateSpec[]` 的**产出侧**
	// （`FlowTemplate → FlowComposer → 嵌入 MissionGraph 节点`）**尚未建造**（M-20：
	// `GraphNode` 无 Gate 字段、`FlowComposer` 不产出 GateSpec）。**空列表语义见 B-04**：
	// ESCALATE，**不得判 PASS**——即本字段缺省时 check() **不会**放行任何 Action。
	// 这是**有意**的 fail-closed 中间态（PM 裁定 2026-09-12），非缺陷。
	gateSpecProvider GateSpecProvider
	gateResolver     GateResolver

	// allowUngatedUntilM20 —— **B-04 甲**显式降级开关（2026-09-12 PM 裁定）。
	// 缺省 false ⇒ 空 GateSpec 一律 REJECT（B-04：ESCALATE）。详见 `b04_alpha.go`。
	// ⚠️ **到期条件 = M-20 完成**——届时本字段与 check() 内的放行分支必须移除或改为恒拒绝。
	allowUngatedUntilM20 bool

	// execReqs —— `RequestExecution` 的 Post 守卫（S3a，2026-09-12）。
	// ⚠️ **结构体字段形态的可变集合**——A11/A12 的同一形态（`naked_map` 覆盖不到）。
	// 其**自带锁**，理由与设计见 `exec_primitive.go` 的 `execRequestRegistry`。
	execReqs execRequestRegistry
}

// GateSpecProvider —— Action 关联 `GateSpec[]` 的来源（W-09d 消费面接缝）。
//
// 与 `GateResolver`（gate_loop.go）同属"规格定义了两端、未定义绑定"处的**显式适配位**：
// `05:1109` 规定 Check 原语输入 GateSpec 列表，而产出侧（M-20）尚未建造 ⇒
// 生产实现留待 M-20；本接缝使其可在测试中注入，且**不引入新的默认放行**。
type GateSpecProvider func(goalID, actionID string) []missionengine.GateSpec

// SetGateInputs 注入 Gate 评估的输入面。**未注入 ⇒ 列表为空 ⇒ 不放行**（见 B-04）。
func (pr *PipelineRunner) SetGateInputs(provider GateSpecProvider, resolver GateResolver) {
	pr.gateSpecProvider = provider
	pr.gateResolver = resolver
}

// NewPipelineRunner 创建 PipelineRunner。
// R-836: 订阅 ActionCompleted——提取产出代码注入 actionCode 供 MultiLLM Check 验证。
func NewPipelineRunner(bus *eventbus.EventBus, store *statestore.Store) *PipelineRunner {
	pr := &PipelineRunner{
		bus:             bus,
		store:           store,
		approvalTimeout: 300 * time.Second, // R-1384: 缺省 300s（policy.approval_timeout）
		retryCount:      make(map[string]int),
		pluginCache:     NewPluginCache(),
		actionCode:      make(map[string]string),
	}
	// R-836: 订阅 ActionCompleted——提取代码产出供下一轮 MultiLLM 验证
	bus.Subscribe(events.TypeActionCompleted, func(evt events.Event) error {
		if actionID, ok := evt.Payload["action_id"].(string); ok && actionID != "" {
			if output, ok := evt.Payload["output"].(string); ok && output != "" {
				pr.actionCodeMu.Lock()
				pr.actionCode[actionID] = output
				pr.actionCodeMu.Unlock()
			}
		}
		return nil
	})

	// ── S3b C 项第 2 步（2026-09-12）：**生产接入 `RequestExecution`** ─────────
	//
	// **为何在此订阅**：`RequestExecution` 是 **PipelineRunner** 的方法
	// （`07:410` Publisher=PipelineRunner），而它需要 ActionApproved 的**全部 9 值**；
	// PM 裁定要求「**从调用方已持有的 ActionApproved payload 透传**」——`PipelineRunner`
	// 原先不持有该载荷 ⇒ 本订阅即"持有它的那个处理点"（**不新建元数据源**）。
	//
	// ⚠️ **本步与"删除 PluginRunner 旧订阅 + `exec()` 退休"必须同批**（PM 三步顺序）：
	//    只要旧订阅还在，就会同时存在「PluginRunner 直接执行」与「本路径派发 → PluginRunner
	//    订阅 `ActionExecutionRequested` 执行」两条有效路径 ⇒ **立项事故形态**。
	//    故二者在同一改动集内一并落地，中间不保留任何可运行状态。
	bus.Subscribe(events.TypeActionApproved, func(evt events.Event) error {
		pr.requestExecutionFromApproved(evt)
		return nil
	})
	return pr
}

// Run 执行 MissionGraph 的 Action 原语管线。
// v0.2.0 W1: 统一为状态机版本 StateMachineRun。删除旧的线性 executePrimitivePipeline。
// 返回 PipelineResult 保持与 GoalRunner 的接口兼容。
func (pr *PipelineRunner) Run(goalID string, state *statestore.GoalState) (*PipelineResult, error) {
	pr.currentGoalID = goalID // R-840: 供 publishVerdict 使用
	if state.PipelineState != nil {
		// S'-12: 执行位置快照唯一类型=statestore.PipelineSnapshot——直接复制（无跨包转换）。
		pr.state = state.PipelineState
		log.Printf("[PipelineRunner] goal=%s resumed from %s primitive at node %s",
			goalID, pr.state.ResumePrimitive, pr.state.ResumePoint)
	} else {
		pr.state = &statestore.PipelineSnapshot{}
	}

	// 恢复路径
	if PipelinePrimitive(pr.state.ResumePrimitive) == ResumeFromWait {
		return pr.wait(goalID, pr.state.WaitReason)
	}
	if PipelinePrimitive(pr.state.ResumePrimitive) == ResumeFromDecide {
		return pr.decide(goalID, "", nil)
	}

	// 获取下一个待执行 Action
	currentAction := pr.getNextAction(goalID, state)
	if currentAction == "" {
		// ── 空计划 ≠ 已完成（2026-09-11 假成功修复——PM 指令「双重验收断言：无未决断点」）──
		// getNextAction 返回 "" 有两义，调用方必须区分：
		//   ① 全部已规划节点均完成        → 真终态 Completed
		//   ② **根本没有任何节点**（计划失败 / MissionGraph 被拒 / 空图）
		//      → 此前静默落 ①，致「规划失败」被上报为「目标已完成」——
		//        实机实证：Agent.Plan ❌（MissionGraph 无节点）+ MissionGraphRejected 事件
		//        之后仍发 GoalCompleted / status=已完成，而产物根本未生成、actions_total=0。
		// 违反项目首则「失败即诚实失败」——空计划必须 fail-closed，不得冒充成功。
		if len(state.NodeIDs) == 0 && state.NodeID == "" {
			return &PipelineResult{
				Status: PipelineFailed,
				Error:  fmt.Sprintf("pipelinerunner: goal=%s 无任何可执行节点（计划生成失败或 MissionGraph 被拒）——空计划不得判为完成", goalID),
			}, nil
		}
		return &PipelineResult{Status: PipelineCompleted}, nil
	}

	// R-837: 设置 workspace 目录供 MultiLLM 读文件
	pr.workspaceDir = GoalOutputDir(goalID) // §三-AW：与 GoalCompleted 载荷同源（唯一判定源）
	// v0.2.0 W1: 使用状态机循环（Check→Wait→Exec→Decide）
	logProgress(goalID, "Check", "evaluating action: "+currentAction)
	ctx := context.Background()
	result := pr.StateMachineRun(ctx, goalID, currentAction)

	switch result.Status {
	case PipelineCompleted:
		return &PipelineResult{Status: PipelineCompleted}, nil
	case PipelineFailed:
		return &PipelineResult{Status: PipelineFailed, Error: result.Error}, nil
	case PipelineWaiting:
		// P10+P11: WaitReason 和 ResumePrimitive 从 StateMachineResult 提取
		waitReason := "approval"
		resumeFrom := ResumeFromCheck
		if len(result.PendingWaits) > 0 {
			if result.PendingWaits[0].Type == "post_exec" {
				resumeFrom = ResumeFromDecide // post-exec wait→从 Decide 恢复
			}
			waitReason = result.PendingWaits[0].Type
		}
		return &PipelineResult{
			Status:     PipelineWaiting,
			WaitReason: waitReason,
			PipelineState: &statestore.PipelineSnapshot{
				ResumePrimitive:  string(resumeFrom),
				PendingActionIDs: []string{currentAction},
			},
		}, nil
	default:
		return nil, fmt.Errorf("pipelinerunner: unknown state from StateMachineRun: %v", result.Status)
	}
}

// check 评估 Action 的准入条件。v0.1.1 重写：集成 MultiLLMVerifier。
// check 评估 Action 的准入条件（Pre-Exec Gate）。
// R-840: MultiLLM 代码审查已移到 decide()——Check 只做准入检查。
// v0.3.0 fix (C1): 检查 Action 是否已经过 Governance 审批。
func (pr *PipelineRunner) check(actionID string, code ...string) CheckResult {
	// 基础校验：actionID 非空
	if actionID == "" {
		return CheckREJECT
	}
	// 检查 Governance 审批状态——从 store 中确认 ActionApproved 已发布
	if pr.store != nil {
		state, err := pr.store.LoadState(pr.currentGoalID)
		if err == nil && state != nil {
			// 检查 ApprovalPending——若挂起则 BLOCK，等待审批
			if state.ApprovalPending {
				log.Printf("[PipelineRunner] check: action=%s approval pending — BLOCK", actionID)
				return CheckBLOCK
			}
			// 检查是否已完成（幂等保护）
			for _, id := range state.CompletedNodes {
				if id == actionID {
					return CheckPASS
				}
			}
		}
	}
	// ── W-09d 切换（2026-09-12）：Check 原语**真的评估 Gate 列表** ──────────────
	//
	// **被替换的原实现**（逐字）：`// R-839: Scheduler/Governance 已通过 ActionApproved → Check PASS`
	// 后接**无条件** `return CheckPASS`。那行把「Governance 已审批」当成「准入判定通过」——
	// 而 `05:1109-1123` 的 Check 最小行为契约要求的是**逐 Gate 评估**，与审批是两回事。
	// 该行同时是 P-01 预期红的唯一红因（`releasecheck` architecture-contracts 判据
	// 「顶层无条件 return CheckPASS」）。
	specs := []missionengine.GateSpec(nil)
	if pr.gateSpecProvider != nil {
		specs = pr.gateSpecProvider(pr.currentGoalID, actionID)
	}
	if len(specs) == 0 {
		// ── B-04 甲：显式降级开关（默认关闭）──────────────────────────────
		// 关（缺省）：ESCALATE——无 Gate 即无验证，不得静默放行。
		// ⚠️ **不得**在此无条件返回 CheckPASS——那正是 B-04 逐字点名的
		//    「换一层皮的 return CheckPASS」。
		if pr.allowUngatedUntilM20 {
			// 开：放行，但**必须**发独立事件（甲③），不得与正常 PASS 共用事件类型/日志形态。
			// 日志前缀刻意与正常路径不同（GATE_BYPASSED_BY_OVERRIDE）。
			log.Printf("[PipelineRunner] check: action=%s GATE_BYPASSED_BY_OVERRIDE —— 空 GateSpec 经 %s 放行（到期=%s）",
				actionID, B04AlphaConfigKey, B04AlphaExpiresWhen)
			pr.publishGateBypassedByOverride(pr.currentGoalID, actionID)
			return CheckPASS
		}
		// 关：此处返回 REJECT，由状态机经 Decide 输出 ESCALATE ⇒ HumanInterventionRequested
		// （W-09e / `05:1230`）。
		log.Printf("[PipelineRunner] check: action=%s 关联 GateSpec 列表为空 —— 不放行（B-04 裁定 ESCALATE）", actionID)
		return CheckREJECT
	}

	eval, err := EvaluateGates(context.Background(),
		Action{ID: actionID, NodeID: actionID}, nil, specs, pr.gateResolver)
	if err != nil {
		// 评估失败（含 GateSpec 不可解析 / Gate 返回 error / 状态越域）⇒ **不可据此放行**。
		log.Printf("[PipelineRunner] check: action=%s Gate 评估失败 —— 不放行: %v", actionID, err)
		return CheckBLOCK
	}
	if perr := PublishGateEvaluated(pr.bus, pr.currentGoalID, actionID, eval); perr != nil {
		// 发布失败 ⇒ 同不可放行：零记账的准入=不可审计的准入。
		log.Printf("[PipelineRunner] check: action=%s GateEvaluated 发布失败 —— 不放行: %v", actionID, perr)
		return CheckBLOCK
	}
	return gateStatusToCheckResult(eval.Status)
}

// gateStatusToCheckResult —— Gate 聚合状态 → CheckResult（两域同名，逐值显式映射）。
//
// 显式 switch 而非类型转换：**未列举的取值一律不放行**（返回 BLOCK），
// 防「新增一个 Gate 状态值 ⇒ 静默落到 default 当成通过」。
func gateStatusToCheckResult(status string) CheckResult {
	switch status {
	case GateStatusPASS:
		return CheckPASS
	case GateStatusWARN:
		return CheckWARN
	case GateStatusBLOCK:
		return CheckBLOCK
	case GateStatusREJECT:
		return CheckREJECT
	}
	log.Printf("[PipelineRunner] check: 未知 Gate 聚合状态 %q —— 不放行", status)
	return CheckBLOCK
}

// ── `exec()` 已删除（S3b C 项第 3 步「死代码退休」，2026-09-12）──────────────
//
// **被删除的原实现**（逐字）：
//
//	// exec 标记 Action 进入执行阶段，发布 ActionStarted 事件。
//	func (pr *PipelineRunner) exec(goalID string, actionID string) error {
//		log.Printf("[PipelineRunner] goal=%s action=%s: executing", goalID, actionID)
//		if pr.bus != nil {
//			pr.bus.Publish(events.Event{Type: events.TypeActionStarted, GoalID: goalID,
//				Source: "pipelinerunner", Payload: map[string]interface{}{"action_id": actionID}})
//		}
//		return nil
//	}
//
// **为何删**（三重依据，逐字核对）：
//  1. `1-plan` S3b 第 3 项：「**删死代码**」；且 `07:411` 逐字注册「`requestExecution()`
//     （**原名 `exec()`**）」⇒ 其职责已由 `RequestExecution` 承接。
//  2. **零生产调用点**（删除前全仓唯一调用方是契约测试）⇒ 触铁律 5。
//  3. **发布者越权**：它发布 `ActionStarted`，而 `07:510-511` 逐字规定
//     **Publisher = Plugin Runner**。⇒ **原地迁移**至 PluginRunner（PM 裁定**方案二**），
//     见 `pluginrunner.executeForEvent`——**先迁移、后退休**，中间不存在"零发布者"空档。
//
// **先例乙两步（§4.0.7）**：
//   · 步骤 1 核对处置原文 —— 见上三重依据；
//   · 步骤 2 断言数量前后对比 —— 删除前 `exec()` 断言 **1 处**
//     （`pipelinerunner_statemachine_contract_test.go` 的 `TestContract_Exec_NilBus_NoPanic`），
//     删除后 **0 处**；该用例按先例乙形制（`t.Skip` + 断言体转注释）处置，**不删除用例记录**。

// logProgress 输出用户可见的进度日志（CR-J1）。
func logProgress(goalID, stage, detail string) {
	log.Printf("[PipelineRunner] goal=%s | %s | %s", goalID, stage, detail)
}

// wait 进入等待状态。保存 PipelineState 并返回 WAITING。
func (pr *PipelineRunner) wait(goalID string, reason string) (*PipelineResult, error) {
	pr.state.ResumePrimitive = string(ResumeFromDecide)
	pr.state.WaitReason = reason
	// R-1384/R-1343: 计时单一权威——读 policy.approval_timeout（SetApprovalTimeout 注入），
	// 不再硬编码 5min。GoalRunner.waitForWakeup 依据 TimeoutAt 计算实际等待时长。
	pr.state.TimeoutAt = time.Now().Add(pr.approvalTimeout).Format(time.RFC3339)

	pr.bus.Publish(events.Event{
		Type:   events.TypePipelinePaused,
		GoalID: goalID,
		Source: "pipelinerunner",
		Payload: map[string]interface{}{
			"wait_reason": reason,
			"timeout_at":  pr.state.TimeoutAt,
		},
	})

	return &PipelineResult{
		Status:        PipelineWaiting,
		WaitReason:    reason,
		PipelineState: pr.state,
	}, nil
}

// decide 决策下一步（R-840: MultiLLM 同步验证集成）。
func (pr *PipelineRunner) decide(goalID string, actionID string, execErr error) (*PipelineResult, error) {
	if execErr != nil {
		path := ClassifyError(execErr)
		return pr.decidePath(goalID, actionID, path, execErr.Error())
	}
	// R-840: Exec 成功→MultiLLM 代码审查（同步，Decide 阶段）
	if pr.multiLLM != nil {
		code := readWorkspaceCode(pr.workspaceDir)
		if code == "" {
			// W-07（2026-09-11）：**无物理产物 ⇒ 不得判 CONTINUE**。
			// 旧实现把"读不到内容"直接当作"无需验证 ⇒ 继续 ⇒ 判成功"——即 05 §3.19.2
			// 「物理产物校验」被静默跳过（P6 状态位撒谎的代码侧同型）。
			// 新判据：workspace 无有效产物 ⇒ ESCALATE（升级链，不静默继续）。
			log.Printf("[PipelineRunner] goal=%s action=%s: workspace 无有效产物 ⇒ ESCALATE（W-07 物理产物门）", goalID, actionID)
			return pr.decidePath(goalID, actionID, DecideESCALATE,
				"verification_no_artifact: workspace 无有效产物（目录为空/不存在/全部零字节）——物理产物校验不得跳过")
		}
		{
			log.Printf("[PipelineRunner] MultiLLM sync verify: action=%s code_len=%d", actionID, len(code))
			verdict, err := pr.multiLLM.Verify(code, actionID)
			if err == nil {
				pr.publishVerdict(actionID, verdict)
				switch {
				case verdict.QuorumUnmet:
					// R-1595 规则(1)：有效票<quorum(2)——不静默继续（verification_quorum_unmet——
					// GoalNeedsReview 事件链全量接线=GoalRunner 侧后续窗口；当前=升级链留痕）
					return pr.decidePath(goalID, actionID, DecideESCALATE, "verification_quorum_unmet: 多模型验证有效票不足")
				}
				switch verdict.Result {
				case "FAIL":
					return pr.decidePath(goalID, actionID, DecideESCALATE, "multi_llm_fail: code review failed") // REPLAN
				case "DIVERGENCE":
					// R-1595 规则(3)：含 FAIL 非全 FAIL=分歧→人工裁定（不静默继续——
					// GoalNeedsReview 事件链全量接线=GoalRunner 侧后续窗口）
					return pr.decidePath(goalID, actionID, DecideESCALATE, "multi_llm_divergence: 验证结论分歧需人工裁定")
				case "WARN":
					return pr.decidePath(goalID, actionID, DecideCONTINUE, "multi_llm_warn")
				default: // PASS（含 degraded——覆盖降低已在 verdict 留痕+事件载荷）
					return pr.decidePath(goalID, actionID, DecideCONTINUE, "")
				}
			}
			log.Printf("[PipelineRunner] MultiLLM verify error: %v", err)
		}
	}
	return pr.decidePath(goalID, actionID, DecideCONTINUE, "")
}

// publishVerdict 发布 MultiLLM 裁决结果（R-840）。
func (pr *PipelineRunner) publishVerdict(actionID string, verdict *Verdict) {
	if pr.bus == nil {
		return
	}
	// R-840: 发布完整裁决——含各 Provider 个体意见
	votes := make([]map[string]interface{}, len(verdict.Votes))
	for i, v := range verdict.Votes {
		votes[i] = map[string]interface{}{
			"provider":  v.Provider,
			"model":     v.Model,
			"vote":      v.Vote,
			"reasoning": v.Reasoning,
		}
	}
	pr.bus.Publish(events.Event{
		Type:   "MultiLLMVerificationCompleted",
		Source: "pipelinerunner",
		GoalID: pr.currentGoalID,
		Payload: map[string]interface{}{
			"action_id": actionID,
			"verdict":   verdict.Result,
			"score":     verdict.WeightedScore,
			"consensus": verdict.Consensus,
			"votes":     votes,
			// R-1595：TIMEOUT 票/degraded/quorum 留痕（07 §4.14 v1.2 字段族）
			"degraded":     verdict.Degraded,
			"quorum_unmet": verdict.QuorumUnmet,
		},
	})
}

// decidePath 发布 DecidePathSelected 事件并返回对应 PipelineResult。
func (pr *PipelineRunner) decidePath(goalID string, actionID string, path DecidePath, reason string) (*PipelineResult, error) {
	// P16: nil bus guard
	if pr.bus != nil {
		pr.bus.Publish(events.Event{
			Type:   events.TypeDecidePathSelected,
			GoalID: goalID,
			Source: "pipelinerunner",
			Payload: map[string]interface{}{
				"action_id": actionID,
				"path":      string(path),
				"reason":    reason,
			},
		})
	}

	switch path {
	case DecideCONTINUE:
		return &PipelineResult{Status: PipelineCompleted}, nil
	case DecideESCALATE:
		if pr.bus != nil {
			pr.bus.Publish(events.Event{
				Type:   events.TypeHumanInterventionRequested,
				GoalID: goalID,
				Source: "pipelinerunner",
				// payload 键**逐字对齐** `07:577-583` 注册 schema，亦即 B-04 乙 消费端
				// （`cmd/goalos/main.go:537-544`）实际读取的四个键。
				//
				// **被替换的原实现**（逐字）：`{"action_id": actionID, "reason": reason}`
				// ⇒ `failed_action_id` 键缺失 ⇒ 消费端 `fmt.Sprint(evt.Payload["failed_action_id"])`
				// 得**字面量 `"<nil>"`**（非空 ⇒ 连 `Validate()` 都拦不住）⇒ 登记出一条
				// **失败 Action 标识为垃圾值**的介入项＝人工侧**看得到、追不了**——
				// 即 B-04 乙 想修的「追不了」在**发布侧**原样残留。Finding 1 同刀修复。
				Payload: map[string]interface{}{
					"goal_id":              goalID,
					"failed_action_id":     actionID,
					"new_session_attempts": 0, // 本路径未走新 Session 重做（那是 ErrorTemporary 分支）
					"reason":               reason,
					"resume_options":       []string{"继续等待", "ESCALATE"}, // R-800 / `07:582`
				},
			})
		}
		return &PipelineResult{Status: PipelineFailed, Error: reason}, nil
	default:
		return nil, fmt.Errorf("pipelinerunner: unknown decide path: %s", path)
	}
}

// publishCheckPerformed 发布 CheckPerformed 事件。
func (pr *PipelineRunner) publishCheckPerformed(goalID string, actionID string, result CheckResult) {
	if pr.bus == nil {
		return // R-815: nil bus tolerated for test environments
	}
	pr.bus.Publish(events.Event{
		Type:   events.TypeCheckPerformed,
		GoalID: goalID,
		Source: "pipelinerunner",
		Payload: map[string]interface{}{
			"action_id": actionID,
			"result":    string(result),
		},
	})
}

func (pr *PipelineRunner) requiresWait(goalID string, actionID string) bool {
	// v0.2.0 W1 fix: nil guard for store
	if pr.store == nil {
		return false
	}
	// v0.2.0 audit fix: 从 GoalState 检查是否有待审批 Action
	state, err := pr.store.LoadState(goalID)
	if err != nil {
		return false
	}
	if state.ApprovalPending {
		return true
	}
	// 检查 PipelineState 中是否有等待中的 Action
	if state.PipelineState != nil {
		for _, id := range state.PipelineState.PendingActionIDs {
			if id == actionID {
				return true
			}
		}
	}
	return false
}

func (pr *PipelineRunner) getNextAction(goalID string, state *statestore.GoalState) string {
	// P22: nil guard
	if state == nil {
		return ""
	}
	// R-839: 多节点支持——遍历 NodeIDs
	if len(state.NodeIDs) > 0 {
		for _, nid := range state.NodeIDs {
			if !containsStr(state.CompletedNodes, nid) {
				return nid
			}
		}
		log.Printf("[PipelineRunner] goal=%s: all %d nodes completed", goalID, len(state.NodeIDs))
		return ""
	}
	// 向后兼容：单 NodeID
	if state.NodeID != "" && !containsStr(state.CompletedNodes, state.NodeID) {
		return state.NodeID
	}
	return ""
}

func containsStr(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

// readWorkspaceCode 读取 workspace 产出目录中的**全部常规文件**（R-837 MultiLLM 验证；W-07 重写）。
//
// 2026-09-11 W-07 重写——原实现为：
//
//	if e.IsDir() || !strings.HasSuffix(e.Name(),".js") && !...(".html") && !...(".css") { continue }
//
// 即**只读三个扩展名**。后果：交付 `.go`/`.py`/`.md`/`.json`/`.txt` 等类型的目标，
// 本函数恒返回 `""`，而上游 `decide()` 的判据正是 `if code != ""` ⇒ **验证必然跳过、
// 必然判成功**。这是 P6「状态位撒谎」在代码侧的同型：以"读不到"冒充"无问题"。
// 依据 05 §3.19.2「Action 完成 = 逻辑 Commit（WAL）+ **物理产物校验**（沙箱结果）
// +审计事件」——"物理产物校验"**无语言/扩展名限定**，白名单本身即偏离规格。
//
// **非零大小校验**（PM 明确保留项）：跳过零字节文件——空文件不构成有效产物，
// 若把它算作产物，"创建空文件即算完成"会重新打开同一类假成功。
func readWorkspaceCode(workspaceDir string) string {
	entries, err := os.ReadDir(workspaceDir)
	if err != nil {
		return ""
	}
	var buf strings.Builder
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() == 0 {
			continue // 非零大小：零字节不算产物
		}
		data, err := os.ReadFile(filepath.Join(workspaceDir, e.Name()))
		if err != nil || len(data) == 0 {
			continue
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	return buf.String()
}

// WorkspaceDir 返回当前 Goal 的产出目录（W-07：供 GoalRunner 终态门做物理产物校验）。
func (pr *PipelineRunner) WorkspaceDir() string { return pr.workspaceDir }

// SetMultiLLM 设置多模型验证器（v0.1.1）。
func (pr *PipelineRunner) SetMultiLLM(v *MultiLLMVerifier) { pr.multiLLM = v }

// SetApprovalTimeout 设置 Wait 最长等待时长（R-1384/R-1343: 单一计时权威）。
// 由 Daemon 在构造 PipelineRunner 时注入 cfg.Policy.ApprovalTimeout；
// 未注入时缺省 300s。与 Governance 审批超时（gov.SetApprovalTimeout）同源。
func (pr *PipelineRunner) SetApprovalTimeout(d time.Duration) {
	if d > 0 {
		pr.approvalTimeout = d
	}
}

// ─── Week 0 框架基础设施 F3+F5: CategorizedError 路由 + Validatable 集成 ───

// ClassifyError 读取 CategorizedError.Category()→返回 DecidePath（R-771）。
// ErrorTemporary→内部重试（新 Session），其他→ESCALATE。
// 非 CategorizedError→默认 ErrorFatal。
func ClassifyError(err error) DecidePath {
	// P23: nil error → CONTINUE（无错误，无需决策）
	if err == nil {
		return DecideCONTINUE
	}
	cat := errorcategory.CategoryOf(err)
	switch cat {
	case errorcategory.ErrorTemporary:
		return DecideCONTINUE // R-771: 内部触发新 Session 重做
	case errorcategory.ErrorPermanent, errorcategory.ErrorSecurity:
		return DecideESCALATE
	case errorcategory.ErrorFatal:
		return DecideESCALATE // GoalRunner 收到后→GoalFailed
	default:
		return DecideCONTINUE // H3: 未知错误默认继续（会议 #107 收敛为 CONTINUE/ESCALATE）
	}
}

// ValidatePayload 调用 payload 的 Validate()（若实现 Validatable）（R-770）。
// EventBus.Publish() 内部调用——当前作为 PipelineRunner 辅助函数。
// 校验失败→返回 error，调用方发布 InvariantViolated + ActionFailed。
func ValidatePayload(payload interface{ Validate() error }) error {
	return payload.Validate()
}
