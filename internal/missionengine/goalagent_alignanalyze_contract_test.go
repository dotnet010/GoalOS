package missionengine_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/llm/faux"
	"github.com/goalos/goalos/internal/llm/openai"
	"github.com/goalos/goalos/internal/missionengine"
)

const validAlignAnalyzeArguments = `{"criteria":{"goal_type":"automation","success_definition":"完成固定目标","acceptance_criteria":["结果可验证"],"constraints":[],"must_have":["结果"],"complexity":"low"},"analysis":{"complexity":"low","required_capabilities":["shell.execute"],"suggested_flow":"generic-v1","risk_assessment":"L1","estimated_steps":1,"reasoning":"确定性测试"}}`

func alignAnalyzeCall(arguments string) llm.ToolCall {
	return llm.ToolCall{ID: "call-align-1", Name: llm.AlignAnalyzeToolName, Arguments: arguments}
}

func requireAlignAnalyzeToolCallError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("违反 Align+Analyze 结构化协议时必须失败")
	}
	var contractErr *missionengine.AlignAnalyzeToolCallError
	if !errors.As(err, &contractErr) {
		t.Fatalf("错误必须可用 errors.As 判别为 *AlignAnalyzeToolCallError，实得 %T: %v", err, err)
	}
}

func TestGoalAgent_AlignAnalyzeStructuredToolRoundTrip(t *testing.T) {
	provider := faux.New(faux.ToolCall(alignAnalyzeCall(validAlignAnalyzeArguments)))
	agent := missionengine.NewGoalAgent(completerLLM{completer: provider})
	ctx := missionengine.Context{GoalID: "goal-align-faux", GoalText: "完成固定目标"}

	criteria, err := agent.Align(ctx.GoalText, ctx)
	if err != nil {
		t.Fatalf("结构化 Align 应成功: %v", err)
	}
	analysis, err := agent.Analyze(criteria, ctx)
	if err != nil {
		t.Fatalf("Analyze 应复用同一次结构化调用: %v", err)
	}
	if criteria.GoalID != ctx.GoalID || criteria.GoalType != "automation" || criteria.SuccessDefinition != "完成固定目标" {
		t.Errorf("criteria 映射错误: %+v", criteria)
	}
	if analysis.GoalID != ctx.GoalID || analysis.SuggestedFlow != "generic-v1" || analysis.EstimatedSteps != 1 {
		t.Errorf("analysis 映射错误: %+v", analysis)
	}
	requests := provider.Requests()
	if len(requests) != 1 || provider.Pending() != 0 {
		t.Fatalf("Align+Analyze 必须只消费一次 faux 调用: requests=%d pending=%d", len(requests), provider.Pending())
	}
	req := requests[0]
	if len(req.Tools) != 1 || req.Tools[0].Name != llm.AlignAnalyzeToolName || !json.Valid(req.Tools[0].Parameters) {
		t.Fatalf("Align+Analyze 未发送有效 align_analyze schema: %+v", req.Tools)
	}
	if req.ToolChoice.Mode != llm.ToolChoiceNamed || req.ToolChoice.Name != llm.AlignAnalyzeToolName {
		t.Errorf("Align+Analyze 必须指定 align_analyze，ToolChoice=%+v", req.ToolChoice)
	}
}

func TestGoalAgent_AlignAnalyzeRejectsNonStructuredResponses(t *testing.T) {
	tests := []struct {
		name     string
		response llm.ChatResponse
	}{
		{name: "空 Content 且无工具", response: llm.ChatResponse{Content: "", StopReason: llm.StopReasonStop}},
		{name: "仅 reasoning 且无工具", response: llm.ChatResponse{Reasoning: "模型只返回推理", StopReason: llm.StopReasonStop}},
		{name: "Content JSON 不得降级", response: llm.ChatResponse{Content: validAlignAnalyzeArguments, StopReason: llm.StopReasonStop}},
		{name: "length 截断即使带工具也拒绝", response: llm.ChatResponse{ToolCalls: []llm.ToolCall{alignAnalyzeCall(validAlignAnalyzeArguments)}, StopReason: llm.StopReasonLength}},
		{name: "JSON 字符串双编码", response: llm.ChatResponse{ToolCalls: []llm.ToolCall{alignAnalyzeCall(strconv.Quote(validAlignAnalyzeArguments))}, StopReason: llm.StopReasonToolUse}},
		{name: "多个工具调用", response: llm.ChatResponse{ToolCalls: []llm.ToolCall{alignAnalyzeCall(validAlignAnalyzeArguments), alignAnalyzeCall(validAlignAnalyzeArguments)}, StopReason: llm.StopReasonToolUse}},
		{name: "工具调用缺 ID", response: llm.ChatResponse{ToolCalls: []llm.ToolCall{{Name: llm.AlignAnalyzeToolName, Arguments: validAlignAnalyzeArguments}}, StopReason: llm.StopReasonToolUse}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := faux.New(faux.Static(tt.response))
			agent := missionengine.NewGoalAgent(completerLLM{completer: provider})
			_, err := agent.Align("固定目标", missionengine.Context{GoalID: "goal-align-reject"})
			requireAlignAnalyzeToolCallError(t, err)
		})
	}
}

