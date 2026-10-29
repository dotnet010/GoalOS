// b04_alpha.go —— **B-04 甲**：显式降级开关（2026-09-12 PM 裁定）。
//
// ══════════════════════════════════════════════════════════════════════════════
// ⚠️⚠️ 【到期条件 = **M-20 完成**】—— 届时本文件与 `gateSpecProvider` 的
//
//	"空列表放行" 分支**必须移除**，或至少**改为恒拒绝开启**。
//	登记位置：`stub追踪清单.md` **M-26**（编号依据：以文件为准核实 M 系上界为 M-25）。
//	④ 要求的不是"记得",而是**写下来**——故本段与 `b04_alpha_override_test.go` 的
//	`TestB04Alpha_Constraint4_RegisteredWithExpiry` 同址：删掉这几行即**转红**。
//
// ══════════════════════════════════════════════════════════════════════════════
//
// ── 为什么要有这个东西（B-04 裁定的第三段）──────────────────────────────────
//
// B-04 裁定「空 `GateSpec[]` ⇒ ESCALATE」后，触发了一条**开工前置核实**并二次裁定：
// ESCALATE 的下游容量不足——`HumanInterventionRequested` 的唯一消费者原先只有一行
// `UpdateGoalStatus(…, "需要你的帮助")`，无队列、无批量面、payload 的 `ResumeOptions`
// 全库零读取。而 M-20（GateSpec 产出侧）未完成 ⇒ **空列表是主路径** ⇒
// 「绝大多数 Action 触发人工介入」与下游容量**量级不匹配**。
//
// PM 裁定：丙（接受降级 + 文档声明）**直接否决**——「等于给『沉默的缺口被绿掩盖』
// 办了一张通行证」。**甲/乙各取所需**：乙（补消费端容量）已完成；**甲 = 本开关**，
// 作为**安全阀**（非主要修复）。**W-09d 的切换条件 = 至少完成乙**（已满足）。
//
// ── 甲的四条约束（PM 逐字，逐条落到本实现）────────────────────────────────
//
//	① **默认关闭**（关闭态行为 = ESCALATE，**不是** PASS）
//	   → `PipelineRunner.allowUngatedUntilM20` 零值即 false；`check()` 只在显式 true 时放行。
//	   → 断言：`TestB04Alpha_Constraint1_DefaultOff_NotPassed` / `_ExplicitFalse_SameAsDefault`
//
//	② 开启须**显式配置项**且命名**自解释风险**（禁止 `enable_bypass` 这类看不出后果的名字）
//	   → 键名 `policy.allow_ungated_actions_until_m20`（`internal/config` + `daemon.yaml.example`）。
//	   → 断言：`TestB04Alpha_Constraint2_ConfigKeyName`（含反向：禁用三种"看不出后果"的名字）
//
//	③ 每次因开关放行的 Action **必须发布独立可辨识事件**（**不得**与正常 PASS 共用事件类型/日志形态）
//	   → 事件类型 `GateBypassedByOverride`（**独立于** `GateEvaluated`）；日志前缀
//	     `GATE_BYPASSED_BY_OVERRIDE`（与正常路径的日志形态不同）；
//	     payload 载明**为什么被放行**（`reason` / `config_key` / `empty_gate_spec` / `expires_when`），
//	     **不是**一个通用的"通过"标记。
//	   → 断言：`TestB04Alpha_Constraint3_Enabled_PublishesDistinctEvent` /
//	     `_NonEmptyList_StillGatedAndNoBypassEvent`
//
//	④ 开关**登记为有到期条件的任务**——到期条件 = **M-20 完成**，完成后**强制移除或强制拒绝开启**
//	   → 本文件头部 ⚠️ 段 + `stub追踪清单.md` **M-26**。
//	   → 断言：`TestB04Alpha_Constraint4_RegisteredWithExpiry`（代码侧钉住登记内容，防台账漂移）
//
// ── 开启方式（PM 开工前唯一要求确认的一点）────────────────────────────────
//
// **配置文件**（`daemon.yaml` 的 `policy:` 段），与 `policy.approval_timeout` 同一注入路径：
// `cmd/goalos/main.go` 载入 cfg → `pr.SetAllowUngatedActionsUntilM20(...)`。
// ⇒ **不涉及代码发布**：开启/关闭都只是改配置。故 ④ 的"强制移除"执行成本低
// （删配置键 + 删本文件与该分支即可），**不构成"难以撤销的对外契约"**。
package scheduler

import (
	"log"

	"github.com/goalos/goalos/pkg/events"
)

// B04AlphaConfigKey —— 配置键全名（甲②：**代码与配置模板必须逐字一致**）。
//
// 同时作为 `GateBypassedByOverride.payload.config_key` 的取值——审计面据此回溯到具体配置项。
const B04AlphaConfigKey = "policy.allow_ungated_actions_until_m20"

// B04AlphaExpiresWhen —— 到期条件（甲④）。payload 携带，使审计流水自带"这是一笔临时账"的标记。
const B04AlphaExpiresWhen = "M-20"

// SetAllowUngatedActionsUntilM20 注入显式降级开关（甲①②）。
//
// Pre : 由组合根在读取 `cfg.Policy.AllowUngatedActionsUntilM20` 后调用。
// Post: 置位后，**仅**当 Action 关联的 `GateSpec[]` 为空时放行（并记 `GateBypassedByOverride`）；
//
//	列表非空时本开关**不生效**——Gate 评估照常。
//
// Inv : 零值 = false = 关闭。**不存在**"未配置即视为开启"的读法。
func (pr *PipelineRunner) SetAllowUngatedActionsUntilM20(on bool) {
	pr.allowUngatedUntilM20 = on
}

// publishGateBypassedByOverride 发布**独立于正常 PASS**的放行事件（甲③）。
//
// payload 的四项**都是"为什么被放行"的证据**，而非结果标记：
//
//	reason          = ungated_actions_override（放行的**类别**：不是评估通过，是开关放行）
//	config_key      = policy.allow_ungated_actions_until_m20（**哪个**开关）
//	empty_gate_spec = true（放行的**事实依据**：没有任何 Gate 可评估）
//	expires_when    = M-20（这是一笔**临时账**，到期即须清算）
func (pr *PipelineRunner) publishGateBypassedByOverride(goalID, actionID string) {
	if pr.bus == nil {
		// 与既有发布点同惯例（R-815：nil bus 容忍于测试环境）。**但**：
		// 本路径是"放行"，静默发布失败会让审计面丢失唯一凭据 ⇒ 故在日志里留下可检索标记。
		log.Printf("[PipelineRunner] GATE_BYPASSED_BY_OVERRIDE (no bus) goal=%s action=%s config=%s expires_when=%s",
			goalID, actionID, B04AlphaConfigKey, B04AlphaExpiresWhen)
		return
	}
	pr.bus.Publish(events.Event{
		Type:   events.TypeGateBypassedByOverride,
		GoalID: goalID,
		Source: gateEvaluatedSource,
		Payload: map[string]interface{}{
			"action_id":       actionID,
			"reason":          "ungated_actions_override",
			"config_key":      B04AlphaConfigKey,
			"empty_gate_spec": true,
			"expires_when":    B04AlphaExpiresWhen,
		},
	})
}
