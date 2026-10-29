package missionengine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/llm"
	llmopenai "github.com/goalos/goalos/internal/llm/openai"
	"github.com/goalos/goalos/test/ignitionkit"
	"github.com/sashabaranov/go-openai/jsonschema"
)

var planProductionGoals = []string{
	"用 shell 在 /tmp 创建 hello.txt 内容 Hello World",
	"把一份中文项目周报整理成三条可验证的摘要，并明确完成标准",
	"规划如何统计一个 CSV 销售文件的行数与销售额汇总，只给出分析，不执行命令",
}

// TestOllamaLive_PlanGoalProduction 走真实 GoalAgent.Plan 生产调用点。
// 每次逻辑调用单独记录生产 parse 与独立 schema；它不启动 Goal、点火或执行链。
func TestOllamaLive_PlanGoalProduction(t *testing.T) {
	if os.Getenv("GOALOS_OLLAMA_LIVE") != "1" {
		t.Skip("真实 Ollama 请求默认跳过；显式设置 GOALOS_OLLAMA_LIVE=1 启用")
	}
	n := 20
	if raw := os.Getenv("GOALOS_OLLAMA_PROBE_N"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 20 {
			t.Fatalf("Plan 生产确认要求 GOALOS_OLLAMA_PROBE_N >=20，实得 %q", raw)
		}
		n = parsed
	}
	maxTokens := 8192
	if raw := os.Getenv("GOALOS_OLLAMA_PROBE_MAX_TOKENS"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			t.Fatalf("GOALOS_OLLAMA_PROBE_MAX_TOKENS 必须是正整数: %q", raw)
		}
		maxTokens = parsed
	}
	baseURL := os.Getenv("GOALOS_OLLAMA_URL")
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	model := os.Getenv("GOALOS_OLLAMA_MODEL")
	if model == "" {
		model = "qwen3.8"
	}
	root, err := ignitionkit.DefaultRoot()
	if err != nil {
		t.Fatal(err)
	}
	pack, err := ignitionkit.Create(root, "plan-goal-production", "goal_ignition_001")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Plan 生产探针证据目录：%s", pack.RunDir)
	ignitionkit.RequireOllamaHealthy(t, pack, ignitionkit.LiveHealthConfig{BaseURL: baseURL, Model: model})
	wire := ignitionkit.NewWireRecorder(pack)
	client := NewOllamaClient(model, baseURL, maxTokens)
	probe := &productionProbeClient{client: client}
	agent := NewGoalAgent(probe)
	agent.SetPlanTimeout(5 * time.Minute)

	results := make([]planProductionResult, 0, n)
	for i := 1; i <= n; i++ {
		goalIndex := (i - 1) % len(planProductionGoals)
		goal := planProductionGoals[goalIndex]
		probe.response = nil
		probe.request = nil
		var exchanges []llmopenai.Exchange
		client.SetExchangeObserver(func(observed llmopenai.Exchange) error {
			exchanges = append(exchanges, observed)
			return wire.Record(observed)
		})

		result := planProductionResult{
			alignLiveResult: alignLiveResult{Call: i, StartedAt: time.Now().UTC()},
			GoalIndex:       goalIndex + 1,
			GoalText:        goal,
		}
		ctx := Context{GoalID: fmt.Sprintf("%s-plan-%03d", pack.GoalID, i), GoalText: goal, AnchorCheck: true}
		criteria := &CompletionCriteria{GoalType: "generic", SuccessDefinition: goal, Complexity: "medium"}
		analysis := &TaskAnalysis{Complexity: "medium", SuggestedFlow: "generic-v1", RiskAssessment: "L1", EstimatedSteps: 2}
		started := time.Now()
		graph, planErr := agent.Plan(criteria, analysis, "", ctx)
		result.ElapsedMS = time.Since(started).Milliseconds()
		result.Attempts = len(exchanges)
		if planErr != nil {
			result.Error = planErr.Error()
		}
		if len(exchanges) > 0 {
			last := exchanges[len(exchanges)-1]
			result.StatusCode = last.StatusCode
			result.TransportError = last.TransportError
			populateAlignLiveRawMetrics(&result.alignLiveResult, last.ResponseBody)
		}
		if probe.request == nil {
			result.ProtocolError = "生产 Plan 未发出 Chat 请求"
		} else if err := pack.WriteSensitive(fmt.Sprintf("probe-request-%03d.json", i), mustMarshalProbeJSON(t, probe.request)); err != nil {
			t.Fatalf("记录 Plan 请求，证据无效: %v", err)
		}
		if probe.response != nil {
			result.ContentLen = len(probe.response.Content)
			result.ReasoningLen = len(probe.response.Reasoning)
			result.ToolCalls = len(probe.response.ToolCalls)
			result.Usage = probe.response.Usage
		}
		result.ContextUsage = pack.ContextUsage(livePromptEvalCount(probe.response))
		arguments, protocolErr := planToolArguments(probe.response)
		if protocolErr != nil {
			if result.ProtocolError == "" {
				result.ProtocolError = protocolErr.Error()
			}
		} else {
			rawTypes, stringified, nestedErr := planNestedRawTypes(arguments)
			result.NestedRawTypes = rawTypes
			result.StringifiedNestedFields = stringified
			if nestedErr != nil {
				result.NestedTypeError = nestedErr.Error()
			}
			parsed, parseErr := agent.parseResponse(arguments)
			if parseErr != nil {
				result.ParseError = parseErr.Error()
			} else if parsed == nil || len(parsed.Nodes) == 0 {
				result.ParseError = "生产 parse 返回空图或空节点"
			} else {
				result.NodeCount = len(parsed.Nodes)
				result.EdgeCount = len(parsed.Edges)
			}
			if err := validatePlanIndependentSchema(arguments); err != nil {
				result.SchemaError = err.Error()
			}
		}
		if graph != nil {
			result.ProductionGraphNodes = len(graph.Nodes)
			result.ProductionGraphEdges = len(graph.Edges)
		}
		result.ProductionPlanPass = planErr == nil && graph != nil && len(graph.Nodes) > 0
		result.Success = planReturnedWithin300(result) && result.ContextUsage.PromptEvalCountAvailable && !result.ContextUsage.RedAbove90Percent && len(result.StringifiedNestedFields) == 0 && result.NestedTypeError == "" && result.ProductionPlanPass && result.Error == "" && result.ProtocolError == "" &&
			result.ParseError == "" && result.SchemaError == "" && result.StatusCode >= 200 && result.StatusCode < 300 &&
			result.FinishReason != "length" && result.ToolCalls == 1 && result.ToolCallIDPresent && result.ToolName == llm.PlanGoalToolName
		result.FailureForms = planProductionFailureForms(result)
		results = append(results, result)
		if err := pack.WriteSensitive(fmt.Sprintf("probe-result-%03d.json", i), mustMarshalProbeJSON(t, result)); err != nil {
			t.Fatalf("记录 Plan 逐次指标，证据无效: %v", err)
		}
		t.Logf("Plan probe=%02d goal=%d attempts=%d http=%d finish=%q calls=%d production=%t parse=%q schema=%q success=%t",
			i, goalIndex+1, result.Attempts, result.StatusCode, result.FinishReason, result.ToolCalls,
			result.ProductionPlanPass, result.ParseError, result.SchemaError, result.Success)
	}

	summary := summarizePlanProduction(model, baseURL, maxTokens, results)
	if err := pack.WriteSensitive("probe-results.json", mustMarshalProbeJSON(t, results)); err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteJSON("probe-summary.json", summary); err != nil {
		t.Fatal(err)
	}
	if err := pack.Seal(); err != nil {
		t.Fatal(err)
	}
	t.Logf("Plan 汇总：N=%d production=%d parse=%d schema=%d success=%d failure=%d Wilson95=[%s,%s]",
		summary.N, summary.ProductionPlanPasses, summary.ProductionParsePasses, summary.IndependentSchemaPasses,
		summary.Successes, summary.Failures, summary.AcceptanceWilson95Low, summary.AcceptanceWilson95High)
	if summary.Failures != 0 {
		t.Errorf("Plan 真实生产探针存在失败：%+v", summary.FailureForms)
	}
}

