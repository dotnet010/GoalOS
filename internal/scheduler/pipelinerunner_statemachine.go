// Package scheduler — v0.2.0 Week 2: PipelineRunner 状态机循环
// R-765: Wait 不是独立步骤——是中间状态。Pre-Exec（Check BLOCK）或 Post-Exec（异步任务）。
// R-771: ErrorTemporary→内部新Session重做。CONTINUE/ESCALATE 接口不变。
package scheduler

import (
	"context"
	"log"
	"time"

	"github.com/goalos/goalos/internal/errorcategory"
)

// S'-12 改名映射表: 原 RunState → PipelineState 枚举（四值顺序按 D1:
// Check/Exec/Wait/Decide）。唯一类型与别名关系见 pipelinerunner.go——
// PipelineState = governance.PipelinePhase 别名，State* 常量为同包别名。

// StateMachineResult 是状态机循环的返回。
type StateMachineResult struct {
	Status       PipelineStatus
	Error        string
	PendingWaits []WaitCondition
}

// WaitCondition 单个等待条件（R-764）。
type WaitCondition struct {
	Type     string // "approval" | "dependency" | "resource"
	TargetID string
	Timeout  time.Time
}

// StateMachineRun 执行 PipelineRunner 状态机循环（R-765 + R-771）。
// 替代旧的线性 Check→Exec→Wait→Decide 管线。
// v0.3.0 fix: 设置 currentGoalID 以支持 check() 中的 Governance 审批状态查询。
func (pr *PipelineRunner) StateMachineRun(ctx context.Context, goalID string, actionID string) *StateMachineResult {
	pr.currentGoalID = goalID
	state := StateCheck
	const maxRetries = 1 // R-741: 最多 1 次新 Session 重做
	// S4: retryCount 使用 pr.retryCount[actionID]（跨 StateMachineRun 调用持久）

	for {
		select {
		case <-ctx.Done():
			return &StateMachineResult{Status: PipelineFailed, Error: "cancelled"}
		default:
		}

		switch state {
		case StateCheck:
			result := pr.checkAction(actionID)
			pr.publishCheckPerformed(goalID, actionID, result) // H10: 发布 CheckPerformed
			switch result {
			case CheckPASS:
				state = StateExec
			case CheckBLOCK:
				state = StateWait
			case CheckREJECT:
				// ── W-09e（2026-09-12）：check_failure ⇒ Decide 输出 ESCALATE ──────────
				// 规格：`05:1230` ESCALATE 触发源表首行——「check_failure | Check 原语
				// BLOCK/REJECT（决策序列 R-1101）| Decide 输出 **ESCALATE** →
				// HumanInterventionRequested」。原实现**只返回 PipelineFailed**，不经
				// Decide ⇒ 升级事件从未发布（`TypeHumanInterventionRequested` 的
				// 上游缺口之一）。现补上 decide 路由；终态结论不变（ESCALATE 本就是
				// PipelineFailed，见 decidePath 的 DecideESCALATE 分支）。
				//
				// ⚠️ **BLOCK 不在此列**：`check()` 的 CheckBLOCK 有两条来源——(i) Gate
				// 聚合为 BLOCK，(ii) **审批挂起（ApprovalPending）**。后者是**正常**
				// 等待路径（`05:1120`「BLOCK (暂停。等待条件)」），无条件升级会把每次
				// 正常审批都变成人工介入。故 BLOCK 维持 `StateWait`；其超时升级走
				// `05:1231` 的 **wait_timeout** 触发源（另一行，非本行）——
				// **该升级已于 2026-09-12 实现**（Finding 1），见本函数 `case StateWait`
				// 的超时分支：经 `decidePath(DecideESCALATE)` 发布 `HumanInterventionRequested`。
				// 该行 BLOCK/REJECT 的并列表述就此**分叉归属**，登记见 PROGRESS.md。
				if _, derr := pr.decidePath(goalID, actionID, DecideESCALATE, "check_rejected"); derr != nil {
					return &StateMachineResult{Status: PipelineFailed, Error: derr.Error()}
				}
				return &StateMachineResult{Status: PipelineFailed, Error: "check_rejected"}
			default: // CheckWARN
				state = StateExec
			}

		case StateWait:
			// ── Finding 3 修复（2026-09-12 PM 裁定：统一到单一计时权威）──────────
			// **被替换的原实现**（逐字）：`timeout := stateWaitTimeout`——
			// 包级硬编码 **30s**，与同 struct 的 `pr.approvalTimeout`（注入面
			// `SetApprovalTimeout`、`cmd/goalos/main.go:155` 已接线、缺省 300s）**并存两套计时**。
			// ⇒ 同一个「等待」语义，一条路径读配置、另一条写死；Goal 是否超时取决于走哪条
			//   代码路径。这是**半接线（P2）**：注入面建好了，`StateWait` 没接上。
			//
			// **规格依据**（逐字）：
			//  · `10:375`（R-1384 落地条目）——「pipelinerunner wait() 改读
			//    **policy.approval_timeout**（删除硬编码…）；GoalRunner 等待计时以 governance
			//    计时器为**单一权威**，R-1343/R-1376）」+ 点名契约测试
			//    **`TestWaitTimeout_UsesPolicyValue`**（该测试此前**全仓不存在**——P1）。
			//  · `05:4444`（W7 行）——「PendingWaits 含 Type="approval" 且 timeout 到达 ⇒
			//    timeout→Decide 处理→**超时策略由 Governance approval_timeout 配置决定**
			//    （默认→HumanInterventionRequested）」。
			//  · `05:1254`（TimeoutKind 五值枚举·单一权威）——`wait` 是该枚举成员之一。
			//
			// **不新增数字**：目标**不是**「把 30 改成 300」，而是**读既有配置项**。
			// `policy.approval_timeout` 已存在（`config.go:98` 默认 300，`05:4352` 同），
			// 注入面 `SetApprovalTimeout` 已存在且已在组合根接线 ⇒ 本处仅**接线**，
			// 缺省值随之 30s→**300s**（生产行为变化，已按铁律 6 三阶段+双变异验证）。
			// 行为变化仅限「等待多久才判 wait_timeout」；终态与升级路径不变（Finding 1 已验证）。
			timeout := pr.approvalTimeout
			select {
			case <-ctx.Done():
				return &StateMachineResult{Status: PipelineFailed, Error: "cancelled"}
			// ⚠️ 原 `case <-pr.wakeupCh: state = StateCheck // CheckBLOCK解除→重新 Check`
			// **已于 2026-09-12 物理删除**——该通道**零生产发送方**，分支自建成起即不可达
			// （依据与遗留义务见 `pipelinerunner.go` 字段原位注记 + PROGRESS.md）。
			// ⇒ **当前 `StateWait` 的退出路径只有「等满超时 → ESCALATE」一条**，
			//    **没有**「条件提前满足即提前唤醒」这一优化。这不是回归：该通道从未生效过，
			//    本次只是把从未生效的通道在物理上诚实拿掉。
			case <-time.After(timeout):
				// ── Finding 1 修复（2026-09-12 PM 裁定：现在修复，不挂账）──────────
				// 规格：`05:1231`「wait_timeout | Wait 条件超时（TimeoutKind=wait，见审批
				// 计时器节）| **Decide 输出 ESCALATE**」。
				//
				// **被替换的原实现**（逐字）：直接
				//	`return &StateMachineResult{Status: PipelineFailed, Error: "wait_timeout"}`
				// 未经 `decidePath` ⇒ `HumanInterventionRequested` **从未发布** ⇒
				// Goal 卡在等待条件时**静默失败、没人被通知**——而规格要求的是「交给人工介入」。
				//
				// 终态结论**不变**（`decidePath` 的 DecideESCALATE 分支本就返回
				// PipelineFailed，见 pipelinerunner.go）；变的是**失败同时发出人工介入事件**。
				// 基础设施（decidePath + HumanInterventionRequested 消费端 = B-04 乙）均已就位，
				// 故本条属「用既有正确机制替换一个直接返回失败的分支」，非新设计。
				if _, derr := pr.decidePath(goalID, actionID, DecideESCALATE, "wait_timeout"); derr != nil {
					return &StateMachineResult{Status: PipelineFailed, Error: derr.Error()}
				}
				return &StateMachineResult{
					Status: PipelineFailed,
					Error:  "wait_timeout",
				}
			}

		case StateExec:
			// v0.2.0 W1: Check requiresWait before exec
			if pr.requiresWait(goalID, actionID) {
				return &StateMachineResult{
					Status:       PipelineWaiting,
					PendingWaits: []WaitCondition{{Type: "approval", TargetID: actionID}},
				}
			}
			result, err := pr.executeAction(actionID)
			if err != nil {
				catErr, ok := err.(errorcategory.CategorizedError)
				if ok && catErr.Category() == errorcategory.ErrorTemporary && pr.retryCount[actionID] < maxRetries {
					// R-771: ErrorTemporary→内部新Session重做
					pr.retryCount[actionID]++
					state = StateCheck // 重新 Check→Exec
					continue
				}
				// v0.2.0 W1 fix: 当 err 不实现 CategorizedError 或 ok=false 时，
				// catErr 是 nil——不能调用 catErr.Suggestion()。
				errMsg := err.Error()
				if ok {
					errMsg = catErr.Suggestion()
				}
				return &StateMachineResult{
					Status: PipelineFailed,
					Error:  errMsg,
				}
			}
			// v0.2.0 W2 fix: Async=true → 返回 PipelineWaiting，由 GoalRunner 接管外部事件唤醒。
			// 不再在 StateMachineRun 内部阻塞 Wait。
			if result != nil && result.Async {
				return &StateMachineResult{
					Status:       PipelineWaiting,
					PendingWaits: []WaitCondition{{Type: "post_exec", TargetID: actionID}},
				}
			}
			state = StateDecide

		case StateDecide:
			// R-840: 调用 decide() —— MultiLLM 同步验证
			result, err := pr.decide(goalID, actionID, nil)
			if err != nil {
				return &StateMachineResult{Status: PipelineFailed, Error: err.Error()}
			}
			return &StateMachineResult{Status: result.Status, Error: result.Error}
		}
	}
}

