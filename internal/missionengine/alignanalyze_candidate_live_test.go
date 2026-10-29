package missionengine

import (
	"context"
	"fmt"
	"math"
	"net/http"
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

var alignCandidateGoals = []string{
	"用 shell 在 /tmp 创建 hello.txt 内容 Hello World",
	"把一份中文项目周报整理成三条可验证的摘要，并明确完成标准",
	"规划如何统计一个 CSV 销售文件的行数与销售额汇总，只给出分析，不执行命令",
}

// TestOllamaLive_AlignAnalyzeCandidate 是 A/B/C 筛选和选中设计确认车道。
// 它只发独立 Align/Analyze 请求，不启动 Goal、点火或执行链。
func TestOllamaLive_AlignAnalyzeCandidate(t *testing.T) {
	if os.Getenv("GOALOS_OLLAMA_LIVE") != "1" {
		t.Skip("真实 Ollama 请求默认跳过；显式设置 GOALOS_OLLAMA_LIVE=1 启用")
	}
	candidate := os.Getenv("GOALOS_ALIGN_CANDIDATE")
	if candidate != "A" && candidate != "B" && candidate != "C" {
		t.Fatal("GOALOS_ALIGN_CANDIDATE 必须显式为 A、B 或 C")
	}
	n := 5
	if raw := os.Getenv("GOALOS_OLLAMA_PROBE_N"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 5 {
			t.Fatalf("GOALOS_OLLAMA_PROBE_N 必须是 >=5 的整数: %q", raw)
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
	pack, err := ignitionkit.Create(root, "align-analyze-candidate-"+strings.ToLower(candidate), "goal_ignition_001")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("候选 %s 真实探针证据目录：%s", candidate, pack.RunDir)
	ignitionkit.RequireOllamaHealthy(t, pack, ignitionkit.LiveHealthConfig{BaseURL: baseURL, Model: model})
	wire := ignitionkit.NewWireRecorder(pack)
	client := llmopenai.NewClient(llmopenai.Config{
		BaseURL: strings.TrimRight(baseURL, "/") + "/v1", APIKey: "ollama", Model: model,
		MaxTokens: maxTokens, HTTPClient: &http.Client{},
	})
	client.SetExchangeObserver(wire.Record)

	results := make([]alignCandidateResult, 0, n)
	for i := 1; i <= n; i++ {
		goalIndex := (i - 1) % len(alignCandidateGoals)
		goal := alignCandidateGoals[goalIndex]
		ctx := Context{GoalID: pack.GoalID, GoalText: goal, AnchorCheck: true}
		tool, schema, prompt, err := alignCandidateProtocol(candidate, goal, ctx)
		if err != nil {
			t.Fatalf("构造候选 %s: %v", candidate, err)
		}
		request := &llm.ChatRequest{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Content: prompt},
				{Role: llm.RoleUser, Content: fmt.Sprintf("目标：%s\n请分析此目标并调用 align_analyze 工具。", sanitizeGoal(goal))},
			},
			Tools: []llm.Tool{tool}, MaxTokens: maxTokens,
			ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceRequired},
		}
		if err := pack.WriteSensitive(fmt.Sprintf("probe-request-%03d.json", i), mustMarshalProbeJSON(t, request)); err != nil {
			t.Fatalf("记录候选请求，证据无效: %v", err)
		}

		result := alignCandidateResult{
			alignLiveResult: alignLiveResult{Call: i, StartedAt: time.Now().UTC()},
			Candidate:       candidate, GoalIndex: goalIndex + 1, GoalText: goal,
		}
		var exchange llmopenai.Exchange
		client.SetExchangeObserver(func(observed llmopenai.Exchange) error {
			exchange = observed
			return wire.Record(observed)
		})
		callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		started := time.Now()
		response, callErr := client.Complete(callCtx, request)
		result.ElapsedMS = time.Since(started).Milliseconds()
		cancel()
		result.StatusCode = exchange.StatusCode
		result.TransportError = exchange.TransportError
		if callErr != nil {
			result.Error = callErr.Error()
		}
		populateAlignLiveRawMetrics(&result.alignLiveResult, exchange.ResponseBody)
		if response != nil {
			result.ContentLen = len(response.Content)
			result.ReasoningLen = len(response.Reasoning)
			result.ToolCalls = len(response.ToolCalls)
			result.Usage = response.Usage
		}
		result.ContextUsage = pack.ContextUsage(livePromptEvalCount(response))
		validateAlignCandidateResponse(candidate, &schema, response, &result)
		result.Success = result.ContextUsage.PromptEvalCountAvailable && !result.ContextUsage.RedAbove90Percent && result.Error == "" && result.ProtocolError == "" && result.ParseError == "" && result.SchemaError == "" &&
			result.StatusCode >= 200 && result.StatusCode < 300 && result.FinishReason != "length" &&
			result.ToolCalls == 1 && result.ToolCallIDPresent && result.ToolName == llm.AlignAnalyzeToolName
		result.FailureForms = alignLiveFailureForms(result.alignLiveResult)
		results = append(results, result)
		if err := pack.WriteSensitive(fmt.Sprintf("probe-result-%03d.json", i), mustMarshalProbeJSON(t, result)); err != nil {
			t.Fatalf("记录候选逐次指标，证据无效: %v", err)
		}
		t.Logf("candidate=%s probe=%02d goal=%d http=%d finish=%q calls=%d parse=%q schema=%q coerced=%v success=%t",
			candidate, i, goalIndex+1, result.StatusCode, result.FinishReason, result.ToolCalls,
			result.ParseError, result.SchemaError, result.CoercedPaths, result.Success)
	}

	summary := summarizeAlignCandidate(model, baseURL, maxTokens, candidate, results)
	if err := pack.WriteSensitive("probe-results.json", mustMarshalProbeJSON(t, results)); err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteJSON("probe-summary.json", summary); err != nil {
		t.Fatal(err)
	}
	if err := pack.Seal(); err != nil {
		t.Fatal(err)
	}
	t.Logf("候选 %s 汇总：N=%d success=%d failure=%d coerced_calls=%d Wilson95=[%s,%s]",
		candidate, summary.N, summary.Successes, summary.Failures, summary.CoercedCalls,
		summary.AcceptanceWilson95Low, summary.AcceptanceWilson95High)
	if summary.Failures != 0 {
		t.Errorf("候选 %s 真实探针存在失败：%+v", candidate, summary.FailureForms)
	}
}

