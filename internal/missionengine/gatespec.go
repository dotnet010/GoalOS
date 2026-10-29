// gatespec.go —— GateSpec 数据契约（W-09a，`05:1971-1988` 逐字）。
//
// **落点说明**：GateSpec 描述 MissionGraph 节点上的检查点，故与 `MissionGraph`/`GraphNode`
// 同居 `missionengine`（依赖图：`scheduler` → `missionengine` 已存在、反向无 ⇒ 无环）。
// 消费侧（Check 原语评估循环）在 `scheduler`。
//
// **本文件只定义契约类型，不接入任何生产路径**（S3a「补建接缝」范式）。
//
// ⚠️ **产出侧未实现（M-20）**：`FlowTemplate → FlowComposer → 嵌入 MissionGraph 节点`
// 这条链**尚未建造**——`GraphNode` 现无 Gate 字段、`FlowComposer` 不产出 GateSpec。
// ⇒ 在 M-20 完成前，**生产环境实际收到的 `GateSpec[]` 恒为空**；
//
//	W-09d 即便测试全绿也**不等于生产已生效**（空列表判定见 PROGRESS.md B-04）。
package missionengine

// GateSpec 触发时机（`05:1976` 逐字三值封闭）。
const (
	GateTriggerOnStageComplete  = "on_stage_complete"
	GateTriggerOnActionComplete = "on_action_complete"
	GateTriggerManual           = "manual"
)

// GateSpec.GateType 取值（`05:1976` 后新增行，逐字依 `07:888`）。域封闭二值。
//
// **来源（B-06 第一半——"补齐已承诺字段"，非新设计选择）**：`07:888` GateEvaluated
// payload 逐字要求 `gate_type: string  # "risk" | "quality"`，依据 `R-1146 D11(6)`
// 「`gate_type` 枚举收窄为 risk|quality（**GateSpec 只存在这两类实体**）」。
// ⇒ 该字段是 **W-09c 已承接的既有契约**，而 GateSpec 此前无来源（B-06 取证）。
//
// ⚠️ 本字段**不承担 Gate 排序职责**——`05:2017` 的排序键已由 B-06 裁决定为
// **GateSpec 声明顺序**（列表序）；D35 的 `auto_tests→constraints→llm_verify`
// 三值与本字段二值**不是同一分类轴**（前者是验证方法层，后者是 Gate 实体层）。
const (
	GateTypeRisk    = "risk"
	GateTypeQuality = "quality"
)

// GateEvaluation 评估配置（`05:1977-1982` 逐字五字段）。
type GateEvaluation struct {
	Skills    []string `yaml:"skills" json:"skills"`         // 引用的 Skill 名称列表
	SkillMode string   `yaml:"skill_mode" json:"skill_mode"` // "merge" | "parallel" | "serial"（§3.15）
	Roles     []string `yaml:"roles" json:"roles"`           // Multi-Role 推理角色（§3.15 R-1367）；null=不启用
	MultiLLM  bool     `yaml:"multi_llm" json:"multi_llm"`   // 是否启用 Multi-LLM 验证
	Providers []string `yaml:"providers" json:"providers"`   // Multi-LLM 使用的 Provider 列表；null=不指定
}

// GateThreshold 通过阈值（`05:1983-1984` 逐字）。
type GateThreshold struct {
	PassIf string `yaml:"pass_if" json:"pass_if"` // "all_pass" | "majority_pass" | "no_reject"
}

// GateOnFailure 失败处置（`05:1985-1988` 逐字三字段）。
type GateOnFailure struct {
	Action        string `yaml:"action" json:"action"`                 // "block" | "warn" | "reject"
	Retry         int    `yaml:"retry" json:"retry"`                   // 失败后重试次数
	EscalateAfter int    `yaml:"escalate_after" json:"escalate_after"` // 重试耗尽后升级到人工
}

// GateSpec —— 检查点规格（`05:1971-1988` 逐字）。
//
// 契约：
//
//	Pre : Name 非空且在同一阶段内唯一；Trigger ∈ {on_stage_complete, on_action_complete, manual}。
//	Post: 无（值类型）。
//	Inv : Evaluation/Threshold/OnFailure 三组**成组出现**——缺任一组则该 GateSpec 不可评估
//	      （W-09b 的评估循环须拒绝而非降级为 PASS）。
type GateSpec struct {
	Name       string         `yaml:"name" json:"name"`           // "code-review"
	GateType   string         `yaml:"gate_type" json:"gate_type"` // 二值封闭，见 GateType* 常量
	Trigger    string         `yaml:"trigger" json:"trigger"`     // 三值封闭，见 GateTrigger* 常量
	Evaluation GateEvaluation `yaml:"evaluation" json:"evaluation"`
	Threshold  GateThreshold  `yaml:"threshold" json:"threshold"`
	OnFailure  GateOnFailure  `yaml:"on_failure" json:"on_failure"`
}
