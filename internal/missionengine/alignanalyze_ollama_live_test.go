package missionengine

import (
	"context"
	"encoding/json"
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

// TestOllamaLive_AlignAnalyzeStructuredCalls 是真实模型单请求车道，不进入默认回归。
// 它只发独立 Align/Analyze 请求，不启动点火、执行链或任何 Goal。
func TestOllamaLive_AlignAnalyzeStructuredCalls(t *testing.T) {
	if os.Getenv("GOALOS_OLLAMA_LIVE") != "1" {
		t.Skip("真实 Ollama 请求默认跳过；显式设置 GOALOS_OLLAMA_LIVE=1 启用")
	}
	n := 20
	if raw := os.Getenv("GOALOS_OLLAMA_PROBE_N"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 10 {
			t.Fatalf("GOALOS_OLLAMA_PROBE_N 必须是 >=10 的整数: %q", raw)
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
		t.Fatalf("真实探针证据根目录: %v", err)
	}
	pack, err := ignitionkit.Create(root, "align-analyze-live-probe", "goal_ignition_001")
	if err != nil {
		t.Fatalf("创建真实探针证据包: %v", err)
	}
	t.Logf("真实 Align/Analyze 探针证据目录：%s", pack.RunDir)
	ignitionkit.RequireOllamaHealthy(t, pack, ignitionkit.LiveHealthConfig{BaseURL: baseURL, Model: model})
	wire := ignitionkit.NewWireRecorder(pack)
	client := llmopenai.NewClient(llmopenai.Config{
		BaseURL:    strings.TrimRight(baseURL, "/") + "/v1",
		APIKey:     "ollama",
		Model:      model,
		MaxTokens:  maxTokens,
		HTTPClient: &http.Client{},
	})
	client.SetExchangeObserver(wire.Record)
	tool, err := llm.AlignAnalyzeTool()
	if err != nil {
		t.Fatalf("AlignAnalyzeTool: %v", err)
	}
	var schema jsonschema.Definition
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		t.Fatalf("解析探针 schema: %v", err)
	}
	goal := "用 shell 在 /tmp 创建 hello.txt 内容 Hello World"
	ctx := Context{GoalID: pack.GoalID, GoalText: goal, AnchorCheck: true}
	agent := &GoalAgent{}
	request := &llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: agent.buildAlignAnalyzePrompt(goal, ctx)},
			{Role: llm.RoleUser, Content: fmt.Sprintf("目标：%s\n请分析此目标并调用 align_analyze 工具。", sanitizeGoal(goal))},
		},
		Tools:      []llm.Tool{tool},
		MaxTokens:  maxTokens,
		ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	}
	if err := pack.WriteSensitive("probe-request.json", mustMarshalProbeJSON(t, request)); err != nil {
		t.Fatalf("记录探针请求，证据无效: %v", err)
	}

	results := make([]alignLiveResult, 0, n)
	for i := 1; i <= n; i++ {
		result := alignLiveResult{Call: i, StartedAt: time.Now().UTC()}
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
		populateAlignLiveRawMetrics(&result, exchange.ResponseBody)
		if response != nil {
			result.ContentLen = len(response.Content)
			result.ReasoningLen = len(response.Reasoning)
			result.ToolCalls = len(response.ToolCalls)
			result.Usage = response.Usage
		}
		result.ContextUsage = pack.ContextUsage(livePromptEvalCount(response))
		validateAlignLiveResponse(agent, &schema, response, &result)
		result.Success = result.ContextUsage.PromptEvalCountAvailable && !result.ContextUsage.RedAbove90Percent && result.Error == "" && result.ProtocolError == "" && result.ParseError == "" && result.SchemaError == "" &&
			result.StatusCode >= 200 && result.StatusCode < 300 && result.FinishReason != "length" &&
			result.ToolCalls == 1 && result.ToolCallIDPresent && result.ToolName == llm.AlignAnalyzeToolName
		result.FailureForms = alignLiveFailureForms(result)
		results = append(results, result)
		// 每轮立即落盘；进程超时或外部终止时，已完成交换仍是可审计证据。
		if err := pack.WriteSensitive(fmt.Sprintf("probe-result-%03d.json", i), mustMarshalProbeJSON(t, result)); err != nil {
			t.Fatalf("记录逐次指标，证据无效: %v", err)
		}
		t.Logf("probe=%02d http=%d finish=%q content=%d reasoning=%d calls=%d id=%t parse=%q schema=%q elapsed=%dms usage=%+v success=%t",
			i, result.StatusCode, result.FinishReason, result.ContentLen, result.ReasoningLen,
			result.ToolCalls, result.ToolCallIDPresent, result.ParseError, result.SchemaError,
			result.ElapsedMS, result.Usage, result.Success)
	}

	summary := summarizeAlignLive(model, baseURL, maxTokens, request.ToolChoice.Mode, results)
	if err := pack.WriteSensitive("probe-results.json", mustMarshalProbeJSON(t, results)); err != nil {
		t.Fatalf("记录逐次指标，证据无效: %v", err)
	}
	if err := pack.WriteJSON("probe-summary.json", summary); err != nil {
		t.Fatalf("记录统计摘要，证据无效: %v", err)
	}
	if err := pack.Seal(); err != nil {
		t.Fatalf("封存真实探针证据，证据无效: %v", err)
	}
	t.Logf("真实探针汇总：N=%d success=%d failure=%d zero_failure_upper_95=%s",
		summary.N, summary.Successes, summary.Failures, summary.ZeroFailureUpper95)
	if summary.Failures != 0 {
		t.Errorf("真实 Align/Analyze 探针存在失败；不得恢复 Content 兜底：%+v", summary.FailureForms)
	}
}