// checkAction 执行 Check 原语。
// CR-K3: 接受可选 code 参数——传入 MultiLLM 验证器。
func (pr *PipelineRunner) checkAction(actionID string, code ...string) CheckResult {
	if actionID == "" {
		return CheckREJECT
	}
	// CR-K3 + R-836: 从 actionCode 获取代码 → MultiLLM 语义验证
	pr.actionCodeMu.RLock()
	c, ok := pr.actionCode[actionID]
	pr.actionCodeMu.RUnlock()
	if ok && c != "" {
		log.Printf("[PipelineRunner] checkAction: MultiLLM code found for %s (%d chars)", actionID, len(c))
		return pr.check(actionID, c)
	}
	// R-837: 文件系统 fallback——读 workspace 产出文件作为 MultiLLM 验证代码
	if c := readWorkspaceCode(pr.workspaceDir); c != "" {
		log.Printf("[PipelineRunner] checkAction: workspace code loaded for %s (%d chars)", actionID, len(c))
		return pr.check(actionID, c)
	}
	// ── M-25 修复（2026-09-12）：删除「无 Plugin ⇒ CheckWARN」前置短路 ────────────
	//
	// **被删除的原实现**（逐字）：
	//	// 验证 Action 对应的 Plugin 是否已注册（Fan-Out cache）
	//	if pr.pluginCache != nil && pr.pluginCache.Count() == 0 { return CheckWARN }
	//
	// **为何删**（实测，见 `m25_bypass_test.go`）：
	//  ① **它是 fail-open 旁路**：`CheckWARN` 在状态机里落 `StateExec`（:76-78 的 default）
	//     ⇒ **放行执行**。而它位于 `check()` **之前**（`check()` 是本函数最后一条语句）
	//     ⇒ 命中时 `check()` 体内的 Gate 评估**根本不会执行**（W-09d 刚补好的 fail-closed
	//     防线被这条旧的前置短路整体绕开）。
	//  ② **它在生产中恒真、因而毫无区分力**：`pluginCache` 的唯一载入函数
	//     `OnPluginRegistered`（`plugin_fanout.go:30`）**全仓零生产调用点** ⇒ 缓存永远为空
	//     ⇒ 该判据等价于「无条件 return CheckWARN」。
	//  ③ **它不属于 Check 原语**：`05:1109-1123` 的 Check 最小行为契约 = 逐 Gate 评估。
	//     「缓存里有没有 Plugin」不是任何 Gate 判据；准入结论应出自 Gate 列表。
	//
	// ⇒ **全部路径一律经 `check()`**。空 `GateSpec` 的结论由 `check()` 按 B-04 判 REJECT
	// （fail-closed），不再有第二条通往 `StateExec` 的路径。
	//
	// ⚠️ **保留**：`retryCount` 失控刹车。它是 **fail-closed**（CheckBLOCK ⇒ StateWait ⇒
	// 超时 wait_timeout ⇒ PipelineFailed，**不放行**），故不构成放行旁路；但它同样跳过
	// Gate 评估——该残留已登记（`stub追踪清单.md` M-25 处置栏），**不属本次删除范围**。
	if len(pr.retryCount) > 100 { // len(nil map)==0——nil 检查冗余（S1009）
		return CheckBLOCK
	}
	// v0.3.0 fix: 最终通过 governance check() 验证审批状态
	return pr.check(actionID)
}

