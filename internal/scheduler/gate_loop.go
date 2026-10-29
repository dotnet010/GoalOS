// gate_loop.go —— Check 原语**评估循环**（W-09b，架构复原文档 §W-09 分解清单）。
//
// **本文件不接入任何生产路径**（S3a「补建接缝」范式：建好放着、无人调用、无行为变化）。
// 真正把该循环接进 `PipelineRunner.check()` 的切换在 **W-09d**；逐 Gate 发布事件的
// 增量在 **W-09c**。
//
// ── 规格来源（逐条可执行判据，均出自 05，非本工单自创）──────────────────────
//
//	| 判据 | 出处 | 内容 |
//	|---|---|---|
//	| 输入 | `05:1109` | `[MUST] 接收 Action + GateSpec 列表作为输入` |
//	| 迭代顺序 | `05:2017` | **按 GateSpec 声明顺序（列表序）迭代**（B-06 校验裁决，见下） |
//	| 短路 | `05:2021` | `if result.Status == REJECT → 直接返回 REJECT（不调用后续高成本 Gate）` |
//	| 短路 | `05:2022` | `if result.Status == BLOCK → 返回 BLOCK` |
//	| 聚合 | `05:1117-1121` / `05:2023` | 全 PASS ⇒ PASS；任一 WARN（其余 PASS）⇒ WARN——**最差为 WARN** |
//	| 状态域 | `05:2000` | `Status "PASS" \| "WARN" \| "BLOCK" \| "REJECT"`（域封闭四值） |
//	| 类别域 | `07:888` / `R-1146 D11(6)` | `gate_type "risk" \| "quality"`（域封闭二值） |
//
// ── ⚠️ 排序键：B-06 校验裁决（2026-09-12 PM）——**不是** D35 成本序 ─────────────
//
// 此前 `05:2017` 写「按成本排序。Gate 评估顺序单一权威=`auto_tests→constraints→llm_verify`，
// R-1170 D35」。**W-09b 开工前置校验（PM 裁定：先验证、不自行发明映射）结论 = 不可机械推导**：
//
//	① `auto_tests / constraints / llm_verify` **不是 Gate 实体名**——它们是
//	   `accept_criteria` 的前三个字段（`05:1911-1914`），即**验证方法层**的层级
//	   （`05:1923`「验证优先级（成本从低到高——金字塔从底向上）：auto_tests → constraints
//	   → llm_verify → cross_model_review → behavioral_tests」）。
//	② 而 Gate 实体集是 `PolicyGate / RiskGate / QualityGate / FlowGate`（`05:2028-2033`）。
//	   **两集合交集为空** ⇒ 即便承认"按类别排序"，`PolicyGate`/`RiskGate`/`FlowGate`
//	   也无档可归，排序无全域定义。
//	③ 原假设候选（由 `evaluation{multi_llm, skills}` 机械推出三档）**亦不成立**：
//	   `skills` 逐字是「引用的 Skill 名称列表」（`05:1978`）——**Skill 不蕴含确定性测试**，
//	   一个 LLM 审查型 Skill（配 `roles`，`05:1980`）在 `multi_llm=false` 时会被误判进
//	   `auto_tests` 档。误判方向恰好决定**谁先谁后被短路**=真实准入行为。
//
// ⇒ **采用候选 (c)**：排序键 = **GateSpec 声明顺序（列表序）**；D35 的
// `auto_tests→constraints→llm_verify` 降为**模板作者的声明指导**（advisory），
// **不是运行时排序输入**。`05:2017` / `05:1113` / `05:2244` / `05:1923` 四处已同步收窄。
//
// ── ⚠️ 空 `GateSpec[]`：**不得判 PASS**（B-04 裁定）────────────────────────────
//
// `05:2023`「全部 PASS → 返回 PASS」在空列表下是**空真**——属推断而非定义
// （B-04 取证）。PM 裁定 = **ESCALATE**（无 Gate 即无验证，不得静默放行）。
// 本循环以 `ErrNoGateSpec` **显式区分**该情形：调用方据此路由 ESCALATE，
// **不得**与「评估本身失败」混同，更**不得**回落为 PASS。
// ⚠️ ESCALATE 的**实际落地**（`HumanInterventionRequested` 消费端容量补齐 = B-04 乙）
// 与安全阀（B-04 甲）**不在本接缝内**——见 PROGRESS.md B-04。
package scheduler