type alignCandidateResult struct {
	alignLiveResult
	Candidate    string   `json:"candidate"`
	GoalIndex    int      `json:"goal_index"`
	GoalText     string   `json:"goal_text"`
	CoercedPaths []string `json:"coerced_paths,omitempty"`
	CoercedCall  bool     `json:"coerced_call"`
}

type alignCandidateSummary struct {
	Model                   string             `json:"model"`
	BaseURL                 string             `json:"base_url"`
	MaxTokens               int                `json:"max_tokens"`
	ToolChoice              llm.ToolChoiceMode `json:"tool_choice"`
	Candidate               string             `json:"candidate"`
	N                       int                `json:"n"`
	TargetGoalCount         int                `json:"target_goal_count"`
	GoalCounts              map[string]int     `json:"goal_counts"`
	Successes               int                `json:"successes"`
	Failures                int                `json:"failures"`
	ProductionParsePasses   int                `json:"production_or_candidate_parse_passes"`
	IndependentSchemaPasses int                `json:"independent_schema_passes"`
	CoercedCalls            int                `json:"coerced_calls"`
	CoercedCallRate         float64            `json:"coerced_call_rate"`
	CoercedPathCounts       map[string]int     `json:"coerced_path_counts"`
	SuccessRate             float64            `json:"success_rate"`
	FailureForms            map[string]int     `json:"failure_forms"`
	AcceptanceWilson95Low   string             `json:"acceptance_wilson_95_low"`
	AcceptanceWilson95High  string             `json:"acceptance_wilson_95_high"`
	ZeroFailureUpper95      string             `json:"zero_failure_upper_95,omitempty"`
}

func validateAlignCandidateResponse(candidate string, schema *jsonschema.Definition, response *llm.ChatResponse, result *alignCandidateResult) {
	arguments, err := alignAnalyzeToolArguments(response)
	if err != nil {
		result.ProtocolError = err.Error()
		return
	}
	if candidate == "C" {
		coerced, paths, err := coerceAlignNestedJSON(arguments, *schema)
		result.CoercedPaths = paths
		result.CoercedCall = len(paths) > 0
		if err != nil {
			result.ParseError = err.Error()
			result.SchemaError = err.Error()
			return
		}
		arguments = coerced
	}

	if candidate == "B" {
		parsed, err := parseAlignFlatArguments(arguments)
		if err != nil {
			result.ParseError = err.Error()
		} else if parsed.Criteria == nil || parsed.Analysis == nil {
			result.ParseError = "压平候选解析结果缺少 criteria 或 analysis"
		}
	} else {
		parsed, err := (&GoalAgent{}).parseAlignAnalyzeResponse(arguments)
		if err != nil {
			result.ParseError = err.Error()
		} else if parsed.Criteria == nil || parsed.Analysis == nil {
			result.ParseError = "生产解析结果缺少 criteria 或 analysis"
		}
	}

	var decoded interface{}
	if err := schema.Unmarshal(arguments, &decoded); err != nil {
		result.SchemaError = err.Error()
	}
}

func summarizeAlignCandidate(model, baseURL string, maxTokens int, candidate string, results []alignCandidateResult) alignCandidateSummary {
	summary := alignCandidateSummary{
		Model: model, BaseURL: baseURL, MaxTokens: maxTokens, ToolChoice: llm.ToolChoiceRequired,
		Candidate: candidate, N: len(results), TargetGoalCount: len(alignCandidateGoals),
		GoalCounts: make(map[string]int), FailureForms: make(map[string]int), CoercedPathCounts: make(map[string]int),
	}
	for _, result := range results {
		summary.GoalCounts[fmt.Sprintf("G%d", result.GoalIndex)]++
		if result.Success {
			summary.Successes++
		} else {
			summary.Failures++
		}
		if result.ParseError == "" && result.ProtocolError == "" {
			summary.ProductionParsePasses++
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

func wilson95(successes, n int) (float64, float64) {
	if n == 0 {
		return 0, 0
	}
	const z = 1.959963984540054
	p := float64(successes) / float64(n)
	z2 := z * z
	denominator := 1 + z2/float64(n)
	center := (p + z2/(2*float64(n))) / denominator
	margin := z * math.Sqrt(p*(1-p)/float64(n)+z2/(4*float64(n*n))) / denominator
	return math.Max(0, center-margin), math.Min(1, center+margin)
}