// executeAction 执行 Exec 原语。
// v0.3.0 fix (C3): Scheduler→Governance→PluginRunner 异步执行链。
// PipelineRunner 确认 ActionApproved 已发布后返回 Async=true，
// 让 StateMachineRun 进入 post_exec Wait 等待 ActionCompleted。
func (pr *PipelineRunner) executeAction(actionID string) (*execResult, error) {
	if actionID == "" {
		return nil, &actionError{
			msg:        "actionID is required",
			suggestion: "操作标识无效，请联系系统管理员",
			category:   errorcategory.ErrorPermanent,
		}
	}
	// 查找 Plugin——使用 Fan-Out 本地 cache
	if pr.pluginCache != nil {
		if _, ok := pr.pluginCache.Lookup(actionID); !ok && pr.pluginCache.Count() > 0 {
			return nil, &actionError{
				msg:        "plugin not found for action: " + actionID,
				suggestion: "未找到对应的执行插件，请检查插件是否已安装",
				category:   errorcategory.ErrorPermanent,
			}
		}
	}
	// v0.3.0: PluginRunner 在 ActionApproved 事件中异步执行。
	// 返回 Async=true → StateMachineRun 进入 post_exec Wait，
	// GoalRunner 订阅 ActionCompleted 唤醒后继续 Decide。
	log.Printf("[PipelineRunner] executeAction: action=%s dispatched async — waiting for PluginRunner", actionID)
	return &execResult{Async: true}, nil
}

