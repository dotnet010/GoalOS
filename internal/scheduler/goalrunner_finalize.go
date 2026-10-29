package scheduler

// goalrunner_finalize.go —— **唯一终态入口**（S3b A 项「终态发布归一」，2026-09-12）。
//
// ── 为何需要「唯一入口」而不只是「都记得调 terminalGate()」──────────────
//
// S3b 侦察发现 **7 处直发点**，其中 `scheduler.go` 的两处 GoalCompleted 判据
// **互不一致**且**都不查产出物**（违反 `07:284` 的 Precondition）——
// 即「同一系统里并存多套终态判据」。
//
// PM 裁定（2026-09-12）：
//   「`GoalSettlementRequested` 的 Post 条件……**不能只写在契约注释里**，必须有一条测试
//     直接断言『消费端调用的判定函数，和主循环 `PipelineCompleted` 分支调用的判定函数，
//     **是同一个函数**（同一个符号，不是逻辑相同的两份代码）』……防止以后有人在消费端
//     『**抄了一份 terminalGate 的逻辑**』而不是真的调用它，那样表面看起来符合 Post 条件，
//     实际上又制造了**第三套判据**。」
//
// ⇒ 本文件把该要求落为**代码结构收敛**（而非三份"记得调用"的实现）：
//
//	**所有终态发布路径 → `finalizeGoal()`（唯一入口）→ `terminalGate()`（唯一判定）**
//
// `terminalGate()` 的**生产调用点全仓恰 1 处**（就在本文件内），由
// `s3b_finalize_single_entry_test.go` 以 AST 全仓扫描**锁定**——任何人另起一处
// 调用（或复制一份逻辑）都会立刻转红。
//
// ── 与既有的关系 ────────────────────────────────────────────────────────
//
// `terminalGate()` 本身**逐字未改**（W-07 已按其兑现 `05:872-911`）——本次只是把它
// 从「主循环内联调用」改为「唯一入口内的单一调用」，**判据零变更**。

import (
	"fmt"
	"log"
)

// finalizeGoalTrigger —— 终态评估的**触发源**（`GoalSettlementRequested.payload.trigger` 取值域）。
//
// 取值域**封闭**：新增触发源须同时更新 07 注册与本文档注释。
const (
	// TriggerPipelineCompleted —— GoalRunner 主循环自身观察到管线完成（`PipelineCompleted`）。
	// ⚠️ 该路径**主循环已覆盖** ⇒ `GoalSettlementRequested` **不得**以它为由发布（Pre 条件）。
	TriggerPipelineCompleted = "pipeline_completed"

	// TriggerNoProgressTimeout —— GoalCreated 后长时间无任何 action progress（原 `scheduler.go` #3）。
	TriggerNoProgressTimeout = "no_progress_timeout"

	// TriggerExecTimeout —— 执行阶段长时间无 progress（原 `scheduler.go` #4）。
	TriggerExecTimeout = "exec_timeout"
)

// finalizeGoal —— **唯一终态入口**。所有"这个 Goal 该结束了"的路径**必须**经此处。
//
// ── Post 条件（PM 2026-09-12；**由代码结构保证，非注释承诺**）────────────
//
//	终态判定**必须**走 `terminalGate()`（`07:284` Precondition =
//	`allEssentialCompleted() ∧ artifactsNonEmpty()`），**不得自造第二套判定**。
//
//	**本函数是 `terminalGate()` 在全仓的唯一生产调用点**——该性质由
//	`s3b_finalize_single_entry_test.go` 以 AST 全仓扫描锁定（含"复制逻辑"形态的检测）。
//
// 返回值：终态已达成（Completed）⇒ `nil`；被终态门拒绝或发布前置校验失败 ⇒ 非 nil
// （调用方**不得**据此改变终态——本函数已自行 `setState(StatusFailed)`）。
func (gr *GoalRunner) finalizeGoal(trigger string, reason string) error {
	// ── 判定：唯一入口 → 唯一判定函数 ──
	if err := gr.terminalGate(); err != nil {
		log.Printf("[GoalRunner] goal=%s 终态门拒绝 (trigger=%s, reason=%s): %v",
			gr.goal.ID, trigger, reason, err)
		gr.setState(StatusFailed)
		gr.publishGoalFailed(err.Error())
		return fmt.Errorf("finalize(trigger=%s): 终态门拒绝: %w", trigger, err)
	}

	// ── 发布：payload.Validate() 失败 ⇒ 阻断终态（W-07）──
	if err := gr.publishGoalCompleted(); err != nil {
		log.Printf("[GoalRunner] goal=%s GoalCompleted 发布前置校验失败 (trigger=%s): %v",
			gr.goal.ID, trigger, err)
		gr.setState(StatusFailed)
		gr.publishGoalFailed(fmt.Sprintf("终态发布前置校验失败（W-07 阻断）: %v", err))
		return fmt.Errorf("finalize(trigger=%s): 发布前置校验失败: %w", trigger, err)
	}

	gr.setState(StatusCompleted)
	return nil
}
