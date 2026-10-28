package missionengine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/goalos/goalos/internal/llm"
	"github.com/sashabaranov/go-openai/jsonschema"
)

// TestOfflineReplay_AlignAnalyzeRound9 只读既有真实交换，不发起模型请求。
// 新旧证据使用同一个由 AlignAnalyzeTool 生成的独立 schema 校验器。
func TestOfflineReplay_AlignAnalyzeRound9(t *testing.T) {
	newRoot := os.Getenv("GOALOS_ALIGN_REPLAY_NEW")
	oldRoot := os.Getenv("GOALOS_ALIGN_REPLAY_OLD")
	outputRoot := os.Getenv("GOALOS_ALIGN_REPLAY_OUT")
	if newRoot == "" || oldRoot == "" || outputRoot == "" {
		t.Skip("设置 GOALOS_ALIGN_REPLAY_NEW、GOALOS_ALIGN_REPLAY_OLD、GOALOS_ALIGN_REPLAY_OUT 后运行离线回放")
	}
	tool, err := llm.AlignAnalyzeTool()
	if err != nil {
		t.Fatalf("AlignAnalyzeTool: %v", err)
	}
	var schema jsonschema.Definition
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		t.Fatalf("解析独立 schema: %v", err)
	}
	if err := os.MkdirAll(outputRoot, 0700); err != nil {
		t.Fatalf("创建离线回放输出目录: %v", err)
	}

	newResults := make([]alignReplayResult, 0, 20)
	oldResults := make([]alignReplayResult, 0, 20)
	for i := 1; i <= 20; i++ {
		newBody := readReplayWire(t, filepath.Join(newRoot, "llm", fmt.Sprintf("wire-%03d-response.json", i)))
		oldBody := readReplayWire(t, filepath.Join(oldRoot, fmt.Sprintf("wire-%03d-response.json", i)))
		newArguments, err := replayToolArguments(newBody)
		if err != nil {
			t.Fatalf("新协议第 %d 份响应: %v", i, err)
		}
		oldContent, err := replayContent(oldBody)
		if err != nil {
			t.Fatalf("旧协议第 %d 份响应: %v", i, err)
		}
		newResults = append(newResults, replayAlignArguments(&GoalAgent{}, &schema, "new_tool_arguments", i, newArguments, true))
		oldResults = append(oldResults, replayAlignArguments(&GoalAgent{}, &schema, "old_content", i, oldContent, false))
	}

	summary := summarizeAlignReplay(newResults, oldResults)
	summary.OldContentArchivedHEADParserPasses = archivedHEADParserPasses(t, oldRoot)
	writeReplayJSON(t, filepath.Join(outputRoot, "new-protocol-results.json"), newResults)
	writeReplayJSON(t, filepath.Join(outputRoot, "old-content-results.json"), oldResults)
	writeReplayJSON(t, filepath.Join(outputRoot, "replay-summary.json"), summary)
	t.Logf("新协议原样 schema=%d/20；嵌套解码一次后 schema=%d/20；旧 Content 同一 schema=%d/20",
		summary.NewOriginalSchemaPasses, summary.NewNestedDecodedSchemaPasses, summary.OldContentSchemaPasses)
}

type alignReplayResult struct {
	Call                     int      `json:"call"`
	Source                   string   `json:"source"`
	TopLevelKeys             []string `json:"top_level_keys"`
	AnalysisType             string   `json:"analysis_type"`
	AnalysisPrefix           string   `json:"analysis_prefix"`
	CriteriaType             string   `json:"criteria_type"`
	CriteriaPrefix           string   `json:"criteria_prefix"`
	OriginalProductionPass   bool     `json:"original_production_pass"`
	OriginalProductionError  string   `json:"original_production_error,omitempty"`
	OriginalSchemaPass       bool     `json:"original_schema_pass"`
	OriginalSchemaError      string   `json:"original_schema_error,omitempty"`
	OriginalShapeDifferences []string `json:"original_shape_differences,omitempty"`
	NestedDecodedPaths       []string `json:"nested_decoded_paths,omitempty"`
	NestedDecodeError        string   `json:"nested_decode_error,omitempty"`
	NestedProductionPass     *bool    `json:"nested_production_pass,omitempty"`
	NestedProductionError    string   `json:"nested_production_error,omitempty"`
	NestedSchemaPass         *bool    `json:"nested_schema_pass,omitempty"`
	NestedSchemaError        string   `json:"nested_schema_error,omitempty"`
	NestedShapeDifferences   []string `json:"nested_shape_differences,omitempty"`
}