type productionProbeClient struct {
	client   *OllamaClient
	request  *llm.ChatRequest
	response *llm.ChatResponse
}

func (p *productionProbeClient) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	p.request = req
	response, err := p.client.Chat(ctx, req)
	p.response = response
	return response, err
}

func (p *productionProbeClient) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	return nil, fmt.Errorf("Plan 生产探针不支持 ChatStream")
}

type planProductionResult struct {
	alignLiveResult
	GoalIndex               int               `json:"goal_index"`
	GoalText                string            `json:"goal_text"`
	Attempts                int               `json:"attempts"`
	ProductionPlanPass      bool              `json:"production_plan_pass"`
	ProductionGraphNodes    int               `json:"production_graph_nodes"`
	ProductionGraphEdges    int               `json:"production_graph_edges"`
	NodeCount               int               `json:"production_parse_node_count"`
	EdgeCount               int               `json:"production_parse_edge_count"`
	NestedRawTypes          map[string]string `json:"nested_raw_types,omitempty"`
	StringifiedNestedFields []string          `json:"stringified_nested_fields,omitempty"`
	NestedTypeError         string            `json:"nested_type_error,omitempty"`
}

type planProductionSummary struct {
	Model                      string                               `json:"model"`
	BaseURL                    string                               `json:"base_url"`
	MaxTokens                  int                                  `json:"max_tokens"`
	ToolChoice                 llm.ToolChoiceMode                   `json:"tool_choice"`
	N                          int                                  `json:"n"`
	TargetGoalCount            int                                  `json:"target_goal_count"`
	GoalCounts                 map[string]int                       `json:"goal_counts"`
	Attempts                   int                                  `json:"attempts"`
	ReturnedWithin300s         int                                  `json:"returned_within_300s"`
	RightCensored300s          int                                  `json:"right_censored_300s"`
	BudgetAvailabilityRate     float64                              `json:"budget_availability_rate"`
	ConditionalValidityPasses  int                                  `json:"conditional_validity_passes"`
	ConditionalValidityRate    *float64                             `json:"conditional_validity_rate"`
	ProductionPlanPasses       int                                  `json:"production_plan_passes"`
	ProductionParsePasses      int                                  `json:"production_parse_passes"`
	IndependentSchemaPasses    int                                  `json:"independent_schema_passes"`
	Successes                  int                                  `json:"successes"`
	Failures                   int                                  `json:"failures"`
	SuccessRate                float64                              `json:"success_rate"`
	FailureForms               map[string]int                       `json:"failure_forms"`
	CoercedCalls               int                                  `json:"coerced_calls"`
	CoercedCallRate            float64                              `json:"coerced_call_rate"`
	CoercedPathCounts          map[string]int                       `json:"coerced_path_counts"`
	CoercionPolicy             string                               `json:"coercion_policy"`
	PerGoal                    map[string]planProductionGoalSummary `json:"per_goal"`
	GoalNestedRawTypes         map[string]map[string]map[string]int `json:"goal_nested_raw_types"`
	StringifiedNestedCalls     int                                  `json:"stringified_nested_calls"`
	StringifiedNestedFields    map[string]int                       `json:"stringified_nested_fields"`
	GoalStringifiedNestedCalls map[string]int                       `json:"goal_stringified_nested_calls"`
	AcceptanceWilson95Low      string                               `json:"acceptance_wilson_95_low"`
	AcceptanceWilson95High     string                               `json:"acceptance_wilson_95_high"`
	ZeroFailureUpper95         string                               `json:"zero_failure_upper_95,omitempty"`
	SchemaValidationNote       string                               `json:"schema_validation_note"`
}

