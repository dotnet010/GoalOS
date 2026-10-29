// gate_events.go —— `GateEvaluated` 发布（W-09c，架构复原文档 §W-09 分解清单）。
//
// **本文件不接入任何生产路径**（S3a「补建接缝」范式：建好放着、无人调用、无行为变化）。
// 真正把发布接进生产路径的切换在 **W-09d**。
//
// ── 填补的缺口 ────────────────────────────────────────────────────────────
//
// `TypeGateEvaluated`（`pkg/events/events.go:146`）此前**零生产发布者**：
// 其 Publisher 自述为 `PipelineRunner`（`07:879`），而 `PipelineRunner` 从未发布过它
// （GAP_LEDGER §2.2 已登记）。⇒ 属本工程反复处理的「声明未建造 / 零引用」形态。
//
// ── 规格来源（逐字，非本工单自创）────────────────────────────────────────
//
//	| 出处 | 判据 |
//	|---|---|
//	| `07:878-894` | 事件 `GateEvaluated`；Publisher=`PipelineRunner`；触发=「单个 Gate 评估完成」；layer=side_effect；version="1.0" |
//	| `07:884-893` | payload 八键：`action_id` / `gate_name` / `gate_type` / `status` / `reason` / `duration_ms` / `skill_mode: string\|null` / `roles: [string]\|null` |
//	| `05:2020` | 「**记录 GateEvaluated 事件**」（在逐 Gate 评估循环内、短路判断之前） |
//
// ── ⚠️ 边界（不得夸大）────────────────────────────────────────────────────
//
// ① **「每 Gate 一条」的 Gate 数 = 实际被评估的 Gate 数**，不是 `GateSpec` 声明长度——
// `05:2021` 短路后未评估的 Gate **不发布**（发布它等于虚报"评估过"）。
// ② 本函数**只发布**：不写状态、不改 `PipelineRunner` 任何字段、不消费事件。
// ③ 生产接线（在 `check()` 内调用）属 **W-09d**；本接缝交付时**零生产调用点**。
package scheduler

import (
	"errors"
	"fmt"

	"github.com/goalos/goalos/pkg/events"
)

// GateEventSink —— W-09c 所需的**最小**发布面（只声明一个方法）。
//
// 采用结构化接口而非 `*eventbus.EventBus`：① 使 W-09c 可被契约测试直接驱动，
// 无需构造总线与其异步 worker；② 把依赖面钉死在"能发布"这一件事上。
// `*eventbus.EventBus` **天然满足**本接口（`Publish(events.Event)`），W-09d 直接传入即可。
type GateEventSink interface {
	Publish(evt events.Event)
}

var (
	// ErrGateEventSinkNil —— 发布面缺席。**不得**静默跳过。
	//
	// 若此处 no-op，`TypeGateEvaluated` 的「零发布者缺口」会原样复发，
	// 只是这次没有编译期或文本层面的痕迹（对比 `check-naked-map.sh` 那类
	// 「文本可检测的作弊 → 文本检测不到的作弊」，B-04 逐字）。
	ErrGateEventSinkNil = errors.New("check: GateEvaluated 发布面为 nil")

	// ErrGateEvaluationEmpty —— 无已评估 Gate 可发布。
	//
	// 零条事件却返回成功，等于把「Gate 一条都没评」报成正常——正是本工程
	// 「静默降级」的同族形态，故 fail-closed。
	ErrGateEvaluationEmpty = errors.New("check: 无已评估 Gate（零条 GateEvaluated 不得视为正常）")
)

// gateEvaluatedSource —— `07:879` Publisher 自述 = `PipelineRunner`。
//
// 与既有发布点同惯例（`pipelinerunner.go:411` 的 `Source: "pipelinerunner"`）：
// **Source 必须与 07 的自述一致**，否则名实不符只是从"零发布者"变成"发布了但署错名"。
const gateEvaluatedSource = "pipelinerunner"

// PublishGateEvaluated 为 `ev.PerGate` 的**每个**已评估 Gate 发布一条 `GateEvaluated`。
//
// 契约：
//
//	Pre : sink 非 nil；ev 非 nil 且 PerGate 非空；每条 outcome 的 Result 非 nil。
//	Post: 成功时**恰**发布 len(ev.PerGate) 条事件，顺序 = 评估顺序（= GateSpec 声明顺序，
//	      B-06 裁决）；payload 八键齐备（`07:884-893`）。
//	Inv : 任何一条不满足前置 ⇒ **整体报错且不发布任何事件**（不产生"半个流水"）；
//	      `skill_mode` 为空串、`roles` 为空切片 ⇒ 发布 `nil`（`07:892-893` 的 `| null` 语义），
//	      **不是**省略键。
func PublishGateEvaluated(sink GateEventSink, goalID, actionID string, ev *GateEvaluation) error {
	if sink == nil {
		return fmt.Errorf("%w（GAP_LEDGER §2.2 的零发布者缺口不得以静默 no-op 收场）", ErrGateEventSinkNil)
	}
	if ev == nil || len(ev.PerGate) == 0 {
		return fmt.Errorf("%w: 空评估结果", ErrGateEvaluationEmpty)
	}

	// 先从各条检查——不得出现"发了一半才发现失败"。
	for i, o := range ev.PerGate {
		if o.Result == nil {
			return fmt.Errorf("第 %d 条 Gate %q 无评估结果——凭 Spec 发布会**虚报「评估过」**",
				i, o.Spec.Name)
		}
	}

	for _, o := range ev.PerGate {
		sink.Publish(events.Event{
			Type:   events.TypeGateEvaluated,
			GoalID: goalID,
			Source: gateEvaluatedSource,
			Payload: map[string]interface{}{
				"action_id":   actionID,
				"gate_name":   o.Spec.Name,
				"gate_type":   o.Spec.GateType,
				"status":      o.Result.Status,
				"reason":      o.Result.Reason,
				"duration_ms": o.Result.Duration.Milliseconds(),
				"skill_mode":  nullableString(o.Spec.Evaluation.SkillMode),
				"roles":       nullableStrings(o.Spec.Evaluation.Roles),
			},
		})
	}
	return nil
}

// nullableString —— 空串 ⇒ `nil`（`07:892` 的 `string | null` 语义）。
func nullableString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// nullableStrings —— 空切片 ⇒ `nil`（`07:893` 的 `[string] | null` 语义）。
func nullableStrings(ss []string) interface{} {
	if len(ss) == 0 {
		return nil
	}
	return ss
}