type alignReplaySummary struct {
	NewSamples                         int            `json:"new_samples"`
	OldSamples                         int            `json:"old_samples"`
	NewAnalysisTypes                   map[string]int `json:"new_analysis_types"`
	NewCriteriaTypes                   map[string]int `json:"new_criteria_types"`
	NewOriginalProductionPasses        int            `json:"new_original_production_passes"`
	NewOriginalSchemaPasses            int            `json:"new_original_schema_passes"`
	NewNestedDecodedSchemaPasses       int            `json:"new_nested_decoded_schema_passes"`
	NewNestedDecodedProductionPasses   int            `json:"new_nested_decoded_production_passes"`
	NewNestedDecodedBothPaths          int            `json:"new_nested_decoded_both_paths"`
	NewNestedDecodedAnalysisOnly       int            `json:"new_nested_decoded_analysis_only"`
	NewNestedDecodedCriteriaOnly       int            `json:"new_nested_decoded_criteria_only"`
	OldContentProductionPasses         int            `json:"old_content_current_direct_parser_passes"`
	OldContentArchivedHEADParserPasses int            `json:"old_content_archived_head_parser_passes"`
	OldContentSchemaPasses             int            `json:"old_content_schema_passes"`
	OldContentShapeDifferenceFields    map[string]int `json:"old_content_shape_difference_fields"`
	ParserCriterion                    string         `json:"parser_criterion"`
	Conclusion                         string         `json:"conclusion"`
}

func replayAlignArguments(agent *GoalAgent, schema *jsonschema.Definition, source string, call int, arguments string, tryNested bool) alignReplayResult {
	result := alignReplayResult{Call: call, Source: source}
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(arguments), &object); err != nil {
		result.OriginalProductionError = err.Error()
		result.OriginalSchemaError = err.Error()
		return result
	}
	result.TopLevelKeys = replaySortedKeys(object)
	result.AnalysisType, result.AnalysisPrefix = replayTypeAndPrefix(object["analysis"])
	result.CriteriaType, result.CriteriaPrefix = replayTypeAndPrefix(object["criteria"])
	result.OriginalProductionPass, result.OriginalProductionError = replayProductionParse(agent, arguments)
	result.OriginalSchemaPass, result.OriginalSchemaError = replayIndependentSchema(schema, arguments)
	result.OriginalShapeDifferences = replayShapeDifferences(object)
	if !tryNested {
		return result
	}

	decoded, paths, err := replayDecodeNestedObjectsOnce(object)
	result.NestedDecodedPaths = paths
	if err != nil {
		result.NestedDecodeError = err.Error()
		return result
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		result.NestedDecodeError = err.Error()
		return result
	}
	productionPass, productionError := replayProductionParse(agent, string(encoded))
	schemaPass, schemaError := replayIndependentSchema(schema, string(encoded))
	result.NestedProductionPass = &productionPass
	result.NestedProductionError = productionError
	result.NestedSchemaPass = &schemaPass
	result.NestedSchemaError = schemaError
	result.NestedShapeDifferences = replayShapeDifferences(decoded)
	return result
}

func replayProductionParse(agent *GoalAgent, arguments string) (bool, string) {
	parsed, err := agent.parseAlignAnalyzeResponse(arguments)
	if err != nil {
		return false, err.Error()
	}
	if parsed.Criteria == nil || parsed.Analysis == nil {
		return false, "生产解析结果缺少 criteria 或 analysis"
	}
	return true, ""
}

func replayIndependentSchema(schema *jsonschema.Definition, arguments string) (bool, string) {
	var params llm.AlignAnalyzeParams
	if err := schema.Unmarshal(arguments, &params); err != nil {
		return false, err.Error()
	}
	if params.Criteria == nil || params.Analysis == nil {
		return false, "schema 解析结果缺少 criteria 或 analysis"
	}
	return true, ""
}

func replayDecodeNestedObjectsOnce(object map[string]json.RawMessage) (map[string]json.RawMessage, []string, error) {
	decoded := make(map[string]json.RawMessage, len(object))
	for key, value := range object {
		decoded[key] = value
	}
	var paths []string
	for _, key := range []string{"analysis", "criteria"} {
		raw, ok := object[key]
		if !ok || replayJSONType(raw) != "string" {
			continue
		}
		var nested string
		if err := json.Unmarshal(raw, &nested); err != nil {
			return nil, paths, fmt.Errorf("解码 %s: %w", key, err)
		}
		nested = strings.TrimSpace(nested)
		if nested == "" || nested[0] != '{' || !json.Valid([]byte(nested)) {
			return nil, paths, fmt.Errorf("%s 的字符串内容不是一个 JSON 对象", key)
		}
		decoded[key] = json.RawMessage(nested)
		paths = append(paths, key)
	}
	return decoded, paths, nil
}

func replayToolArguments(body []byte) (string, error) {
	var response struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", err
	}
	if len(response.Choices) != 1 || len(response.Choices[0].Message.ToolCalls) != 1 {
		return "", fmt.Errorf("响应不是恰一个 tool call")
	}
	call := response.Choices[0].Message.ToolCalls[0].Function
	if call.Name != llm.AlignAnalyzeToolName {
		return "", fmt.Errorf("工具名 %q", call.Name)
	}
	return call.Arguments, nil
}

func replayContent(body []byte) (string, error) {
	var response struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", err
	}
	if len(response.Choices) != 1 || strings.TrimSpace(response.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("响应不是恰一个非空 Content")
	}
	return response.Choices[0].Message.Content, nil
}

func readReplayWire(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s: %v", path, err)
	}
	return body
}

