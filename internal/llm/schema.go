package llm

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/sashabaranov/go-openai/jsonschema"
)

// PlanGoalToolName 是规划函数的稳定协议名。
const PlanGoalToolName = "plan_goal"

// PlanGoalParams 定义 plan_goal 函数的 JSON Schema 参数。
// 通过 jsonschema.GenerateSchemaForType 自动生成 Function Calling 的 parameters 定义。
// 替代原先手写的 map[string]interface{} 方式。
//
// 设计依据：R244（jsonschema 结构化输出）。
type PlanGoalParams struct {
	Nodes []PlanGoalNode `json:"nodes" jsonschema_description:"任务节点列表，每个节点表示一个可执行步骤"`
	Edges []PlanGoalEdge `json:"edges" jsonschema_description:"节点之间的依赖关系边"`
}

// PlanGoalNode 是 MissionGraph 中单个节点的 JSON Schema 定义。
type PlanGoalNode struct {
	ID          string `json:"id" jsonschema_description:"节点唯一标识符（数字字符串，如 '1', '2'）"`
	Type        string `json:"type" jsonschema:"enum=mission,enum=action,enum=approval,enum=condition,enum=sub_goal,enum=clarification" jsonschema_description:"节点类型：mission-任务，action-动作，approval-审批，condition-条件，sub_goal-子目标，clarification-澄清"`
	Description string `json:"description" jsonschema_description:"人类可读的任务描述"`
	ActionType  string `json:"action_type" jsonschema:"enum=shell.execute,enum=fs.read,enum=fs.write,enum=browser.open,enum=browser.click" jsonschema_description:"执行动作类型。代码生成任务必须用shell.execute"`
	Target      string `json:"target" jsonschema_description:"操作目标：shell 命令、搜索查询、文件路径或 URL"`
}

// PlanGoalEdge 是 MissionGraph 中边的 JSON Schema 定义。
type PlanGoalEdge struct {
	From string `json:"from" jsonschema_description:"源节点 ID"`
	To   string `json:"to" jsonschema_description:"目标节点 ID"`
	Type string `json:"type" jsonschema:"enum=sequential,enum=parallel,enum=conditional,enum=on_completion,enum=on_failure" jsonschema_description:"边类型：sequential-顺序，parallel-并行，conditional-条件，on_completion-完成时，on_failure-失败时"`
}

// GeneratePlanSchema 生成 plan_goal 函数的 JSON Schema。
// 使用 go-openai 的 jsonschema 包从 Go struct 自动生成，确保类型安全。
func GeneratePlanSchema() *jsonschema.Definition {
	schema, err := jsonschema.GenerateSchemaForType(PlanGoalParams{})
	if err != nil {
		// 降级：返回一个最基本的 schema
		return &jsonschema.Definition{
			Type: jsonschema.Object,
			Properties: map[string]jsonschema.Definition{
				"nodes": {Type: jsonschema.Array},
				"edges": {Type: jsonschema.Array},
			},
			Required: []string{"nodes"},
		}
	}
	return schema
}

// PlanGoalTool 把 GoalOS 的规划 schema 放进 Provider 无关的工具定义。
// 原始 JSON 直接进入适配器，避免模型只能靠在文本中模仿函数调用。
func PlanGoalTool() (Tool, error) {
	parameters, err := json.Marshal(GeneratePlanSchema())
	if err != nil {
		return Tool{}, fmt.Errorf("编码 plan_goal schema: %w", err)
	}
	return Tool{
		Name:        PlanGoalToolName,
		Description: "将用户目标拆解为可执行任务图。每个节点指定 action_type 和 target。",
		Parameters:  parameters,
	}, nil
}

// AlignAnalyzeToolName 是目标理解函数的稳定协议名。
const AlignAnalyzeToolName = "align_analyze"