import (
	"context"
	"errors"
	"fmt"

	"github.com/goalos/goalos/internal/missionengine"
)

// ErrNoGateSpec —— 空 `GateSpec[]`。**不是**"没有违规"，而是"无 Gate 可依"。
//
// B-04 裁定：ESCALATE。本循环**拒绝**给出 PASS——若在此处返回 PASS，
// 字面上消除了硬编码 `return CheckPASS`，生产行为却与修复前无实质区别
// （B-04 逐字：「从『文本可检测的作弊』变成『文本检测不到的作弊』」）。
var ErrNoGateSpec = errors.New("check: 空 GateSpec 列表——无 Gate 即无验证，不得静默放行（B-04 裁定 ESCALATE）")

// ErrGateResolve —— `GateSpec` 无法解析为可求值的 `Gate` 实现。
//
// 依据 `gatespec.go` 的 GateSpec.Inv：「缺任一组则该 GateSpec 不可评估
// （W-09b 的评估循环须**拒绝**而非降级为 PASS）」。
var ErrGateResolve = errors.New("check: GateSpec 无法解析为 Gate 实现")

// ErrGateStatusOutOfDomain —— `GateResult.Status` 越出封闭四值域（`05:2000`）。
//
// 拒绝而非「非 REJECT/BLOCK 即通过」——后者是新的 fail-open 面。
var ErrGateStatusOutOfDomain = errors.New("check: GateResult.Status 越出封闭四值域（05:2000）")

// ErrGateTypeOutOfDomain —— `GateSpec.GateType` 越出封闭二值域
// （`07:888` / `R-1146 D11(6)`：`"risk" | "quality"`）。
//
// 在**评估前**拒绝：`07:888` 要求 `GateEvaluated.payload.gate_type` 为上述二值之一，
// 越域值会让 W-09c 发布**违反自身 schema 的事件**——故此处 fail-closed。
var ErrGateTypeOutOfDomain = errors.New("check: GateSpec.GateType 越出封闭二值域（07:888）")

// GateResolver —— 把 `GateSpec` 解析为可求值的 `Gate` 实现。
//
// **为什么需要这个接缝**：`05:2019` 伪代码迭代的是 **Gate 对象**（`gate.Evaluate(...)`），
// 而 `05:1109` `[MUST]` 规定 Check 原语的输入是 **GateSpec 列表**——规格定义了两端，
// **未定义绑定**（`GateSpec` 无实现引用字段）。本类型是两端之间的**显式适配位**，
// 由产出侧/W-09d 提供（生产实现待 M-20「GateSpec 产出侧」）。
//
// 返回 error ⇒ 该 GateSpec 不可评估 ⇒ **整次评估拒绝**（不得跳过该 Gate 继续，
// 否则"跳过即放宽"）。返回 `(nil, nil)` 同样拒绝。
type GateResolver func(spec missionengine.GateSpec) (Gate, error)

// GateOutcome —— 单个 Gate 的评估记录。
//
// 保留 `Spec`（而非只留结果）是为 **W-09c**：`07:884-894` GateEvaluated 的
// payload 需要 `gate_name` / `gate_type` / `skill_mode` / `roles`——四者**全部取自 Spec**，
// 故逐条留痕使 W-09c 成为"只加发布、不改循环语义"的纯增量。
type GateOutcome struct {
	Spec   missionengine.GateSpec
	Result *GateResult
}