type alignLiveResult struct {
	Call              int                            `json:"call"`
	StartedAt         time.Time                      `json:"started_at"`
	StatusCode        int                            `json:"status_code"`
	TransportError    string                         `json:"transport_error,omitempty"`
	FinishReason      string                         `json:"finish_reason"`
	ContentLen        int                            `json:"content_len"`
	ReasoningLen      int                            `json:"reasoning_len"`
	ToolCalls         int                            `json:"tool_calls"`
	ToolCallIDPresent bool                           `json:"tool_call_id_present"`
	ToolName          string                         `json:"tool_name"`
	ArgumentsLen      int                            `json:"arguments_len"`
	ElapsedMS         int64                          `json:"elapsed_ms"`
	Usage             llm.TokenUsage                 `json:"usage"`
	ContextUsage      ignitionkit.ContextUsageReport `json:"context_usage"`
	Error             string                         `json:"error,omitempty"`
	ProtocolError     string                         `json:"protocol_error,omitempty"`
	ParseError        string                         `json:"parse_error,omitempty"`
	SchemaError       string                         `json:"schema_error,omitempty"`
	Success           bool                           `json:"success"`
	FailureForms      []string                       `json:"failure_forms,omitempty"`
}

func livePromptEvalCount(response *llm.ChatResponse) *int64 {
	if response == nil {
		return nil
	}
	value := int64(response.Usage.PromptTokens)
	return &value
}

type alignLiveSummary struct {
	Model                string             `json:"model"`
	BaseURL              string             `json:"base_url"`
	MaxTokens            int                `json:"max_tokens"`
	ToolChoice           llm.ToolChoiceMode `json:"tool_choice"`
	N                    int                `json:"n"`
	Successes            int                `json:"successes"`
	Failures             int                `json:"failures"`
	SuccessRate          float64            `json:"success_rate"`
	FailureForms         map[string]int     `json:"failure_forms"`
	ZeroFailureUpper95   string             `json:"zero_failure_upper_95,omitempty"`
	SchemaValidationNote string             `json:"schema_validation_note"`
}

