// gate.go —— Check 原语契约面（W-09a，架构复原文档 §S1/§W-09）。
//
// **本文件只定义契约类型，不接入任何生产路径**（S3a「补建接缝」范式：全程绿、无人调用、
// 无行为变化）。真正使 Check 原语生效的切换在 **W-09d**。
//
// 规格来源（逐字）：
//   - `05:1991-2012` Gate 接口契约（R304）
//   - `05:3825-3832` Action 六字段
//   - `05:3291`（R-1519）「当前 Artifact=Action 执行的输出产物（文件+artifact_metadata
//     元数据，.summary sidecar 六字段——R-1185）；**Artifact 身份=路径+元数据组合**」
//   - `05:838`「Check 原语**通过 Gate 接口调用** RiskGate/QualityGate 等……**Gate 实现在
//     Governance（RiskGate）** 和 Context Engine（QualityGate）」
//
// ⚠️ **术语边界（B-04 前置核实结论，防后混淆）**：本文件的 `PolicyGate` **是 Gate 接口的
// 一个实现位**，其评估者 = **Governance Policy Engine**（`05:2030` 逐字）。
// 它**不等于**「Governance 五引擎整体」——Check 只经 Gate 接口求值，**不直连** Governance 内部。
// 调用方向：**Check（Kernel/PipelineRunner） → Governance**（非反向）。
package scheduler

import (
	"context"
	"time"
)

// Action —— 执行层动作（`05:3825-3832` 逐字六字段）。
//
// Pre : 由 MissionNode.ToActions 转换而来（`05:3834-3837`）；转换失败 ⇒ PipelineRunner
//       按 ESCALATE 处理，**不发布任何 Action**。
// Post: 无（值类型，不持有生命周期）。
// Inv : ID 为 Action 身份唯一键；ActionType 必须命中 CapabilityEngine 匹配面。
type Action struct {
	ID         string         `json:"id"`
	NodeID     string         `json:"node_id"`     // 追溯到 MissionNode
	ActionType string         `json:"action_type"` // "browser.click" | "shell.execute" | ...
	Target     string         `json:"target"`
	Params     map[string]any `json:"params,omitempty"`
	Timeout    time.Duration  `json:"timeout"`
}

// Artifact —— Check 原语消费的**产物视图**（B-05 裁定：采代码实证字段清单）。
//
// 形态依据 `05:3291` 逐字：「Artifact 身份=**路径+元数据组合**（非 digest 唯一）」。
//
// ⚠️ **镜像声明（B-05 裁定 · PM 要求自动可检测的关联）**：
//   {MediaType, Size, Digest} 三字段**镜像自** `internal/daemon.ArtifactMetadata`
//   （`internal/daemon/summary_sidecar.go`，R-1133 当前最小模型）。
//   **镜像而非引用**的原因：`scheduler`(Kernel) → `daemon`(边缘层) 是**反向依赖**，
//   不可 production import。
//   **关联机制**：`gate_contract_test.go` 的 `TestW09a_ArtifactMetadata_MirrorsDaemon`
//   以反射逐字段比对两处结构体的**字段名+类型**——任一侧漂移即报红（方案①：
//   机检可验，非"注释写明维护责任"）。**改 daemon 侧字段时该测试会失败**，提示同步此处。
type Artifact struct {
	Path      string `json:"path"`       // 产物文件路径（身份的一半）
	MediaType string `json:"media_type"` // MIME 类型（映射 daemon.ArtifactMetadata.MediaType）
	Size      int64  `json:"size"`       // 字节数（映射 daemon.ArtifactMetadata.Size）
	Digest    string `json:"digest"`     // SHA-256 摘要（映射 daemon.ArtifactMetadata.Digest）
}

// GateResultStatus 域封闭四值（`05:2000` 逐字："PASS" | "WARN" | "BLOCK" | "REJECT"）。
const (
	GateStatusPASS   = "PASS"
	GateStatusWARN   = "WARN"
	GateStatusBLOCK  = "BLOCK"
	GateStatusREJECT = "REJECT"
)

// GateDetail —— 单个子检查（Skill 或检查项）的详情（`05:2006-2011` 逐字四字段）。
type GateDetail struct {
	Name     string  `json:"name"`     // Skill 名称或检查项名称
	Status   string  `json:"status"`   // PASS|WARN|BLOCK|REJECT
	Score    float64 `json:"score"`    // 0.0-1.0。仅 LLM 评估有。确定性检查为 1.0
	Evidence string  `json:"evidence"` // 支持结论的证据（代码片段/测试输出/LLM 推理）
}

// GateResult —— Gate 评估结果（`05:1999-2004` 逐字四字段）。
//
// Inv : Status 必须落在 {PASS, WARN, BLOCK, REJECT}（域封闭，见 `TestW09a_GateResult_StatusDomain`）。
type GateResult struct {
	Status   string        `json:"status"`   // "PASS" | "WARN" | "BLOCK" | "REJECT"
	Reason   string        `json:"reason"`   // 人类可读的判定原因
	Details  []GateDetail  `json:"details"`  // 每个子检查（Skill/规则）的详情
	Duration time.Duration `json:"duration"` // 评估耗时
}

// Gate —— Check 原语调用的**统一 Gate 接口**（`05:1993-1997` 逐字，R304）。
//
// 契约：
//
//	Pre : ctx 非 nil；artifacts 可为空切片（空列表的判定语义见 PROGRESS.md **B-04**
//	      —— PM 裁定 ESCALATE；**本接口不预设**，由调用方 W-09b 的评估循环决定）。
//	Post: 成功时返回非 nil *GateResult 且 Status ∈ {PASS,WARN,BLOCK,REJECT}；
//	      返回 error 表示**评估本身失败**（区别于"评估完成但结论是 BLOCK/REJECT"——
//	      前者不可据此放行，后者是有效结论）。
//	Inv : 实现**不得**修改传入的 action/artifacts（只读契约）；
//	      实现**不得**自行终止调用方循环（短路由 W-09b 的评估循环按 Status 决定）。
//
// 实现位置（`05:838` 逐字）：Gate 实现在 **Governance**（PolicyGate/RiskGate）
// 与 **Context Engine**（QualityGate）；FlowGate 由 Flow 模板自定义。
type Gate interface {
	Evaluate(ctx context.Context, action Action, artifacts []Artifact) (*GateResult, error)
}
