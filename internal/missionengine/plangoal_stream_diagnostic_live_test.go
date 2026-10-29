package missionengine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/test/ignitionkit"
)

const (
	planStreamTotalTimeout = 30 * time.Minute
	planStreamIdleTimeout  = 2 * time.Minute
	planStreamNumPredict   = 8192
)

type planStreamNativeRequest map[string]interface{}

type planStreamNativeChunk struct {
	Model   string `json:"model"`
	Message struct {
		Role      string `json:"role"`
		Content   string `json:"content"`
		Thinking  string `json:"thinking"`
		Reasoning string `json:"reasoning"`
		ToolCalls []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"message"`
	Done               bool   `json:"done"`
	DoneReason         string `json:"done_reason"`
	Error              string `json:"error"`
	TotalDuration      int64  `json:"total_duration"`
	LoadDuration       int64  `json:"load_duration"`
	PromptEvalCount    int64  `json:"prompt_eval_count"`
	PromptEvalDuration int64  `json:"prompt_eval_duration"`
	EvalCount          int64  `json:"eval_count"`
	EvalDuration       int64  `json:"eval_duration"`
}

type planStreamWindow struct {
	DurationMS         int64   `json:"duration_ms"`
	ReasoningDeltas    int     `json:"reasoning_deltas"`
	ContentDeltas      int     `json:"content_deltas"`
	ToolArgumentDeltas int     `json:"tool_argument_deltas"`
	TotalDeltas        int     `json:"total_deltas"`
	DeltasPerSecond    float64 `json:"deltas_per_second"`
	Partial            bool    `json:"partial"`
}

type planStreamToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type planStreamResult struct {
	Call                   int                            `json:"call"`
	GoalIndex              int                            `json:"goal_index"`
	GoalText               string                         `json:"goal_text"`
	StartedAt              time.Time                      `json:"started_at"`
	EndedAt                time.Time                      `json:"ended_at"`
	ElapsedMS              int64                          `json:"elapsed_ms"`
	FirstTokenMS           *int64                         `json:"first_token_ms"`
	Termination            string                         `json:"termination"`
	Error                  string                         `json:"error,omitempty"`
	ReasoningDeltaTokens   int                            `json:"reasoning_delta_tokens"`
	ContentDeltaTokens     int                            `json:"content_delta_tokens"`
	ToolArgumentDeltas     int                            `json:"tool_argument_deltas"`
	Windows                []planStreamWindow             `json:"windows"`
	ToolCalls              int                            `json:"tool_calls"`
	ToolCallIDPresent      bool                           `json:"tool_call_id_present"`
	ToolName               string                         `json:"tool_name"`
	ArgumentsLen           int                            `json:"arguments_len"`
	ValidToolCall          bool                           `json:"valid_tool_call"`
	SchemaError            string                         `json:"schema_error,omitempty"`
	LoopDetected           bool                           `json:"loop_detected"`
	LoopRepeatRatio        float64                        `json:"loop_repeat_ratio"`
	LoopMostCommon         int                            `json:"loop_most_common"`
	PromptEvalCount        int64                          `json:"prompt_eval_count"`
	EvalCount              int64                          `json:"eval_count"`
	PromptEvalDurationMS   int64                          `json:"prompt_eval_duration_ms"`
	EvalDurationMS         int64                          `json:"eval_duration_ms"`
	ProviderEvalTokensPerS float64                        `json:"provider_eval_tokens_per_second"`
	ContextUsage           ignitionkit.ContextUsageReport `json:"context_usage"`
	Categories             []string                       `json:"categories"`
	Classification         string                         `json:"classification"`
}

type planStreamOutput struct {
	Reasoning string               `json:"reasoning"`
	Content   string               `json:"content"`
	ToolCalls []planStreamToolCall `json:"tool_calls"`
}

type planStreamSummary struct {
	N                    int            `json:"n"`
	GoalCounts           map[string]int `json:"goal_counts"`
	ValidToolCalls       int            `json:"valid_tool_calls"`
	LoopCutoffs          int            `json:"loop_cutoffs"`
	Terminations         map[string]int `json:"terminations"`
	Classifications      map[string]int `json:"classifications"`
	EnvironmentProcessor string         `json:"environment_processor"`
	TotalTimeoutSeconds  int            `json:"total_timeout_seconds"`
	IdleTimeoutSeconds   int            `json:"idle_timeout_seconds"`
	NumPredict           int            `json:"num_predict"`
	LoopAlgorithm        string         `json:"loop_algorithm"`
}

// TestOllamaLive_PlanGoalStreamDiagnostic 只观察原生流式响应，不调用生产 Plan。
// 输入来自 r10 已封存请求；诊断输出不能冒充生产路径成功率。
func TestOllamaLive_PlanGoalStreamDiagnostic(t *testing.T) {
	if os.Getenv("GOALOS_OLLAMA_STREAM_DIAGNOSTIC") != "1" {
		t.Skip("Plan 原生流式诊断默认跳过；显式设置 GOALOS_OLLAMA_STREAM_DIAGNOSTIC=1 启用")
	}
	sourceDir := os.Getenv("GOALOS_PLAN_STREAM_SOURCE_DIR")
	if !filepath.IsAbs(sourceDir) {
		t.Fatalf("GOALOS_PLAN_STREAM_SOURCE_DIR 必须是显式绝对路径: %q", sourceDir)
	}
	root, err := ignitionkit.DefaultRoot()
	if err != nil {
		t.Fatal(err)
	}
	pack, err := ignitionkit.Create(root, "plan-goal-stream-diagnostic", "goal_ignition_001")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Plan 流式诊断证据目录：%s", pack.RunDir)
	baseURL := strings.TrimRight(os.Getenv("GOALOS_OLLAMA_URL"), "/")
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}

	model := os.Getenv("GOALOS_OLLAMA_MODEL")
	if model == "" {
		model = "qwen3.8"
	}
	health := ignitionkit.RequireOllamaHealthy(t, pack, ignitionkit.LiveHealthConfig{BaseURL: baseURL, Model: model})
	processor := ""
	if health.LoadedModel != nil {
		processor = health.LoadedModel.Processor
		if processor == "" {
			processor = fmt.Sprintf("api size_vram/size=%.6f", health.VRAMRatio)
		}
	}

	results := make([]planStreamResult, 0, 6)
	for call := 1; call <= 6; call++ {
		goalIndex := 2 + (call-1)%2
		source := filepath.Join(sourceDir, fmt.Sprintf("wire-%03d-request.json", goalIndex))
		request, goalText, err := planStreamLoadRequest(source)
		if err != nil {
			t.Fatalf("读取第 %d 次诊断输入: %v", call, err)
		}
		if err := pack.WriteSensitive(fmt.Sprintf("probe-request-%03d.json", call), mustMarshalProbeJSON(t, request)); err != nil {
			t.Fatalf("记录诊断请求，证据无效: %v", err)
		}
		result, raw, output := runPlanStreamRequest(baseURL, request, call, goalIndex, goalText)
		var promptEvalCount *int64
		if result.PromptEvalCount > 0 {
			value := result.PromptEvalCount
			promptEvalCount = &value
		}
		result.ContextUsage = pack.NativeContextUsage(promptEvalCount)
		if result.ContextUsage.RedAbove90Percent {
			t.Errorf("第 %d 次流式请求 prompt_eval_count 超过 num_ctx 90%%: %+v", call, result.ContextUsage)
		}
		if err := pack.WriteSensitive(fmt.Sprintf("stream-%03d.jsonl", call), raw); err != nil {
			t.Fatalf("记录原始流，证据无效: %v", err)
		}
		if err := pack.WriteSensitive(fmt.Sprintf("probe-output-%03d.json", call), mustMarshalProbeJSON(t, output)); err != nil {
			t.Fatalf("记录聚合输出，证据无效: %v", err)
		}
		result.Categories = classifyPlanStream(result, processor)
		result.Classification = strings.Join(result.Categories, "+")
		if len(result.Categories) > 1 {
			result.Classification = "M(" + result.Classification + ")"
		}
		results = append(results, result)
		if err := pack.WriteSensitive(fmt.Sprintf("probe-result-%03d.json", call), mustMarshalProbeJSON(t, result)); err != nil {
			t.Fatalf("记录诊断结果，证据无效: %v", err)
		}
		t.Logf("Plan stream probe=%02d goal=%d elapsed=%dms first=%v termination=%q reasoning=%d content=%d eval=%d valid=%t loop=%t class=%s",
			call, goalIndex, result.ElapsedMS, result.FirstTokenMS, result.Termination,
			result.ReasoningDeltaTokens, result.ContentDeltaTokens, result.EvalCount,
			result.ValidToolCall, result.LoopDetected, result.Classification)
	}

	summary := summarizePlanStream(results, processor)
	if err := pack.WriteJSON("probe-results.json", results); err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteJSON("probe-summary.json", summary); err != nil {
		t.Fatal(err)
	}
	if err := pack.Seal(); err != nil {
		t.Fatal(err)
	}
	t.Logf("Plan 流式诊断汇总：%+v", summary)
}

type planStreamPS struct {
	Models []struct {
		Name      string `json:"name"`
		Processor string `json:"processor"`
		SizeVRAM  int64  `json:"size_vram"`
	} `json:"models"`
}

func recordPlanStreamCommand(t *testing.T, pack *ignitionkit.Pack, name, command string, args ...string) {
	t.Helper()
	started := time.Now().UTC()
	cmd := exec.Command(command, args...)
	output, err := cmd.CombinedOutput()
	record := map[string]interface{}{
		"command": append([]string{command}, args...), "started_at": started,
		"elapsed_ms": time.Since(started).Milliseconds(), "output": string(output),
	}
	if err != nil {
		record["error"] = err.Error()
	}
	if err := pack.WriteSensitive(name, mustMarshalProbeJSON(t, record)); err != nil {
		t.Fatalf("记录环境命令 %s: %v", command, err)
	}
}

func planStreamReadPS(t *testing.T, pack *ignitionkit.Pack, baseURL, name string, decoded *planStreamPS) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/ps", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("读取 /api/ps: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteSensitive(name, body); err != nil {
		t.Fatalf("记录 /api/ps: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/ps HTTP %d: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, decoded); err != nil {
		t.Fatalf("解析 /api/ps: %v", err)
	}
}

func planStreamPrewarm(t *testing.T, pack *ignitionkit.Pack, baseURL string) {
	t.Helper()
	payload := []byte(`{"model":"qwen3.8","messages":[{"role":"user","content":"只回复 OK"}],"stream":false,"options":{"num_predict":4}}`)
	if err := pack.WriteSensitive("prewarm-request.json", payload); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/chat", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("预热请求: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteSensitive("prewarm-response.json", body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("预热 HTTP %d: %s", resp.StatusCode, body)
	}
}

func planStreamLoadRequest(source string) (planStreamNativeRequest, string, error) {
	body, err := os.ReadFile(source)
	if err != nil {
		return nil, "", err
	}
	var original map[string]interface{}
	if err := json.Unmarshal(body, &original); err != nil {
		return nil, "", fmt.Errorf("解析 %s: %w", source, err)
	}
	request := planStreamNativeRequest{}
	for _, key := range []string{"model", "messages", "tools", "tool_choice"} {
		value, ok := original[key]
		if !ok {
			return nil, "", fmt.Errorf("%s 缺少 %s", source, key)
		}
		request[key] = value
	}
	request["stream"] = true
	request["options"] = map[string]interface{}{"num_predict": planStreamNumPredict}
	messages, ok := original["messages"].([]interface{})
	if !ok || len(messages) == 0 {
		return nil, "", fmt.Errorf("%s messages 无效", source)
	}
	last, ok := messages[len(messages)-1].(map[string]interface{})
	if !ok {
		return nil, "", fmt.Errorf("%s 最后一条 message 无效", source)
	}
	goalText, _ := last["content"].(string)
	return request, goalText, nil
}

func runPlanStreamRequest(baseURL string, request planStreamNativeRequest, call, goalIndex int, goalText string) (planStreamResult, []byte, planStreamOutput) {
	result := planStreamResult{Call: call, GoalIndex: goalIndex, GoalText: goalText, StartedAt: time.Now().UTC()}
	started := time.Now()
	body, err := json.Marshal(request)
	if err != nil {
		result.Termination, result.Error = "request_encode", err.Error()
		return result, nil, planStreamOutput{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), planStreamTotalTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		result.Termination, result.Error = "request_build", err.Error()
		return result, nil, planStreamOutput{}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		result.Termination, result.Error, result.EndedAt, result.ElapsedMS = "transport", err.Error(), time.Now().UTC(), time.Since(started).Milliseconds()
		return result, nil, planStreamOutput{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		result.Termination, result.Error = "http", fmt.Sprintf("HTTP %d", resp.StatusCode)
		result.EndedAt, result.ElapsedMS = time.Now().UTC(), time.Since(started).Milliseconds()
		return result, raw, planStreamOutput{}
	}

	type readItem struct {
		chunk planStreamNativeChunk
		raw   json.RawMessage
		err   error
	}
	items := make(chan readItem, 1)
	go func() {
		decoder := json.NewDecoder(resp.Body)
		for {
			var raw json.RawMessage
			if err := decoder.Decode(&raw); err != nil {
				select {
				case items <- readItem{err: err}:
				case <-ctx.Done():
				}
				return
			}
			var chunk planStreamNativeChunk
			if err := json.Unmarshal(raw, &chunk); err != nil {
				select {
				case items <- readItem{err: err, raw: raw}:
				case <-ctx.Done():
				}
				return
			}
			select {
			case items <- readItem{chunk: chunk, raw: raw}:
			case <-ctx.Done():
				return
			}
			if chunk.Done || chunk.Error != "" {
				return
			}
		}
	}()

	var rawStream bytes.Buffer
	var output planStreamOutput
	idle := time.NewTimer(planStreamIdleTimeout)
	defer idle.Stop()
	loopTicker := time.NewTicker(10 * time.Second)
	defer loopTicker.Stop()
	var windowTicker *time.Ticker
	var windowC <-chan time.Time
	var windowStarted time.Time
	var window planStreamWindow
	loopHits := 0
	finish := func() {
		result.EndedAt = time.Now().UTC()
		result.ElapsedMS = time.Since(started).Milliseconds()
		if !windowStarted.IsZero() && (window.TotalDeltas > 0 || time.Since(windowStarted) > 0) {
			window.DurationMS = time.Since(windowStarted).Milliseconds()
			window.Partial = true
			window.DeltasPerSecond = float64(window.TotalDeltas) / (float64(window.DurationMS) / 1000)
			result.Windows = append(result.Windows, window)
		}
		result.ReasoningDeltaTokens = countPlanStreamWindows(result.Windows, "reasoning")
		result.ContentDeltaTokens = countPlanStreamWindows(result.Windows, "content")
		result.ToolArgumentDeltas = countPlanStreamWindows(result.Windows, "tool")
		result.ToolCalls = len(output.ToolCalls)
		if len(output.ToolCalls) == 1 {
			result.ToolCallIDPresent = output.ToolCalls[0].ID != ""
			result.ToolName = output.ToolCalls[0].Name
			result.ArgumentsLen = len(output.ToolCalls[0].Arguments)
			if output.ToolCalls[0].Name == llm.PlanGoalToolName {
				result.SchemaError = errorString(validatePlanIndependentSchema(output.ToolCalls[0].Arguments))
				result.ValidToolCall = result.SchemaError == ""
			}
		}
	}
	for {
		select {
		case item := <-items:
			if item.raw != nil {
				rawStream.Write(item.raw)
				rawStream.WriteByte('\n')
			}
			if item.err != nil && item.err != io.EOF {
				result.Termination, result.Error = "stream_decode", item.err.Error()
				finish()
				return result, rawStream.Bytes(), output
			}
			chunk := item.chunk
			if chunk.Error != "" {
				result.Termination, result.Error = "provider", chunk.Error
				finish()
				return result, rawStream.Bytes(), output
			}
			reasoning := chunk.Message.Thinking + chunk.Message.Reasoning
			newToken := reasoning != "" || chunk.Message.Content != "" || len(chunk.Message.ToolCalls) > 0
			if newToken {
				if result.FirstTokenMS == nil {
					first := time.Since(started).Milliseconds()
					result.FirstTokenMS = &first
					windowStarted = time.Now()
					windowTicker = time.NewTicker(30 * time.Second)
					windowC = windowTicker.C
					defer windowTicker.Stop()
				}
				if !idle.Stop() {
					select {
					case <-idle.C:
					default:
					}
				}
				idle.Reset(planStreamIdleTimeout)
			}
			if reasoning != "" {
				output.Reasoning += reasoning
				window.ReasoningDeltas++
				window.TotalDeltas++
			}
			if chunk.Message.Content != "" {
				output.Content += chunk.Message.Content
				window.ContentDeltas++
				window.TotalDeltas++
			}
			for _, call := range chunk.Message.ToolCalls {
				arguments := planStreamArguments(call.Function.Arguments)
				output.ToolCalls = append(output.ToolCalls, planStreamToolCall{ID: call.ID, Name: call.Function.Name, Arguments: arguments})
				if arguments != "" {
					window.ToolArgumentDeltas++
					window.TotalDeltas++
				}
			}
			if chunk.Done {
				result.Termination = "done_" + chunk.DoneReason
				result.PromptEvalCount = chunk.PromptEvalCount
				result.EvalCount = chunk.EvalCount
				result.PromptEvalDurationMS = chunk.PromptEvalDuration / int64(time.Millisecond)
				result.EvalDurationMS = chunk.EvalDuration / int64(time.Millisecond)
				if chunk.EvalDuration > 0 {
					result.ProviderEvalTokensPerS = float64(chunk.EvalCount) / (float64(chunk.EvalDuration) / float64(time.Second))
				}
				finish()
				return result, rawStream.Bytes(), output
			}
			if item.err == io.EOF {
				result.Termination = "unexpected_eof"
				finish()
				return result, rawStream.Bytes(), output
			}
		case <-idle.C:
			result.Termination = "idle_timeout"
			finish()
			return result, rawStream.Bytes(), output
		case <-loopTicker.C:
			hit, ratio, mostCommon := planStreamLoopHit(output.Reasoning + output.Content)
			if hit {
				loopHits++
				result.LoopRepeatRatio, result.LoopMostCommon = ratio, mostCommon
			} else {
				loopHits = 0
			}
			if loopHits >= 2 {
				result.LoopDetected = true
				result.Termination = "loop_cutoff"
				finish()
				return result, rawStream.Bytes(), output
			}
		case <-windowC:
			window.DurationMS = time.Since(windowStarted).Milliseconds()
			window.DeltasPerSecond = float64(window.TotalDeltas) / (float64(window.DurationMS) / 1000)
			result.Windows = append(result.Windows, window)
			window = planStreamWindow{}
			windowStarted = time.Now()
		case <-ctx.Done():
			result.Termination, result.Error = "total_timeout", ctx.Err().Error()
			finish()
			return result, rawStream.Bytes(), output
		}
	}
}

func planStreamArguments(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	return string(raw)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func countPlanStreamWindows(windows []planStreamWindow, kind string) int {
	total := 0
	for _, window := range windows {
		switch kind {
		case "reasoning":
			total += window.ReasoningDeltas
		case "content":
			total += window.ContentDeltas
		case "tool":
			total += window.ToolArgumentDeltas
		}
	}
	return total
}

func planStreamLoopHit(text string) (bool, float64, int) {
	normalized := make([]rune, 0, len(text))
	space := false
	for _, r := range text {
		if unicode.IsSpace(r) {
			if !space {
				normalized = append(normalized, ' ')
			}
			space = true
			continue
		}
		normalized = append(normalized, r)
		space = false
	}
	runes := normalized
	if len(runes) > 8192 {
		runes = runes[len(runes)-8192:]
	}
	const n, stride = 32, 8
	counts := make(map[string]int)
	total := 0
	for i := 0; i+n <= len(runes); i += stride {
		counts[string(runes[i:i+n])]++
		total++
	}
	if total < 64 {
		return false, 0, 0
	}
	mostCommon := 0
	for _, count := range counts {
		if count > mostCommon {
			mostCommon = count
		}
	}
	ratio := float64(total-len(counts)) / float64(total)
	return ratio >= 0.50 && mostCommon >= 4, ratio, mostCommon
}

func classifyPlanStream(result planStreamResult, processor string) []string {
	var categories []string
	if result.ValidToolCall && result.Termination != "loop_cutoff" {
		categories = append(categories, "S")
	}
	if result.LoopDetected || (!result.ValidToolCall && (result.Termination == "total_timeout" || result.Termination == "done_length")) {
		categories = append(categories, "L")
	}
	if strings.Contains(processor, "CPU") {
		categories = append(categories, "I")
	}
	if len(categories) == 0 {
		categories = append(categories, "无法判别")
	}
	return categories
}

func summarizePlanStream(results []planStreamResult, processor string) planStreamSummary {
	summary := planStreamSummary{
		N: len(results), GoalCounts: make(map[string]int), Terminations: make(map[string]int),
		Classifications: make(map[string]int), EnvironmentProcessor: processor,
		TotalTimeoutSeconds: int(planStreamTotalTimeout / time.Second), IdleTimeoutSeconds: int(planStreamIdleTimeout / time.Second),
		NumPredict:    planStreamNumPredict,
		LoopAlgorithm: "rune 32-gram stride=8 tail=8192 min_windows=64 repeated_ratio>=0.50 most_common>=4 two_consecutive_10s",
	}
	for _, result := range results {
		summary.GoalCounts[fmt.Sprintf("G%d", result.GoalIndex)]++
		summary.Terminations[result.Termination]++
		summary.Classifications[result.Classification]++
		if result.ValidToolCall {
			summary.ValidToolCalls++
		}
		if result.LoopDetected {
			summary.LoopCutoffs++
		}
	}
	return summary
}