func populateAlignLiveRawMetrics(result *alignLiveResult, body []byte) {
	var raw struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if len(body) == 0 || json.Unmarshal(body, &raw) != nil || len(raw.Choices) == 0 {
		return
	}
	choice := raw.Choices[0]
	result.FinishReason = choice.FinishReason
	result.ContentLen = len(choice.Message.Content)
	result.ReasoningLen = len(choice.Message.Reasoning)
	if result.ReasoningLen == 0 {
		result.ReasoningLen = len(choice.Message.ReasoningContent)
	}
	result.ToolCalls = len(choice.Message.ToolCalls)
	result.Usage = llm.TokenUsage{
		PromptTokens: raw.Usage.PromptTokens, CompletionTokens: raw.Usage.CompletionTokens, TotalTokens: raw.Usage.TotalTokens,
	}
	if len(choice.Message.ToolCalls) == 1 {
		call := choice.Message.ToolCalls[0]
		result.ToolCallIDPresent = strings.TrimSpace(call.ID) != ""
		result.ToolName = call.Function.Name
		result.ArgumentsLen = len(call.Function.Arguments)
	}
}

func validateAlignLiveResponse(agent *GoalAgent, schema *jsonschema.Definition, response *llm.ChatResponse, result *alignLiveResult) {
	arguments, err := alignAnalyzeToolArguments(response)
	if err != nil {
		result.ProtocolError = err.Error()
		return
	}
	parsed, err := agent.parseAlignAnalyzeResponse(arguments)
	if err != nil {
		result.ParseError = err.Error()
	} else if parsed.Criteria == nil || parsed.Analysis == nil {
		result.ParseError = "生产解析结果缺少 criteria 或 analysis"
	}
	var params llm.AlignAnalyzeParams
	if err := schema.Unmarshal(arguments, &params); err != nil {
		result.SchemaError = err.Error()
	} else if params.Criteria == nil || params.Analysis == nil {
		result.SchemaError = "schema 解析结果缺少 criteria 或 analysis"
	}
}

func alignLiveFailureForms(result alignLiveResult) []string {
	var forms []string
	if result.StatusCode < 200 || result.StatusCode >= 300 {
		forms = append(forms, "http")
	}
	if result.TransportError != "" {
		forms = append(forms, "transport")
	}
	if result.FinishReason == "length" {
		forms = append(forms, "length")
	}
	if result.ToolCalls != 1 || !result.ToolCallIDPresent || result.ToolName != llm.AlignAnalyzeToolName {
		forms = append(forms, "tool_envelope")
	}
	if result.ProtocolError != "" {
		forms = append(forms, "protocol")
	}
	if result.ParseError != "" {
		forms = append(forms, "parse")
	}
	if result.SchemaError != "" {
		forms = append(forms, "schema")
	}
	if !result.ContextUsage.PromptEvalCountAvailable || result.ContextUsage.RedAbove90Percent {
		forms = append(forms, "context_budget")
	}
	if len(forms) == 0 && result.Error != "" {
		forms = append(forms, "client")
	}
	return forms
}

func summarizeAlignLive(model, baseURL string, maxTokens int, choice llm.ToolChoiceMode, results []alignLiveResult) alignLiveSummary {
	summary := alignLiveSummary{
		Model: model, BaseURL: baseURL, MaxTokens: maxTokens, ToolChoice: choice,
		N: len(results), FailureForms: make(map[string]int),
		SchemaValidationNote: "schema_error 来自探针对同一 align_analyze schema 的独立校验；生产 parse_error 仍是标准 json.Unmarshal 路径。",
	}
	for _, result := range results {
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
	if summary.Failures == 0 {
		upper := 1 - math.Pow(0.05, 1/float64(summary.N))
		summary.ZeroFailureUpper95 = fmt.Sprintf("%.6f（精确二项单侧 95%% 上界；不是稳定性证明）", upper)
	}
	return summary
}

func mustMarshalProbeJSON(t *testing.T, value interface{}) []byte {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatalf("编码探针证据: %v", err)
	}
	return data
}
