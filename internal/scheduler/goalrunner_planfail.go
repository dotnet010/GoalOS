package scheduler

// goalrunner_planfail.go —— **缺口 2：规划失败计数链**（S3b A 项，2026-09-12）。
//
// ── 规格（`07:305` / `:1125` 两处逐字，非转述）──────────────────────────
//
//	`07:305`（MissionGraphRejected 条目）：
//	  「…**规划失败路径：MissionEngine 只发 `MissionGraphRejected`，GoalRunner 计数 3 次后
//	    发布 `GoalNeedsReview(reason=plan_failed)`——发布权不分裂（D36(1)a）**」
//	`07:1125`：「规划失败路径（D36(1)a）：MissionEngine 只发 `MissionGraphRejected`，
//	  GoalRunner 计数 3 次后发布 `GoalNeedsReview(reason=plan_failed)`（**而非 GoalFailed**）
//	  ——发布权不分裂。」
//	`07:1493`（GoalNeedsReview 触发）：「plan_failed=**规划失败计数 3 次**（MissionEngine 只发
//	  `MissionGraphRejected`，GoalRunner 计数后发布——发布权单一=GoalRunner，R-1143 D8/D36(1)a）」
//
// ── 缺陷（修复前）───────────────────────────────────────────────────────
//
// **该链从未建造**：`MissionGraphRejected` 有发布点（`missionengine.go` `publishRejected`），
// 但 **GoalRunner 未订阅它**（全仓 `grep MissionGraphRejected` 无 `internal/scheduler` 侧订阅）
// ⇒ **P1（声明未建造）**。后果：规划失败**永不会**触发 `GoalNeedsReview`，
// 而 `missionengine` 当时是**直发 `GoalFailed`**（越权，且与 `07` 明文相悖）。
//
// ── 并发（与 `goalrunner_settlement.go` 同一纪律，非同一机制）────────────
//
// 本 handler 同样跑在**发布方 goroutine** 上 ⇒ **绝不触碰 `gr.state`**。
// 计数用独立互斥量保护（`planMu`）；达到阈值只**发布事件**（不写 GoalRunner 状态），
// 故不需要像 `settleSlot` 那样回到主循环——GoalRunner 状态仍只由其自身 goroutine 写。
//
// ⚠️ **本机制的验证归属**：与 `settleSlot` 同属「跨 goroutine 信号传递」，
//   须在 **G 项** `TestWakeup_NoLostWakeup_UnderAllInterleavings` 的**交错构造**中一并覆盖
//   （二者是**同一份验证**，非两套标准各异的测试）——见该测试的交错场景清单。

import (
	"log"
	"sync"

	"github.com/goalos/goalos/pkg/events"
)

// planFailThreshold —— `07:1493` 逐字：「规划失败计数 **3** 次」。
const planFailThreshold = 3

// planFailReason —— `07:1493` 的 reason 枚举值（封闭三值之一）。
const planFailReason = "plan_failed"

// planFailCounter —— 规划失败计数（`planMu` 保护；handler 侧写，不触碰 GoalRunner 状态）。
type planFailCounter struct {
	mu       sync.Mutex
	n        int
	notified bool // 已发布过 GoalNeedsReview ⇒ 不重复发（`07:1493` 语义：计数**达**3 次触发一次）
}

// observe 记一次规划失败；返回是否**本次**达到阈值且尚未通知。
func (c *planFailCounter) observe() (fire bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	if c.n >= planFailThreshold && !c.notified {
		c.notified = true
		return true
	}
	return false
}

// handleMissionGraphRejected —— `MissionGraphRejected` 的消费端（**只计数 + 发布**）。
//
// **刻意不触碰 `gr.state`**：本 handler 跑在发布方 goroutine 上（见文件头「并发」）。
func (gr *GoalRunner) handleMissionGraphRejected(reason string) error {
	if !gr.planFails.observe() {
		return nil
	}
	log.Printf("[GoalRunner] goal=%s 规划失败达 %d 次 ⇒ 发布 GoalNeedsReview(reason=%s)（07:305/:1125）",
		gr.goal.ID, planFailThreshold, planFailReason)
	if gr.bus == nil {
		return nil
	}
	gr.bus.Publish(events.Event{
		Type:   events.TypeGoalNeedsReview,
		GoalID: gr.goal.ID,
		Source: "goalrunner", // `07:1491` Publisher=GoalRunner（发布权单一，D36(1)a）
		Payload: map[string]interface{}{
			"goal_id": gr.goal.ID,
			"reason":  planFailReason, // 另附原始失败原因便于排查（reason 枚举值本身封闭）
			"detail":  reason,
		},
	})
	return nil
}