// AlignAnalyzeParams 定义 align_analyze 函数的结构化参数。
// 指针用于区分缺失对象与对象存在但字段为零值。
type AlignAnalyzeParams struct {
	Criteria *AlignAnalyzeCriteria `json:"criteria" jsonschema_description:"目标完成标准"`
	Analysis *AlignAnalyzeAnalysis `json:"analysis" jsonschema_description:"任务复杂度与能力分析"`
}

// AlignAnalyzeCriteria 是 CompletionCriteria 的 Provider 无关线格式。
type AlignAnalyzeCriteria struct {
	GoalType           string   `json:"goal_type" jsonschema:"enum=code_generation,enum=data_analysis,enum=research,enum=content_creation,enum=automation,enum=generic" jsonschema_description:"目标类型"`
	SuccessDefinition  string   `json:"success_definition" jsonschema_description:"成功完成目标的自然语言定义"`
	AcceptanceCriteria []string `json:"acceptance_criteria" jsonschema_description:"可验证的验收条件"`
	Constraints        []string `json:"constraints" jsonschema_description:"目标约束"`
	MustHave           []string `json:"must_have" jsonschema_description:"必须产出物"`
	Complexity         string   `json:"complexity" jsonschema:"enum=low,enum=medium,enum=high,enum=extreme" jsonschema_description:"目标复杂度"`
}

// AlignAnalyzeAnalysis 是 TaskAnalysis 的 Provider 无关线格式。
type AlignAnalyzeAnalysis struct {
	Complexity           string   `json:"complexity" jsonschema:"enum=low,enum=medium,enum=high,enum=extreme" jsonschema_description:"任务复杂度"`
	RequiredCapabilities []string `json:"required_capabilities" jsonschema_description:"所需能力"`
	SuggestedFlow        string   `json:"suggested_flow" jsonschema:"enum=code-project-v1,enum=data-analysis-v1,enum=generic-v1" jsonschema_description:"推荐 Flow"`
	RiskAssessment       string   `json:"risk_assessment" jsonschema:"enum=L0,enum=L1,enum=L2,enum=L3,enum=L4,enum=L5" jsonschema_description:"风险等级"`
	EstimatedSteps       int      `json:"estimated_steps" jsonschema_description:"预估步骤数"`
	Reasoning            string   `json:"reasoning" jsonschema_description:"推荐此 Flow 的理由"`
}

// AlignAnalyzeTool 把目标理解 schema 放进 Provider 无关的工具定义。
func AlignAnalyzeTool() (Tool, error) {
	schema, err := jsonschema.GenerateSchemaForType(AlignAnalyzeParams{})
	if err != nil {
		return Tool{}, fmt.Errorf("生成 align_analyze schema: %w", err)
	}
	// 展开顶层嵌套 object 的本地 $ref。筛选 A 采用直接 properties 与
	// 明确的“对象而非 JSON 字符串”约束，针对 qwen3.8 的 criteria/analysis 二次编码回归。
	for _, key := range []string{"criteria", "analysis"} {
		property, ok := schema.Properties[key]
		if !ok {
			return Tool{}, fmt.Errorf("align_analyze schema 缺少 %s", key)
		}
		if property.Ref != "" {
			name := strings.TrimPrefix(property.Ref, "#/$defs/")
			definition, ok := schema.Defs[name]
			if !ok {
				return Tool{}, fmt.Errorf("align_analyze schema 找不到 %s 的定义 %s", key, property.Ref)
			}
			property = definition
		}
		property.Type = jsonschema.Object
		property.Ref = ""
		property.Description = "必须直接是 JSON 对象，不得是包含 JSON 的字符串或二次 JSON 编码。"
		property.AdditionalProperties = false
		schema.Properties[key] = property
	}
	schema.Defs = nil
	parameters, err := json.Marshal(schema)
	if err != nil {
		return Tool{}, fmt.Errorf("编码 align_analyze schema: %w", err)
	}
	return Tool{
		Name:        AlignAnalyzeToolName,
		Description: "理解用户目标，同时返回完成标准与任务分析。criteria 和 analysis 必须是直接 JSON 对象，不得是字符串。",
		Parameters:  parameters,
	}, nil
}