// actionError 实现 CategorizedError 接口——用于 executeAction 的错误路由。
type actionError struct {
	msg        string // 技术错误信息——Error() 返回（英文）
	suggestion string // 用户可见建议——Suggestion() 返回（中文）
	category   errorcategory.ErrorCategory
}

func (e *actionError) Error() string                         { return e.msg }
func (e *actionError) Category() errorcategory.ErrorCategory { return e.category }
func (e *actionError) Suggestion() string                    { return e.suggestion }

type execResult struct {
	Async bool
}

// ── `stateWaitTimeout` 已删除（Finding 3，2026-09-12）────────────────────────
//
// **被删除的原声明**（逐字）：
//
//	// stateWaitTimeout —— Pre-Exec Wait（`CheckBLOCK` ⇒ `StateWait`）的最长等待时长。
//	var stateWaitTimeout = 30 * time.Second
//
// **为何删**：`StateWait` 的计时权威统一为 `pr.approvalTimeout`（R-1384/R-1343
// 「单一计时权威」——`SetApprovalTimeout` 注入、缺省 300s）。保留本变量即等于在同一个
// `StateWait` 上留**第二套计时**，正是 Finding 3 的缺陷本体；留着比删掉更危险
// （下一个人可能又把它接回去）。删除后本文件**不再有**任何等待时长的字面量。
//
// **该变量的历史作用**：声明为包级变量**仅为使 `StateWait` 分支可测**——即一个
// **测试专用接缝**。本修复把它换成了**生产既有的注入面**（`pr.approvalTimeout`），
// 接缝性质不变、但换成**生产真正使用的那一个**，消除了「测试走的路径 ≠ 生产走的路径」
// 这一更深的问题（原接缝恰是缺陷得以长期潜伏的原因之一）。
//
// 原位保留此注记而非静默删除（同 `pipelinerunner.go` 的 `wakeupCh` 处置纪律）。
