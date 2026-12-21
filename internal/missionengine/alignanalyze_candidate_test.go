package missionengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/sashabaranov/go-openai/jsonschema"
)

const (
	alignCoercionMaxDepth = 8
	alignCoercionMaxBytes = 1 << 20
	alignCoercionMaxPaths = 32
)

const validAlignCandidateArguments = `{"criteria":{"goal_type":"automation","success_definition":"完成固定目标","acceptance_criteria":["结果可验证"],"constraints":[],"must_have":["结果"],"complexity":"low"},"analysis":{"complexity":"low","required_capabilities":["shell.execute"],"suggested_flow":"generic-v1","risk_assessment":"L1","estimated_steps":1,"reasoning":"确定性测试"}}`

var alignCandidateGoalTypes = []string{
	"code_generation", "data_analysis", "research", "content_creation", "automation", "generic",
}

type alignFlatParams struct {
	CriteriaGoalType             string   `json:"criteria_goal_type"`
	CriteriaSuccessDefinition    string   `json:"criteria_success_definition"`
	CriteriaAcceptanceCriteria   []string `json:"criteria_acceptance_criteria"`
	CriteriaConstraints          []string `json:"criteria_constraints"`
	CriteriaMustHave             []string `json:"criteria_must_have"`
	CriteriaComplexity           string   `json:"criteria_complexity"`
	AnalysisComplexity           string   `json:"analysis_complexity"`
	AnalysisRequiredCapabilities []string `json:"analysis_required_capabilities"`
	AnalysisSuggestedFlow        string   `json:"analysis_suggested_flow"`
	AnalysisRiskAssessment       string   `json:"analysis_risk_assessment"`
	AnalysisEstimatedSteps       int      `json:"analysis_estimated_steps"`
	AnalysisReasoning            string   `json:"analysis_reasoning"`
}

type alignNestedCoercionError struct{ Reason string }

func (e *alignNestedCoercionError) Error() string { return e.Reason }

func alignNestedCoercionErrorf(format string, args ...interface{}) error {
	return &alignNestedCoercionError{Reason: fmt.Sprintf(format, args...)}
}

