package scheduler

// goalrunner_settlement.go —— **缺口 1：收尾评估信号**（S3b A 项，2026-09-12）。
//
// ── 这是什么 ────────────────────────────────────────────────────────────
//
// S3b 侦察发现 **7 处终态直发点**，其中 `scheduler.go` 的两处 GoalCompleted 判据与主循环
// **互不一致**且**都不查产出物**。PM 裁定（2026-09-12）：
//
//	「7 处不再各自判断终态，**只负责『通知 GoalRunner 该检查是否可以收尾了』**，
//	  由 GoalRunner 用**同一份 `terminalGate()`** 逻辑做真正的终态判定。」
//
// 本文件实现那条**通知**。`GoalSettlementRequested` 即该信号。
//
// ── 并发模型（**跨 goroutine 数据竞争防护**；此处刻意选择最小面）──────────
//
// ⚠️ **决议引用更正（2026-09-12 · PM 指出）**：本节初稿写「避免 **R-1426** 那类风险」——
// **引错了决议号**。核对原文后：
//   · **R-1426** = **任务调度并发**（「多 Action 同时 Executing 合法」+ DAG 并发执行器）
//     ——那是 **C/D 项（订阅切换的并发约束）** 的依据，**与本机制无关**。
//   · **R-1398**（本机制的直接依据，逐字）：「并发模型钉死=**单写者循环**：
//     **唯一写者 goroutine**+有界 Channel 入队；快照在写者循环内按 seq 严格有序」。
//     ⇒ 本机制的形态**正是**「唯一写者 goroutine（主循环）+ 有界槽位（cap=1 语义）」。
//
// ⇒ 本机制解决的是**信号传递的跨 goroutine 竞态**，**不是**任务调度的并发合法性。
//    准确表述 = 「避免跨 goroutine 数据竞争」，依据 = **R-1398 的单写者纪律**。
//
// `EventBus.Publish` 是**同步派发**——订阅 handler 跑在**发布方的 goroutine** 上，而
// `GoalRunner` 的状态（`gr.state`）由它**自己的**循环 goroutine 持有。
// ⇒ handler **绝不直接**调用 `finalizeGoal`（那会造成跨 goroutine 写状态）。
//
// 本实现：handler **只登记请求**（`settleMu` 保护的一格槽位），由 `GoalRunner` 主循环
// 在**自己的 goroutine** 内取用并调用唯一入口。⇒ **无并发状态写**，且不需要新机制。
//
// ⚠️ **已知边界（诚实标注）**：实现一个挂起的请求需**等待主循环回到迭代边界**——
// 若主循环正阻塞在 `pipelineRunner.Run()` 内部，信号须等其返回才被处理。
// 这是「不引入 Actor/注册表」这一取舍的**固有代价**，已登记；对当前两个触发源
// （长时间无 progress 的超时类）不影响正确性，只影响处理时延。

import (
	"log"
	"sync"
)

// GoalSettlementRequested —— 收尾评估请求（**信号**，非终态事件）。
//
// ── 契约（Meyer 式 Pre / Post / Inv；PM 2026-09-12 逐字要求）────────────
//
//	**Pre** ：**仅限 `GoalRunner` 主循环覆盖不到的触发源**。
//	          当前取值域 = `TriggerNoProgressTimeout` / `TriggerExecTimeout`（超时类）。
//	          ⚠️ **主循环已覆盖的路径不得发本信号**：动作全终局（`PipelineCompleted`）与
//	          全失败（`PipelineFailed`）由主循环自身处理——若它们也发本信号，即为
//	          **制造第二套判据**（正是本项要消灭的形态）。
//
//	**Post**：GoalRunner 收到后**必须走 `terminalGate()`** —— 经**唯一入口**
//	          `finalizeGoal()`；**不得自造第二套判定**。
//	          该 Post 条件**由代码结构保证**：`terminalGate()` 在全仓**恰一个生产调用点**
//	          （在 `finalizeGoal` 内），由 `s3b_finalize_single_entry_test.go`
//	          以 AST 扫描锁定——**不是注释承诺**。
//
//	**Inv** ：**同一 Goal 在同一 `trigger` 下不得重复发送**（幂等）。接收侧亦不重复处理
//	          （槽位只保留最后一条；终态一旦达成，主循环即退出）。
type GoalSettlementRequested struct {
	GoalID  string `json:"goal_id"`
	Trigger string `json:"trigger"` // 取值域 = TriggerNoProgressTimeout | TriggerExecTimeout
	Reason  string `json:"reason"`
}

// settleRequest —— 主循环与 handler 之间传递的一格槽位。
type settleRequest struct {
	trigger string
	reason  string
}

// settleSlot —— 挂起中的收尾请求（`settleMu` 保护；handler 写、主循环取）。
//
// ⚠️ 刻意**不用 channel**：channel 会让 handler 在无人接收时阻塞（发布方被拖住），
// 而本信号是**尽力而为**的提示——槽位语义（覆盖写、非阻塞）更贴合 Inv 条件。
type settleSlot struct {
	mu      sync.Mutex
	pending *settleRequest
}

// request 登记一条收尾请求（handler 侧调用；**不阻塞、不触碰 GoalRunner 状态**）。
// 同一 trigger 重复到达 ⇒ 覆盖写（幂等，Inv 条件）。
func (s *settleSlot) request(trigger, reason string) {
	s.mu.Lock()
	s.pending = &settleRequest{trigger: trigger, reason: reason}
	s.mu.Unlock()
}

// take 取走挂起请求（主循环侧调用）；无则返回 nil。
func (s *settleSlot) take() *settleRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.pending
	s.pending = nil
	return r
}

// handleGoalSettlementRequested —— `GoalSettlementRequested` 的消费端（**仅登记**）。
//
// **刻意不在此调用 `finalizeGoal`**：本 handler 跑在发布方 goroutine 上，
// 而 `GoalRunner` 状态归其自身循环 goroutine 所有（见文件头「并发模型」）。
func (gr *GoalRunner) handleGoalSettlementRequested(trigger string, reason string) error {
	gr.settle.request(trigger, reason)
	return nil
}

// settleIfRequested —— **收尾信号的消费侧**（主循环 goroutine 内，迭代边界调用）。
//
// 取走挂起请求（无则直接返回 false）并走**唯一入口** `finalizeGoal()`。
// 返回 true 表示终态已处理，主循环应退出。
//
// ⚠️ 本函数是 `finalizeGoal` 的**第二个调用方**——该「多路径共用同一入口」的性质由
// `s3b_finalize_single_entry_test.go` 的 `TestS3b_FinalizeGoal_HasMultipleCallers` 锁定。
func (gr *GoalRunner) settleIfRequested() bool {
	req := gr.settle.take()
	if req == nil {
		return false
	}
	log.Printf("[GoalRunner] goal=%s 收到收尾评估信号 (trigger=%s, reason=%s)",
		gr.goal.ID, req.trigger, req.reason)
	_ = gr.finalizeGoal(req.trigger, req.reason)
	return true
}