type planProductionGoalSummary struct {
	N                         int      `json:"n"`
	ReturnedWithin300s        int      `json:"returned_within_300s"`
	RightCensored300s         int      `json:"right_censored_300s"`
	BudgetAvailabilityRate    float64  `json:"budget_availability_rate"`
	ConditionalValidityPasses int      `json:"conditional_validity_passes"`
	ConditionalValidityRate   *float64 `json:"conditional_validity_rate"`
	CompleteValid             int      `json:"complete_valid"`
	CompleteValidRate         float64  `json:"complete_valid_rate"`
}

func validatePlanIndependentSchema(arguments string) error {
	schema := llm.GeneratePlanSchema()
	var decoded interface{}
	if err := schema.Unmarshal(arguments, &decoded); err != nil {
		return err
	}
	return rejectAlignAdditionalProperties(decoded, *schema, jsonschema.CollectDefs(*schema), "$", 0)
}

func planProductionFailureForms(result planProductionResult) []string {
	var forms []string
	responseReceived := result.ElapsedMS < 300000 && result.StatusCode >= 200 && result.StatusCode < 300
	censored := planRightCensored300(result)
	if result.StatusCode != 0 && (result.StatusCode < 200 || result.StatusCode >= 300) {
		forms = append(forms, "http")
	}
	if result.TransportError != "" {
		forms = append(forms, "transport")
	}
	if censored {
		forms = append(forms, "right_censored_300s")
	}
	if result.FinishReason == "length" {
		forms = append(forms, "length")
	}
	if responseReceived && (result.ToolCalls != 1 || !result.ToolCallIDPresent || result.ToolName != llm.PlanGoalToolName) {
		forms = append(forms, "tool_envelope")
	}
	if responseReceived && result.ProtocolError != "" {
		forms = append(forms, "protocol")
	}
	if result.ParseError != "" {
		forms = append(forms, "production_parse")
	}
	if responseReceived && !result.ProductionPlanPass && result.ParseError == "" {
		forms = append(forms, "production_plan")
	}
	if result.SchemaError != "" {
		forms = append(forms, "schema")
	}
	if !result.ContextUsage.PromptEvalCountAvailable || result.ContextUsage.RedAbove90Percent {
		forms = append(forms, "context_budget")
	}
	if len(result.StringifiedNestedFields) != 0 {
		forms = append(forms, "stringified_nested_candidate_A_required")
	}
	if result.NestedTypeError != "" {
		forms = append(forms, "nested_type_audit")
	}
	if len(forms) == 0 && result.Error != "" {
		forms = append(forms, "client")
	}
	return forms
}

