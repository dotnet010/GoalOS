package missionengine

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/llm"
	llmopenai "github.com/goalos/goalos/internal/llm/openai"
	"github.com/goalos/goalos/test/ignitionkit"
	"github.com/sashabaranov/go-openai/jsonschema"
)

// TestOllamaLive_AlignAnalyzeProduction 在选中设计接入生产后运行确认。
// 它调用真实 GoalAgent.Align/Analyze，保留生产 Named ToolChoice；不以筛选探针的 Required 代替。
func TestOllamaLive_AlignAnalyzeProduction(t *testing.T) {
	if os.Getenv("GOALOS_OLLAMA_LIVE") != "1" {
		t.Skip("真实 Ollama 请求默认跳过；显式设置 GOALOS_OLLAMA_LIVE=1 启用")
	}
	candidate := os.Getenv("GOALOS_ALIGN_PRODUCTION_CANDIDATE")
	if candidate != "A" && candidate != "B" && candidate != "C" {
		t.Fatal("GOALOS_ALIGN_PRODUCTION_CANDIDATE 必须显式记录已接入生产的 A、B 或 C")
	}
	n := 20
	if raw := os.Getenv("GOALOS_OLLAMA_PROBE_N"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 20 {
			t.Fatalf("Align 生产确认要求 GOALOS_OLLAMA_PROBE_N >=20，实得 %q", raw)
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
	pack, err := ignitionkit.Create(root, "align-analyze-production-"+strings.ToLower(candidate), "goal_ignition_001")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Align/Analyze 生产确认证据目录：%s", pack.RunDir)
	ignitionkit.RequireOllamaHealthy(t, pack, ignitionkit.LiveHealthConfig{BaseURL: baseURL, Model: model})
	wire := ignitionkit.NewWireRecorder(pack)
	client := NewOllamaClient(model, baseURL, maxTokens)
	probe := &productionProbeClient{client: client}
	agent := NewGoalAgent(probe)
	tool, err := llm.AlignAnalyzeTool()
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Definition
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		t.Fatal(err)
	}

	results := make([]alignProductionResult, 0, n)
	for i := 1; i <= n; i++ {
		goalIndex := (i - 1) % len(alignCandidateGoals)
		goal := alignCandidateGoals[goalIndex]
		probe.response = nil
		probe.request = nil
		var exchanges []llmopenai.Exchange
		client.SetExchangeObserver(func(observed llmopenai.Exchange) error {
			exchanges = append(exchanges, observed)
			return wire.Record(observed)
		})

		result := alignProductionResult{
			alignLiveResult: alignLiveResult{Call: i, StartedAt: time.Now().UTC()},
			Candidate:       candidate,
			GoalIndex:       goalIndex + 1,
			GoalText:        goal,
		}
		ctx := Context{GoalID: fmt.Sprintf("%s-align-%03d", pack.GoalID, i), GoalText: goal, AnchorCheck: true}
		started := time.Now()
		criteria, alignErr := agent.Align(goal, ctx)
		result.ElapsedMS = time.Since(started).Milliseconds()
		result.Attempts = len(exchanges)
		if alignErr != nil {
			result.AlignError = alignErr.Error()
			result.Error = alignErr.Error()
		} else if criteria == nil {
			result.AlignError = "生产 Align 返回 nil criteria"
			result.Error = result.AlignError
		} else {
			beforeAnalyze := len(exchanges)
			analysis, analyzeErr := agent.Analyze(criteria, ctx)
			result.AnalyzeCachePass = analyzeErr == nil && analysis != nil && len(exchanges) == beforeAnalyze
			if analyzeErr != nil {
				result.AnalyzeError = analyzeErr.Error()
				result.Error = analyzeErr.Error()
			} else if analysis == nil {
				result.AnalyzeError = "生产 Analyze 返回 nil analysis"
				result.Error = result.AnalyzeError
			} else if len(exchanges) != beforeAnalyze {
				result.AnalyzeError = "Analyze 未复用同一 Align 调用缓存，产生了额外 HTTP 请求"
				result.Error = result.AnalyzeError
			}
		}
		if len(exchanges) > 0 {
			last := exchanges[len(exchanges)-1]
			result.StatusCode = last.StatusCode
			result.TransportError = last.TransportError
			populateAlignLiveRawMetrics(&result.alignLiveResult, last.ResponseBody)
		}
		if probe.request == nil {
			result.ProtocolError = "生产 Align 未发出 Chat 请求"
		} else {
			if probe.request.ToolChoice.Mode != llm.ToolChoiceNamed || probe.request.ToolChoice.Name != llm.AlignAnalyzeToolName {
				result.ProtocolError = fmt.Sprintf("生产 ToolChoice 不是 named align_analyze: %+v", probe.request.ToolChoice)
			}
			if err := pack.WriteSensitive(fmt.Sprintf("probe-request-%03d.json", i), mustMarshalProbeJSON(t, probe.request)); err != nil {
				t.Fatalf("记录 Align 生产请求，证据无效: %v", err)
			}
		}
		if probe.response != nil {
			result.ContentLen = len(probe.response.Content)
			result.ReasoningLen = len(probe.response.Reasoning)
			result.ToolCalls = len(probe.response.ToolCalls)
			result.Usage = probe.response.Usage
		}
		result.ContextUsage = pack.ContextUsage(livePromptEvalCount(probe.response))
		arguments, protocolErr := alignAnalyzeToolArguments(probe.response)
		if protocolErr != nil {
			if result.ProtocolError == "" {
				result.ProtocolError = protocolErr.Error()
			}
		} else {
			var rawDecoded interface{}
			if err := schema.Unmarshal(arguments, &rawDecoded); err != nil {
				result.RawSchemaError = err.Error()
			}
			schemaArguments := arguments
			coerced, paths, coercionErr := coerceAlignNestedJSON(arguments, schema)
			result.CoercedPaths = paths
			result.CoercedCall = len(paths) > 0
			if candidate == "C" {
				if coercionErr != nil {
					result.SchemaError = coercionErr.Error()
				} else {
					schemaArguments = coerced
				}
			}
			if result.SchemaError == "" {
				var decoded interface{}
				if err := schema.Unmarshal(schemaArguments, &decoded); err != nil {
					result.SchemaError = err.Error()
				} else if err := rejectAlignAdditionalProperties(decoded, schema, jsonschema.CollectDefs(schema), "$", 0); err != nil {
					result.SchemaError = err.Error()
				}
			}
			if candidate != "C" && len(paths) != 0 {
				result.ParseError = "A/B 生产确认不得发生嵌套 coercion"
			}
		}
		result.ProductionPass = alignErr == nil && criteria != nil && result.AnalyzeCachePass
		result.Success = result.ContextUsage.PromptEvalCountAvailable && !result.ContextUsage.RedAbove90Percent && result.ProductionPass && result.Error == "" && result.ProtocolError == "" && result.ParseError == "" &&
			result.SchemaError == "" && result.StatusCode >= 200 && result.StatusCode < 300 && result.FinishReason != "length" &&
			result.ToolCalls == 1 && result.ToolCallIDPresent && result.ToolName == llm.AlignAnalyzeToolName &&
			(candidate == "C" || !result.CoercedCall)
		result.FailureForms = alignProductionFailureForms(result)
		results = append(results, result)
		if err := pack.WriteSensitive(fmt.Sprintf("probe-result-%03d.json", i), mustMarshalProbeJSON(t, result)); err != nil {
			t.Fatalf("记录 Align 生产逐次指标，证据无效: %v", err)
		}
		t.Logf("Align production=%s probe=%02d goal=%d attempts=%d http=%d finish=%q calls=%d align=%t analyze_cache=%t raw_schema=%q schema=%q coerced=%v success=%t",
			candidate, i, goalIndex+1, result.Attempts, result.StatusCode, result.FinishReason, result.ToolCalls,
			alignErr == nil && criteria != nil, result.AnalyzeCachePass, result.RawSchemaError, result.SchemaError, result.CoercedPaths, result.Success)
	}

	summary := summarizeAlignProduction(model, baseURL, maxTokens, candidate, results)
	if err := pack.WriteSensitive("probe-results.json", mustMarshalProbeJSON(t, results)); err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteJSON("probe-summary.json", summary); err != nil {
		t.Fatal(err)
	}
	if err := pack.Seal(); err != nil {
		t.Fatal(err)
	}
	t.Logf("Align 生产确认：N=%d production=%d schema=%d raw_schema=%d success=%d failure=%d coerced=%d Wilson95=[%s,%s]",
		summary.N, summary.ProductionPasses, summary.IndependentSchemaPasses, summary.RawSchemaPasses,
		summary.Successes, summary.Failures, summary.CoercedCalls, summary.AcceptanceWilson95Low, summary.AcceptanceWilson95High)
	if summary.Failures != 0 {
		t.Errorf("Align/Analyze 生产确认存在失败：%+v", summary.FailureForms)
	}
}

type alignProductionResult struct {
	alignLiveResult
	Candidate        string   `json:"candidate"`
	GoalIndex        int      `json:"goal_index"`
	GoalText         string   `json:"goal_text"`
	Attempts         int      `json:"attempts"`
	AlignError       string   `json:"align_error,omitempty"`
	AnalyzeError     string   `json:"analyze_error,omitempty"`
	AnalyzeCachePass bool     `json:"analyze_cache_pass"`
	ProductionPass   bool     `json:"production_pass"`
	RawSchemaError   string   `json:"raw_schema_error,omitempty"`
	CoercedPaths     []string `json:"coerced_paths,omitempty"`
	CoercedCall      bool     `json:"coerced_call"`
}

type alignProductionSummary struct {
	Model                   string             `json:"model"`
	BaseURL                 string             `json:"base_url"`
	MaxTokens               int                `json:"max_tokens"`
	ToolChoice              llm.ToolChoiceMode `json:"tool_choice"`
	ToolName                string             `json:"tool_name"`
	Candidate               string             `json:"candidate"`
	N                       int                `json:"n"`
	TargetGoalCount         int                `json:"target_goal_count"`
	GoalCounts              map[string]int     `json:"goal_counts"`
	Attempts                int                `json:"attempts"`
	ProductionPasses        int                `json:"production_align_analyze_passes"`
	RawSchemaPasses         int                `json:"raw_independent_schema_passes"`
	IndependentSchemaPasses int                `json:"independent_schema_passes"`
	CoercedCalls            int                `json:"coerced_calls"`
	CoercedCallRate         float64            `json:"coerced_call_rate"`
	CoercedPathCounts       map[string]int     `json:"coerced_path_counts"`
	Successes               int                `json:"successes"`
	Failures                int                `json:"failures"`
	SuccessRate             float64            `json:"success_rate"`
	FailureForms            map[string]int     `json:"failure_forms"`
	AcceptanceWilson95Low   string             `json:"acceptance_wilson_95_low"`
	AcceptanceWilson95High  string             `json:"acceptance_wilson_95_high"`
	ZeroFailureUpper95      string             `json:"zero_failure_upper_95,omitempty"`
}

func alignProductionFailureForms(result alignProductionResult) []string {
	forms := alignLiveFailureForms(result.alignLiveResult)
	if !result.ProductionPass {
		forms = append(forms, "production_align_analyze")
	}
	if result.CoercedCall && result.Candidate != "C" {
		forms = append(forms, "unexpected_coercion")
	}
	return forms
}

func summarizeAlignProduction(model, baseURL string, maxTokens int, candidate string, results []alignProductionResult) alignProductionSummary {
	summary := alignProductionSummary{
		Model: model, BaseURL: baseURL, MaxTokens: maxTokens, ToolChoice: llm.ToolChoiceNamed, ToolName: llm.AlignAnalyzeToolName,
		Candidate: candidate, N: len(results), TargetGoalCount: len(alignCandidateGoals), GoalCounts: make(map[string]int),
		FailureForms: make(map[string]int), CoercedPathCounts: make(map[string]int),
	}
	for _, result := range results {
		summary.GoalCounts[fmt.Sprintf("G%d", result.GoalIndex)]++
		summary.Attempts += result.Attempts
		if result.ProductionPass {
			summary.ProductionPasses++
		}
		if result.RawSchemaError == "" && result.ProtocolError == "" {
			summary.RawSchemaPasses++
		}
		if result.SchemaError == "" && result.ProtocolError == "" {
			summary.IndependentSchemaPasses++
		}
		if result.CoercedCall {
			summary.CoercedCalls++
		}
		for _, path := range result.CoercedPaths {
			summary.CoercedPathCounts[path]++
		}
		if result.Success {
			summary.Successes++
		} else {
			summary.Failures++
		}
		for _, form := range result.FailureForms {
			summary.FailureForms[form]++
		}
	}
	summary.SuccessRate = float64(summary.Successes) / float64(summary.N)
	summary.CoercedCallRate = float64(summary.CoercedCalls) / float64(summary.N)
	low, high := wilson95(summary.Successes, summary.N)
	summary.AcceptanceWilson95Low = fmt.Sprintf("%.6f", low)
	summary.AcceptanceWilson95High = fmt.Sprintf("%.6f", high)
	if summary.Failures == 0 {
		upper := 1 - math.Pow(0.05, 1/float64(summary.N))
		summary.ZeroFailureUpper95 = fmt.Sprintf("%.6f（精确二项单侧 95%% 上界；不是稳定性证明）", upper)
	}
	return summary
}