// GateEvaluation —— 一次 Check 评估的聚合结论。
//
// Status 语义（`05:1117-1121` 判定规则）：`PASS` = 全部 Gate PASS；
// `WARN` = 无 BLOCK/REJECT 且至少一条 WARN；`BLOCK`/`REJECT` = 短路返回。
//
// Inv : Status 恒 ∈ 封闭四值；`PerGate` 严格按 GateSpec 声明顺序前缀
// （短路时不含未被调用的 Gate）。**空列表不产生零值 GateEvaluation**——
// 而是 `(nil, ErrNoGateSpec)`，故"零值 Status=”"不可被误读为 PASS。
type GateEvaluation struct {
	PerGate []GateOutcome
	Status  string
}

// EvaluateGates —— Check 原语的评估循环（**纯函数**）。
//
// 契约：
//
//	Pre : resolve 非 nil；specs 非空（空 ⇒ ErrNoGateSpec）；每个 spec.GateType ∈ 二值域。
//	Post: 成功时返回非 nil 且 Status ∈ {PASS,WARN,BLOCK,REJECT}；PerGate 为按声明顺序
//	      被实际调用的 Gate 前缀（REJECT/BLOCK 短路处截断）。
//	Inv : **不修改** action / artifacts（转交 Gate 时按只读语义）；
//	      **不发布任何事件、不写任何状态**（发布是 W-09c 的增量）；
//	      **不排序** —— 迭代序 = specs 的声明序（B-06 裁决）；
//	      任一 Gate 返回 error / nil 结果 / 越域 Status ⇒ **整次评估失败**，不返回部分结论。
func EvaluateGates(ctx context.Context, action Action, artifacts []Artifact,
	specs []missionengine.GateSpec, resolve GateResolver) (*GateEvaluation, error) {

	if resolve == nil {
		return nil, fmt.Errorf("%w: resolver 为 nil（GateSpec→Gate 绑定必须显式提供）", ErrGateResolve)
	}
	// B-04：空列表**先于**任何评估短路——不得产出零值聚合被下游误读为 PASS。
	if len(specs) == 0 {
		return nil, ErrNoGateSpec
	}

	evaluated := make([]GateOutcome, 0, len(specs))
	worst := GateStatusPASS

	for _, s := range specs {
		if s.GateType != missionengine.GateTypeRisk && s.GateType != missionengine.GateTypeQuality {
			return nil, fmt.Errorf("%w: GateSpec %q 的 gate_type=%q", ErrGateTypeOutOfDomain, s.Name, s.GateType)
		}

		gate, err := resolve(s)
		if err != nil {
			return nil, fmt.Errorf("%w: GateSpec %q: %v", ErrGateResolve, s.Name, err)
		}
		if gate == nil {
			return nil, fmt.Errorf("%w: GateSpec %q 解析为 nil（不得跳过继续）", ErrGateResolve, s.Name)
		}

		res, err := gate.Evaluate(ctx, action, artifacts)
		if err != nil {
			// gate.go 契约：error = 评估本身失败 ⇒ 不可据此放行。
			return nil, fmt.Errorf("Gate %q 评估失败（不可据此放行）: %w", s.Name, err)
		}
		if res == nil {
			return nil, fmt.Errorf("Gate %q 返回 nil 结果且无 error（不可据此放行）", s.Name)
		}
		if !isClosedGateStatus(res.Status) {
			return nil, fmt.Errorf("%w: Gate %q 返回 %q", ErrGateStatusOutOfDomain, s.Name, res.Status)
		}

		evaluated = append(evaluated, GateOutcome{Spec: s, Result: res})

		// `05:2021` REJECT ⇒ 立即返回，**不调用后续 Gate**；`05:2022` BLOCK ⇒ 返回 BLOCK。
		if res.Status == GateStatusREJECT || res.Status == GateStatusBLOCK {
			return &GateEvaluation{PerGate: evaluated, Status: res.Status}, nil
		}
		if res.Status == GateStatusWARN {
			worst = GateStatusWARN
		}
	}

	return &GateEvaluation{PerGate: evaluated, Status: worst}, nil
}

// isClosedGateStatus —— 状态落在封闭四值域内（`05:2000`）。
func isClosedGateStatus(s string) bool {
	switch s {
	case GateStatusPASS, GateStatusWARN, GateStatusBLOCK, GateStatusREJECT:
		return true
	}
	return false
}