func planRawJSONType(value interface{}) string {
	switch value.(type) {
	case map[string]interface{}:
		return "object"
	case []interface{}:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%T", value)
	}
}

func planExpectedContainer(path string) bool {
	switch path {
	case "$.nodes", "$.edges", "$.nodes[]", "$.edges[]":
		return true
	default:
		return false
	}
}

// planNestedRawTypes 只审计原始 arguments；字符串化容器绝不在这里解码后回传。
func planNestedRawTypes(arguments string) (map[string]string, []string, error) {
	var root interface{}
	if err := json.Unmarshal([]byte(arguments), &root); err != nil {
		return nil, nil, err
	}
	types := make(map[string]string)
	stringified := make(map[string]bool)
	var visit func(interface{}, string)
	visit = func(value interface{}, path string) {
		rawType := planRawJSONType(value)
		if previous, exists := types[path]; exists && previous != rawType {
			types[path] = "mixed(" + previous + "," + rawType + ")"
		} else {
			types[path] = rawType
		}
		if text, ok := value.(string); ok && planExpectedContainer(path) {
			trimmed := strings.TrimSpace(text)
			if (strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) ||
				(strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) {
				var nested interface{}
				if json.Unmarshal([]byte(trimmed), &nested) == nil {
					switch nested.(type) {
					case map[string]interface{}, []interface{}:
						stringified[path] = true
					}
				}
			}
		}
		switch typed := value.(type) {
		case map[string]interface{}:
			keys := make([]string, 0, len(typed))
			for key := range typed {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				visit(typed[key], path+"."+key)
			}
		case []interface{}:
			for _, item := range typed {
				visit(item, path+"[]")
			}
		}
	}
	visit(root, "$")
	var fields []string
	for path := range stringified {
		fields = append(fields, path)
	}
	sort.Strings(fields)
	return types, fields, nil
}

func planRightCensored300(result planProductionResult) bool {
	return result.ElapsedMS >= 300000 && !planReturnedWithin300(result)
}

func planReturnedWithin300(result planProductionResult) bool {
	return result.ElapsedMS < 300000 && result.StatusCode >= 200 && result.StatusCode < 300 &&
		result.ProtocolError == "" && result.ToolCalls == 1 && result.ToolCallIDPresent && result.ToolName == llm.PlanGoalToolName
}

func conditionalValidityRate(passes, returned int) *float64 {
	if returned == 0 {
		return nil
	}
	rate := float64(passes) / float64(returned)
	return &rate
}