func TestGoalAgent_AlignAnalyzeTimeoutRemainsDiscoverable(t *testing.T) {
	for _, stage := range []string{"Align", "Analyze"} {
		t.Run(stage, func(t *testing.T) {
			provider := faux.New(func(ctx context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			agent := missionengine.NewGoalAgent(completerLLM{completer: provider})
			agent.SetPlanTimeout(20 * time.Millisecond)
			ctx := missionengine.Context{GoalID: "goal-align-timeout", GoalText: "固定目标"}
			var err error
			if stage == "Align" {
				_, err = agent.Align(ctx.GoalText, ctx)
			} else {
				_, err = agent.Analyze(&missionengine.CompletionCriteria{GoalID: ctx.GoalID}, ctx)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("A10 要求 errors.Is(err, context.DeadlineExceeded)，实得 %v", err)
			}
		})
	}
}

func TestGoalAgent_AlignAnalyzeWireContract(t *testing.T) {
	newServer := func(t *testing.T, finishReason string, includeTool bool, reasoning string) (*httptest.Server, <-chan []byte) {
		t.Helper()
		captured := make(chan []byte, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			captured <- body
			message := map[string]interface{}{"role": "assistant", "content": ""}
			if reasoning != "" {
				message["reasoning"] = reasoning
			}
			if includeTool {
				message["tool_calls"] = []interface{}{map[string]interface{}{
					"id": "call-align-wire", "type": "function",
					"function": map[string]interface{}{"name": llm.AlignAnalyzeToolName, "arguments": validAlignAnalyzeArguments},
				}}
			}
			response := map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": message, "finish_reason": finishReason,
			}}}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(response); err != nil {
				t.Errorf("写 faux wire 响应: %v", err)
			}
		}))
		t.Cleanup(server.Close)
		return server, captured
	}

	t.Run("tools 与 named tool_choice 同时保留", func(t *testing.T) {
		server, captured := newServer(t, "tool_calls", true, "")
		client := openai.NewClient(openai.Config{BaseURL: server.URL + "/v1", APIKey: "faux", Model: "align-model"})
		agent := missionengine.NewGoalAgent(completerLLM{completer: client})
		if _, err := agent.Align("固定目标", missionengine.Context{GoalID: "goal-align-wire"}); err != nil {
			t.Fatalf("真实 HTTP 边界的结构化 Align 应成功: %v", err)
		}
		var payload struct {
			Tools []struct {
				Function struct {
					Name       string          `json:"name"`
					Parameters json.RawMessage `json:"parameters"`
				} `json:"function"`
			} `json:"tools"`
			ToolChoice struct {
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_choice"`
		}
		if err := json.Unmarshal(<-captured, &payload); err != nil {
			t.Fatalf("解析拦截请求体: %v", err)
		}
		if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != llm.AlignAnalyzeToolName || !json.Valid(payload.Tools[0].Function.Parameters) {
			t.Errorf("wire tools 缺少 align_analyze schema: %+v", payload.Tools)
		}
		if payload.ToolChoice.Type != "function" || payload.ToolChoice.Function.Name != llm.AlignAnalyzeToolName {
			t.Errorf("wire tool_choice 未独立指定 align_analyze: %+v", payload.ToolChoice)
		}
	})

	for _, tt := range []struct {
		name         string
		finishReason string
		includeTool  bool
		reasoning    string
	}{
		{name: "wire 仅 reasoning", finishReason: "stop", reasoning: "只有推理，没有工具"},
		{name: "wire length 优先于 tool_calls", finishReason: "length", includeTool: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, _ := newServer(t, tt.finishReason, tt.includeTool, tt.reasoning)
			client := openai.NewClient(openai.Config{BaseURL: server.URL + "/v1", APIKey: "faux", Model: "align-model"})
			agent := missionengine.NewGoalAgent(completerLLM{completer: client})
			_, err := agent.Align("固定目标", missionengine.Context{GoalID: "goal-align-wire-reject"})
			requireAlignAnalyzeToolCallError(t, err)
		})
	}
}