// ParsePlanResponse 从 LLM 响应中解析 MissionGraph。
// 使用 jsonschema 的 Unmarshal 方法，相比手写 JSON 解析更可靠。
// 返回解析后的 PlanGoalParams，由调用者转换为 MissionGraph。
func ParsePlanResponse(content string) (*PlanGoalParams, error) {
	// 工具调用信封解包（2026-09-11——实机实证修复）
	// 背景：部分模型（thinking-mode 在 tool_choice 受限时回退纯文本——实机日志
	// `HTTP toolsCall FAILED: The tool_choice parameter does not support being set to
	// required or object in thinking mode, falling back to plain text mode`）会返回
	// **工具调用信封形**而非扁平图：
	//   {"name":"plan_goal","arguments":{"nodes":[...],"edges":[...]}}
	// 此时 MissionGraph 嵌在 arguments 内，顶层无 nodes → 两条解析路径均报「无节点」。
	// 模型输出形制不稳定（同一目标两次运行可给出扁平形与信封形各一），故此处做
	// **形制归一**：顶层无 nodes 时下钻常见信封键（arguments/parameters/input/args）。
	content = unwrapToolCallEnvelope(content)

	// 优先使用 jsonschema 解析（严格模式）
	schema := GeneratePlanSchema()
	var result PlanGoalParams
	if err := schema.Unmarshal(content, &result); err != nil {
		// R-724: jsonschema 解析失败→降级为标准 JSON 解析（兼容 LLM 输出格式差异）
		log.Printf("[llm] jsonschema unmarshal failed: %v — falling back to standard JSON", err)
		if jsonErr := json.Unmarshal([]byte(content), &result); jsonErr != nil {
			return nil, fmt.Errorf("所有解析路径均失败: jsonschema=%w, json=%w", err, jsonErr)
		}
	}
	if len(result.Nodes) == 0 {
		return nil, &PlanParseError{Reason: "MissionGraph 无节点"}
	}
	return &result, nil
}

// unwrapToolCallEnvelope 将工具调用信封形归一为扁平 MissionGraph JSON。
// 输入形如 {"name":"plan_goal","arguments":{...nodes/edges...}[,"id":...]} 时，
// 返回 arguments 的内层对象；否则原样返回（幂等——扁平形不受影响）。
// 容错：非 JSON / 无信封键 / 内层无 nodes → 一律原样返回，交由后续解析路径报错。
func unwrapToolCallEnvelope(content string) string {
	s := content
	// 提取首个 JSON 对象
	if i := strings.Index(s, "{"); i != -1 {
		s = s[i:]
	} else {
		return content
	}
	if j := strings.LastIndex(s, "}"); j != -1 {
		s = s[:j+1]
	}
	probe := map[string]json.RawMessage(nil)
	if err := json.Unmarshal([]byte(s), &probe); err != nil {
		return content
	}
	if _, flat := probe["nodes"]; flat {
		return content // 已是扁平形
	}
	for _, key := range []string{"arguments", "parameters", "input", "args"} {
		raw, ok := probe[key]
		if !ok {
			continue
		}
		inner := map[string]json.RawMessage(nil)
		if err := json.Unmarshal(raw, &inner); err != nil {
			continue
		}
		if _, hasNodes := inner["nodes"]; hasNodes {
			// 注意：本条曾写作 %{name,arguments} —— log.Printf 把 %{ 当动词，go vet 报
			// "format %{ has unknown verb {"，导致 internal/llm 在 `go test` 下 build failed
			// （`go build` 不跑 vet，故此前未暴露）。形制描述改为纯文本，不含 % 字符。
			log.Printf("[llm] 工具调用信封解包: 下钻 %q 取出 MissionGraph（模型输出为 name/arguments 信封形制）", key)
			return string(raw)
		}
	}
	return content
}

// PlanParseError 表示 MissionGraph JSON 解析失败。
type PlanParseError struct {
	Reason string
}

func (e *PlanParseError) Error() string {
	return "plan parse: " + e.Reason
}