func summarizePlanProduction(model, baseURL string, maxTokens int, results []planProductionResult) planProductionSummary {
	summary := planProductionSummary{
		Model: model, BaseURL: baseURL, MaxTokens: maxTokens, ToolChoice: llm.ToolChoiceRequired,
		N: len(results), TargetGoalCount: len(planProductionGoals), GoalCounts: make(map[string]int), FailureForms: make(map[string]int),
		CoercedPathCounts: make(map[string]int), PerGoal: make(map[string]planProductionGoalSummary),
		GoalNestedRawTypes:      make(map[string]map[string]map[string]int),
		StringifiedNestedFields: make(map[string]int), GoalStringifiedNestedCalls: make(map[string]int),
		CoercionPolicy:       "生产路径不 coercion；任何诊断性转换必须单列且不得计入原始生产/schema 通过。",
		SchemaValidationNote: "独立校验为 plan_goal schema.Unmarshal 加显式 additionalProperties=false 检查；生产 parse 另列，不用信封 presence 代替。",
	}
	for _, result := range results {
		goal := fmt.Sprintf("G%d", result.GoalIndex)
		goalSummary := summary.PerGoal[goal]
		goalSummary.N++
		summary.GoalCounts[goal]++
		summary.Attempts += result.Attempts
		returned := planReturnedWithin300(result)
		if returned {
			summary.ReturnedWithin300s++
			goalSummary.ReturnedWithin300s++
		} else if planRightCensored300(result) {
			summary.RightCensored300s++
			goalSummary.RightCensored300s++
		}
		if result.ProductionPlanPass {
			summary.ProductionPlanPasses++
		}
		if result.ParseError == "" && result.ProtocolError == "" {
			summary.ProductionParsePasses++
		}
		if result.SchemaError == "" && result.ProtocolError == "" {
			summary.IndependentSchemaPasses++
		}
		if summary.GoalNestedRawTypes[goal] == nil {
			summary.GoalNestedRawTypes[goal] = make(map[string]map[string]int)
		}
		for path, rawType := range result.NestedRawTypes {
			if summary.GoalNestedRawTypes[goal][path] == nil {
				summary.GoalNestedRawTypes[goal][path] = make(map[string]int)
			}
			summary.GoalNestedRawTypes[goal][path][rawType]++
		}
		if len(result.StringifiedNestedFields) != 0 {
			summary.StringifiedNestedCalls++
			summary.GoalStringifiedNestedCalls[goal]++
			for _, path := range result.StringifiedNestedFields {
				summary.StringifiedNestedFields[path]++
			}
		}
		if result.Success {
			summary.Successes++
			summary.ConditionalValidityPasses++
			goalSummary.ConditionalValidityPasses++
			goalSummary.CompleteValid++
		} else {
			summary.Failures++
		}
		for _, form := range result.FailureForms {
			summary.FailureForms[form]++
		}
		goalSummary.BudgetAvailabilityRate = float64(goalSummary.ReturnedWithin300s) / float64(goalSummary.N)
		goalSummary.ConditionalValidityRate = conditionalValidityRate(goalSummary.ConditionalValidityPasses, goalSummary.ReturnedWithin300s)
		goalSummary.CompleteValidRate = float64(goalSummary.CompleteValid) / float64(goalSummary.N)
		summary.PerGoal[goal] = goalSummary
	}
	if summary.N > 0 {
		summary.SuccessRate = float64(summary.Successes) / float64(summary.N)
		summary.BudgetAvailabilityRate = float64(summary.ReturnedWithin300s) / float64(summary.N)
		summary.CoercedCallRate = float64(summary.CoercedCalls) / float64(summary.N)
	}
	summary.ConditionalValidityRate = conditionalValidityRate(summary.ConditionalValidityPasses, summary.ReturnedWithin300s)
	low, high := wilson95(summary.Successes, summary.N)
	summary.AcceptanceWilson95Low = fmt.Sprintf("%.6f", low)
	summary.AcceptanceWilson95High = fmt.Sprintf("%.6f", high)
	if summary.Failures == 0 && summary.N > 0 {
		upper := 1 - math.Pow(0.05, 1/float64(summary.N))
		summary.ZeroFailureUpper95 = fmt.Sprintf("%.6f（精确二项单侧 95%% 上界；不是稳定性证明）", upper)
	}
	return summary
}

func TestPlanIndependentSchemaRejectsBadInput(t *testing.T) {
	valid := `{"nodes":[{"id":"1","type":"action","description":"创建文件","action_type":"shell.execute","target":"printf ok"}],"edges":[]}`
	if err := validatePlanIndependentSchema(valid); err != nil {
		t.Fatalf("真实形状的好输入不得被误拒: %v", err)
	}
	bad := []string{
		`{"nodes":"[{\"id\":\"1\"}]","edges":[]}`,
		`{"nodes":[{"id":1,"type":"action","description":"bad id","action_type":"shell.execute","target":"x"}],"edges":[]}`,
		`{"nodes":[{"id":"1","type":"action","description":"extra","action_type":"shell.execute","target":"x","undeclared":true}],"edges":[]}`,
		`{"nodes":[],"edges":[],"undeclared":true}`,
	}
	for _, input := range bad {
		if err := validatePlanIndependentSchema(input); err == nil {
			t.Errorf("坏输入必须被独立 schema 拒绝: %s", input)
		}
	}
	if !strings.Contains(valid, `"nodes"`) {
		t.Fatal("测试夹具必须包含 nodes")
	}
}