func replayTypeAndPrefix(raw json.RawMessage) (string, string) {
	if len(raw) == 0 {
		return "missing", ""
	}
	kind := replayJSONType(raw)
	if kind != "string" {
		return kind, replayPrefix(string(raw), 80)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return kind, "<invalid string>"
	}
	return kind, replayPrefix(value, 80)
}

func replayJSONType(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "missing"
	}
	switch trimmed[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

func replayPrefix(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit])
}

func replayShapeDifferences(object map[string]json.RawMessage) []string {
	expectedTop := map[string]string{"criteria": "object", "analysis": "object"}
	expectedNested := map[string]map[string]string{
		"criteria": {
			"goal_type": "string", "success_definition": "string", "acceptance_criteria": "array",
			"constraints": "array", "must_have": "array", "complexity": "string",
		},
		"analysis": {
			"complexity": "string", "required_capabilities": "array", "suggested_flow": "string",
			"risk_assessment": "string", "estimated_steps": "number", "reasoning": "string",
		},
	}
	var differences []string
	for _, key := range replaySortedKeys(object) {
		if _, ok := expectedTop[key]; !ok {
			differences = append(differences, key+":unexpected")
		}
	}
	for _, key := range []string{"criteria", "analysis"} {
		raw, ok := object[key]
		if !ok {
			differences = append(differences, key+":missing")
			continue
		}
		if kind := replayJSONType(raw); kind != "object" {
			differences = append(differences, key+":expected_object_got_"+kind)
			continue
		}
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw, &nested) != nil {
			differences = append(differences, key+":invalid_object")
			continue
		}
		for _, nestedKey := range replaySortedKeys(nested) {
			if _, ok := expectedNested[key][nestedKey]; !ok {
				differences = append(differences, key+"."+nestedKey+":unexpected")
			}
		}
		for nestedKey, expectedType := range expectedNested[key] {
			nestedRaw, ok := nested[nestedKey]
			path := key + "." + nestedKey
			if !ok {
				differences = append(differences, path+":missing")
				continue
			}
			if actualType := replayJSONType(nestedRaw); actualType != expectedType {
				differences = append(differences, path+":expected_"+expectedType+"_got_"+actualType)
			}
		}
	}
	sort.Strings(differences)
	return differences
}

func replaySortedKeys(object map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func archivedHEADParserPasses(t *testing.T, oldRoot string) int {
	t.Helper()
	var results []struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(readReplayWire(t, filepath.Join(oldRoot, "probe-results.json")), &results); err != nil {
		t.Fatalf("解析旧 HEAD 对照汇总: %v", err)
	}
	passes := 0
	for _, result := range results {
		if result.Success {
			passes++
		}
	}
	return passes
}

func summarizeAlignReplay(newResults, oldResults []alignReplayResult) alignReplaySummary {
	summary := alignReplaySummary{
		NewSamples: len(newResults), OldSamples: len(oldResults),
		NewAnalysisTypes: make(map[string]int), NewCriteriaTypes: make(map[string]int),
		OldContentShapeDifferenceFields: make(map[string]int),
	}
	for _, result := range newResults {
		summary.NewAnalysisTypes[result.AnalysisType]++
		summary.NewCriteriaTypes[result.CriteriaType]++
		if result.OriginalProductionPass {
			summary.NewOriginalProductionPasses++
		}
		if result.OriginalSchemaPass {
			summary.NewOriginalSchemaPasses++
		}
		if result.NestedSchemaPass != nil && *result.NestedSchemaPass {
			summary.NewNestedDecodedSchemaPasses++
		}
		if result.NestedProductionPass != nil && *result.NestedProductionPass {
			summary.NewNestedDecodedProductionPasses++
		}
		switch strings.Join(result.NestedDecodedPaths, ",") {
		case "analysis,criteria":
			summary.NewNestedDecodedBothPaths++
		case "analysis":
			summary.NewNestedDecodedAnalysisOnly++
		case "criteria":
			summary.NewNestedDecodedCriteriaOnly++
		}
	}
	for _, result := range oldResults {
		if result.OriginalProductionPass {
			summary.OldContentProductionPasses++
		}
		if result.OriginalSchemaPass {
			summary.OldContentSchemaPasses++
		}
		for _, field := range result.OriginalShapeDifferences {
			summary.OldContentShapeDifferenceFields[field]++
		}
	}
	summary.Conclusion = fmt.Sprintf("嵌套解码一次使独立 schema 通过 %d/%d；这是离线反事实测量，不证明 A/B schema 修复，也不授权生产采用 coercion。", summary.NewNestedDecodedSchemaPasses, len(newResults))
	summary.ParserCriterion = "original_production_pass 对两组均表示当前工作树的直接对象 parser；old_content_archived_head_parser_passes 单独保留第九轮 HEAD parser 的 20/20 接受数。二者不可混写。"
	return summary
}

func writeReplayJSON(t *testing.T, path string, value interface{}) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatalf("编码 %s: %v", path, err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatalf("创建 %s: %v", path, err)
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		t.Fatalf("写入 %s: %v", path, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("关闭 %s: %v", path, err)
	}
}