func alignCandidateProtocol(candidate, goal string, ctx Context) (llm.Tool, jsonschema.Definition, string, error) {
	tool, err := llm.AlignAnalyzeTool()
	if err != nil {
		return llm.Tool{}, jsonschema.Definition{}, "", err
	}
	var schema jsonschema.Definition
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		return llm.Tool{}, jsonschema.Definition{}, "", err
	}
	prompt := (&GoalAgent{}).buildAlignAnalyzePrompt(goal, ctx)

	switch candidate {
	case "A":
		for _, key := range []string{"criteria", "analysis"} {
			property := schema.Properties[key]
			if property.Ref != "" {
				name := strings.TrimPrefix(property.Ref, "#/$defs/")
				definition, ok := schema.Defs[name]
				if !ok {
					return llm.Tool{}, jsonschema.Definition{}, "", fmt.Errorf("A 找不到 %s 的定义 %s", key, property.Ref)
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
		tool.Description = "理解用户目标，同时返回完成标准与任务分析。criteria 和 analysis 必须是直接 JSON 对象，不得是字符串。"
		if !strings.Contains(prompt, alignDirectObjectNotice) {
			prompt = strings.Replace(prompt, "## 核心约束", "## 核心约束\n- "+alignDirectObjectNotice, 1)
		}
	case "B":
		flatSchema, err := jsonschema.GenerateSchemaForType(alignFlatParams{})
		if err != nil {
			return llm.Tool{}, jsonschema.Definition{}, "", err
		}
		schema = *flatSchema
		tool.Description = "理解用户目标，以十二个顶层字段返回完成标准与任务分析；不得嵌套对象或 JSON 字符串。"
		prompt = buildAlignFlatPrompt(goal, ctx)
	case "C":
		// 使用当前生产 schema 和 prompt，只在参数解析前施加 schema 指向的安全网。
	default:
		return llm.Tool{}, jsonschema.Definition{}, "", fmt.Errorf("未知 Align 候选 %q", candidate)
	}

	parameters, err := json.Marshal(schema)
	if err != nil {
		return llm.Tool{}, jsonschema.Definition{}, "", err
	}
	tool.Parameters = parameters
	return tool, schema, prompt, nil
}

func buildAlignFlatPrompt(goal string, ctx Context) string {
	prompt := `你是 GoalOS 的目标理解引擎。必须调用 align_analyze 工具，不输出额外文字。
参数只允许以下十二个顶层字段，不得构造 criteria/analysis 嵌套对象，不得把 JSON 放进字符串：
- criteria_goal_type: code_generation | data_analysis | research | content_creation | automation | generic
- criteria_success_definition: 成功完成目标的自然语言定义
- criteria_acceptance_criteria: 字符串数组，可验证的验收条件
- criteria_constraints: 字符串数组，目标约束
- criteria_must_have: 字符串数组，必须产出物
- criteria_complexity: low | medium | high | extreme
- analysis_complexity: low | medium | high | extreme
- analysis_required_capabilities: 字符串数组，所需能力
- analysis_suggested_flow: code-project-v1 | data-analysis-v1 | generic-v1
- analysis_risk_assessment: L0 | L1 | L2 | L3 | L4 | L5
- analysis_estimated_steps: 整数，预估步骤数
- analysis_reasoning: 推荐此 Flow 的理由
所有字段都必须提供。`
	if ctx.AnchorCheck {
		prompt += "\nGoalAnchor 激活：请对照原始目标检查是否偏离。"
	}
	return prompt + "\n"
}

func parseAlignFlatArguments(arguments string) (*llm.AlignAnalyzeParams, error) {
	var flat alignFlatParams
	if err := json.Unmarshal([]byte(arguments), &flat); err != nil {
		return nil, fmt.Errorf("压平 Align+Analyze JSON 解析失败: %w", err)
	}
	return &llm.AlignAnalyzeParams{
		Criteria: &llm.AlignAnalyzeCriteria{
			GoalType: flat.CriteriaGoalType, SuccessDefinition: flat.CriteriaSuccessDefinition,
			AcceptanceCriteria: flat.CriteriaAcceptanceCriteria, Constraints: flat.CriteriaConstraints,
			MustHave: flat.CriteriaMustHave, Complexity: flat.CriteriaComplexity,
		},
		Analysis: &llm.AlignAnalyzeAnalysis{
			Complexity: flat.AnalysisComplexity, RequiredCapabilities: flat.AnalysisRequiredCapabilities,
			SuggestedFlow: flat.AnalysisSuggestedFlow, RiskAssessment: flat.AnalysisRiskAssessment,
			EstimatedSteps: flat.AnalysisEstimatedSteps, Reasoning: flat.AnalysisReasoning,
		},
	}, nil
}

// coerceAlignNestedJSON 是候选 C 的探针实现；未被 A/B 或生产 parser 隐式调用。
func coerceAlignNestedJSON(arguments string, schema jsonschema.Definition) (string, []string, error) {
	if len(arguments) > alignCoercionMaxBytes {
		return "", nil, alignNestedCoercionErrorf("嵌套参数超过 %d 字节限制", alignCoercionMaxBytes)
	}
	var value interface{}
	if err := json.Unmarshal([]byte(arguments), &value); err != nil {
		return "", nil, alignNestedCoercionErrorf("参数不是合法 JSON: %v", err)
	}
	defs := jsonschema.CollectDefs(schema)
	paths := make([]string, 0, 2)
	coerced, err := walkAlignNestedSchema(value, schema, defs, "$", 0, &paths)
	if err != nil {
		return "", nil, err
	}
	if !jsonschema.Validate(schema, coerced) {
		return "", nil, alignNestedCoercionErrorf("嵌套解码后仍未通过完整 schema")
	}
	if err := rejectAlignAdditionalProperties(coerced, schema, defs, "$", 0); err != nil {
		return "", nil, err
	}
	encoded, err := json.Marshal(coerced)
	if err != nil {
		return "", nil, alignNestedCoercionErrorf("重编码嵌套参数失败: %v", err)
	}
	return string(encoded), paths, nil
}

func walkAlignNestedSchema(value interface{}, schema jsonschema.Definition, defs map[string]jsonschema.Definition, path string, depth int, paths *[]string) (interface{}, error) {
	if depth > alignCoercionMaxDepth {
		return nil, alignNestedCoercionErrorf("路径 %s 超过嵌套深度 %d", path, alignCoercionMaxDepth)
	}
	if schema.Ref != "" {
		resolved, ok := defs[schema.Ref]
		if !ok {
			return nil, alignNestedCoercionErrorf("路径 %s 的 schema 引用 %s 不存在", path, schema.Ref)
		}
		schema = resolved
	}
	if schema.Type != jsonschema.Object && schema.Type != jsonschema.Array {
		// 包括 schema.Type=String：其内容即使看似 JSON 也绝不二次解码。
		return value, nil
	}
	if text, ok := value.(string); ok {
		if len(text) > alignCoercionMaxBytes {
			return nil, alignNestedCoercionErrorf("路径 %s 的字符串超过 %d 字节限制", path, alignCoercionMaxBytes)
		}
		if len(*paths) >= alignCoercionMaxPaths {
			return nil, alignNestedCoercionErrorf("嵌套解码路径超过 %d 个限制", alignCoercionMaxPaths)
		}
		var decoded interface{}
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			return nil, alignNestedCoercionErrorf("路径 %s 的字符串不是合法 JSON: %v", path, err)
		}
		if schema.Type == jsonschema.Object {
			if _, ok := decoded.(map[string]interface{}); !ok {
				return nil, alignNestedCoercionErrorf("路径 %s 按 schema 应为 object，字符串解码后不是 object", path)
			}
		} else if _, ok := decoded.([]interface{}); !ok {
			return nil, alignNestedCoercionErrorf("路径 %s 按 schema 应为 array，字符串解码后不是 array", path)
		}
		value = decoded
		*paths = append(*paths, path)
	}

	switch schema.Type {
	case jsonschema.Object:
		object, ok := value.(map[string]interface{})
		if !ok {
			return nil, alignNestedCoercionErrorf("路径 %s 按 schema 应为 object", path)
		}
		for key, property := range schema.Properties {
			child, exists := object[key]
			if !exists {
				continue
			}
			walked, err := walkAlignNestedSchema(child, property, defs, path+"."+key, depth+1, paths)
			if err != nil {
				return nil, err
			}
			object[key] = walked
		}
	case jsonschema.Array:
		array, ok := value.([]interface{})
		if !ok {
			return nil, alignNestedCoercionErrorf("路径 %s 按 schema 应为 array", path)
		}
		if schema.Items == nil {
			return nil, alignNestedCoercionErrorf("路径 %s 的 array schema 缺少 items", path)
		}
		for i := range array {
			walked, err := walkAlignNestedSchema(array[i], *schema.Items, defs, fmt.Sprintf("%s[%d]", path, i), depth+1, paths)
			if err != nil {
				return nil, err
			}
			array[i] = walked
		}
	}
	return value, nil
}

func rejectAlignAdditionalProperties(value interface{}, schema jsonschema.Definition, defs map[string]jsonschema.Definition, path string, depth int) error {
	if depth > alignCoercionMaxDepth {
		return alignNestedCoercionErrorf("路径 %s 超过 additionalProperties 检查深度", path)
	}
	if schema.Ref != "" {
		resolved, ok := defs[schema.Ref]
		if !ok {
			return alignNestedCoercionErrorf("路径 %s 的 schema 引用 %s 不存在", path, schema.Ref)
		}
		schema = resolved
	}
	switch schema.Type {
	case jsonschema.Object:
		object, ok := value.(map[string]interface{})
		if !ok {
			return nil // 类型由完整 schema 校验报告。
		}
		if disabled, ok := schema.AdditionalProperties.(bool); ok && !disabled {
			for key := range object {
				if _, declared := schema.Properties[key]; !declared {
					return alignNestedCoercionErrorf("路径 %s 含 additionalProperties=false 禁止的字段 %s", path, key)
				}
			}
		}
		for key, property := range schema.Properties {
			if child, exists := object[key]; exists {
				if err := rejectAlignAdditionalProperties(child, property, defs, path+"."+key, depth+1); err != nil {
					return err
				}
			}
		}
	case jsonschema.Array:
		array, ok := value.([]interface{})
		if ok && schema.Items != nil {
			for i := range array {
				if err := rejectAlignAdditionalProperties(array[i], *schema.Items, defs, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func TestAlignCandidateProtocolShapes(t *testing.T) {
	ctx := Context{GoalID: "goal-candidate", AnchorCheck: true}
	for _, candidate := range []string{"A", "B", "C"} {
		t.Run(candidate, func(t *testing.T) {
			tool, schema, prompt, err := alignCandidateProtocol(candidate, "把周报生成自动化", ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tool.Name != llm.AlignAnalyzeToolName || !json.Valid(tool.Parameters) {
				t.Fatalf("候选工具协议无效: %+v", tool)
			}
			for _, goalType := range alignCandidateGoalTypes {
				if !strings.Contains(prompt, goalType) {
					t.Errorf("候选 prompt 缺权威词表值 %s", goalType)
				}
			}
			if strings.Contains(prompt, `"other"`) {
				t.Error("候选 prompt 不得教规格外 other")
			}
			switch candidate {
			case "A":
				for _, key := range []string{"criteria", "analysis"} {
					property := schema.Properties[key]
					if property.Ref != "" || property.Type != jsonschema.Object || len(property.Properties) == 0 || property.Description == "" {
						t.Errorf("A 的 %s 必须是带描述的直接嵌套 object: %+v", key, property)
					}
					if disabled, ok := property.AdditionalProperties.(bool); !ok || disabled {
						t.Errorf("A 的 %s 必须 additionalProperties=false", key)
					}
				}
			case "B":
				if len(schema.Properties) != 12 || len(schema.Required) != 12 {
					t.Fatalf("B 必须有 12 个顶层 required 字段: properties=%d required=%d", len(schema.Properties), len(schema.Required))
				}
				if _, exists := schema.Properties["criteria"]; exists {
					t.Error("B 不得保留嵌套 criteria")
				}
				if _, exists := schema.Properties["analysis"]; exists {
					t.Error("B 不得保留嵌套 analysis")
				}
			case "C":
				current, err := llm.AlignAnalyzeTool()
				if err != nil {
					t.Fatal(err)
				}
				currentPrompt := (&GoalAgent{}).buildAlignAnalyzePrompt("把周报生成自动化", ctx)
				if tool.Description != current.Description || string(tool.Parameters) != string(current.Parameters) || prompt != currentPrompt {
					t.Error("C 必须保持当前生产 schema 和 prompt，不暗用 A")
				}
			}
		})
	}
}

func TestAlignNestedCoercionBadInputAndStringFields(t *testing.T) {
	tool, err := llm.AlignAnalyzeTool()
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Definition
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	valid := validAlignCandidateArguments
	coerced, paths, err := coerceAlignNestedJSON(valid, schema)
	if err != nil || len(paths) != 0 {
		t.Fatalf("合法直接对象应零 coercion: paths=%v err=%v", paths, err)
	}
	var direct map[string]interface{}
	if err := json.Unmarshal([]byte(coerced), &direct); err != nil {
		t.Fatal(err)
	}
	if len(direct) != 2 {
		t.Fatalf("直接对象形状被意外改变: %v", direct)
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(valid), &object); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"criteria", "analysis"} {
		var nested json.RawMessage
		if err := json.Unmarshal(object[key], &nested); err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(string(nested))
		object[key] = encoded
	}
	doubleEncoded, _ := json.Marshal(object)
	if _, paths, err := coerceAlignNestedJSON(string(doubleEncoded), schema); err != nil || len(paths) != 2 {
		t.Fatalf("schema 声明对象的两个字符串应各解码一次: paths=%v err=%v", paths, err)
	}

	var withJSONText map[string]interface{}
	if err := json.Unmarshal([]byte(valid), &withJSONText); err != nil {
		t.Fatal(err)
	}
	withJSONText["analysis"].(map[string]interface{})["reasoning"] = `{"not":"a nested object"}`
	textArguments, _ := json.Marshal(withJSONText)
	if _, paths, err := coerceAlignNestedJSON(string(textArguments), schema); err != nil || len(paths) != 0 {
		t.Fatalf("schema 声明 string 的字段不得二次解码: paths=%v err=%v", paths, err)
	}

	var arrayString map[string]interface{}
	if err := json.Unmarshal([]byte(valid), &arrayString); err != nil {
		t.Fatal(err)
	}
	arrayString["analysis"].(map[string]interface{})["required_capabilities"] = `["shell.execute"]`
	arrayArguments, _ := json.Marshal(arrayString)
	if _, paths, err := coerceAlignNestedJSON(string(arrayArguments), schema); err != nil || len(paths) != 1 || paths[0] != "$.analysis.required_capabilities" {
		t.Fatalf("schema 声明 array 的字符串应只在该路径解码: paths=%v err=%v", paths, err)
	}

	badCases := map[string]string{
		"非法嵌套 JSON": strings.Replace(valid, `"complexity":"low"`, `"complexity":"low"`, 1),
		"缺字段":       `{"criteria":{},"analysis":{}}`,
		"额外字段":      strings.TrimSuffix(valid, "}") + `,"unexpected":true}`,
		"错误嵌套类型":    `{"criteria":"[]","analysis":{}}`,
	}
	// 单独构造非法嵌套 JSON，避免依赖文本替换碰巧命中。
	badCases["非法嵌套 JSON"] = `{"criteria":"{not-json}","analysis":{}}`
	for name, input := range badCases {
		t.Run(name, func(t *testing.T) {
			_, _, err := coerceAlignNestedJSON(input, schema)
			if err == nil {
				t.Fatal("坏输入必须 fail-closed")
			}
			var typed *alignNestedCoercionError
			if !errors.As(err, &typed) {
				t.Fatalf("错误必须可 errors.As: %T %v", err, err)
			}
		})
	}

	oversized := `{"criteria":"` + strings.Repeat("x", alignCoercionMaxBytes+1) + `","analysis":{}}`
	if _, _, err := coerceAlignNestedJSON(oversized, schema); err == nil {
		t.Fatal("超限字符串必须拒绝")
	}
	deepSchema := jsonschema.Definition{Type: jsonschema.Object, AdditionalProperties: false}
	for i := 0; i < alignCoercionMaxDepth+2; i++ {
		deepSchema = jsonschema.Definition{
			Type: jsonschema.Object, AdditionalProperties: false,
			Properties: map[string]jsonschema.Definition{"x": deepSchema},
		}
	}
	var deepValue interface{} = map[string]interface{}{}
	for i := 0; i < alignCoercionMaxDepth+2; i++ {
		deepValue = map[string]interface{}{"x": deepValue}
	}
	encodedDeep, _ := json.Marshal(deepValue)
	if _, _, err := coerceAlignNestedJSON(string(encodedDeep), deepSchema); err == nil {
		t.Fatal("超深对象必须拒绝")
	}
}
