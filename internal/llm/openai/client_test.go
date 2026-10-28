package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/llm"
)

type capturedRequest struct {
	path          string
	authorization string
	body          []byte
}

func captureOneRequest(t *testing.T, response string) (*httptest.Server, <-chan capturedRequest) {
	t.Helper()
	captured := make(chan capturedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- capturedRequest{path: r.URL.Path, authorization: r.Header.Get("Authorization"), body: body}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func planRequest(t *testing.T) *llm.ChatRequest {
	t.Helper()
	tool, err := llm.PlanGoalTool()
	if err != nil {
		t.Fatalf("PlanGoalTool: %v", err)
	}
	return &llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "规划"},
			{Role: llm.RoleUser, Content: "创建 hello.txt"},
		},
		Tools:      []llm.Tool{tool},
		MaxTokens:  4096,
		ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	}
}

func TestComplete_SendsToolsAndParsesStructuredCall(t *testing.T) {
	const response = `{
		"id":"chatcmpl-plan-1",
		"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{
			"id":"call-plan-1","type":"function",
			"function":{"name":"plan_goal","arguments":"{\"nodes\":[{\"id\":\"1\",\"type\":\"action\",\"description\":\"写文件\",\"action_type\":\"shell.execute\",\"target\":\"printf Hello\"}],\"edges\":[]}"}
		}]},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":20,"completion_tokens":30,"total_tokens":50}
	}`
	server, captured := captureOneRequest(t, response)
	client := NewClient(Config{BaseURL: server.URL + "/v1", APIKey: "ollama", Model: "qwen3.8", MaxTokens: 8192})

	result, err := client.Complete(context.Background(), planRequest(t))
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	wire := <-captured
	if wire.path != "/v1/chat/completions" {
		t.Errorf("path = %q", wire.path)
	}
	if wire.authorization != "Bearer ollama" {
		t.Errorf("Authorization = %q", wire.authorization)
	}

	var payload struct {
		Model          string          `json:"model"`
		Messages       []chatMessage   `json:"messages"`
		MaxTokens      int             `json:"max_tokens"`
		Tools          []chatTool      `json:"tools"`
		ToolChoice     string          `json:"tool_choice"`
		ResponseFormat json.RawMessage `json:"response_format"`
	}
	if err := json.Unmarshal(wire.body, &payload); err != nil {
		t.Fatalf("decode captured request: %v", err)
	}
	if payload.Model != "qwen3.8" || payload.MaxTokens != 4096 {
		t.Errorf("model/max_tokens = %q/%d", payload.Model, payload.MaxTokens)
	}
	if len(payload.Messages) != 2 {
		t.Errorf("messages = %d，完整消息不得再被截成 msgs[0]/msgs[1]", len(payload.Messages))
	}
	if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != llm.PlanGoalToolName {
		t.Fatalf("tools 未携带 plan_goal: %s", wire.body)
	}
	if !json.Valid(payload.Tools[0].Function.Parameters) || len(payload.Tools[0].Function.Parameters) == 0 {
		t.Errorf("plan_goal parameters 不是有效 JSON Schema: %q", payload.Tools[0].Function.Parameters)
	}
	if payload.ToolChoice != "required" {
		t.Errorf("tool_choice = %q", payload.ToolChoice)
	}
	if payload.ResponseFormat != nil {
		t.Errorf("tool calling 请求不得再强制 response_format: %s", payload.ResponseFormat)
	}

	if result.Content != "" {
		t.Errorf("工具参数不得混入 Content: %q", result.Content)
	}
	if len(result.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %d", len(result.ToolCalls))
	}
	call := result.ToolCalls[0]
	if call.ID != "call-plan-1" || call.Name != llm.PlanGoalToolName {
		t.Errorf("结构化调用丢失 ID/name: %+v", call)
	}
	if !strings.Contains(call.Arguments, `"nodes"`) || strings.Contains(call.Arguments, `"name":"plan_goal"`) {
		t.Errorf("arguments 应是直接参数对象而非工具信封: %q", call.Arguments)
	}
	if result.StopReason != llm.StopReasonToolUse || result.Usage.TotalTokens != 50 {
		t.Errorf("stop/usage = %q/%d", result.StopReason, result.Usage.TotalTokens)
	}
}

func TestComplete_ToolChoiceNoneKeepsTools(t *testing.T) {
	server, captured := captureOneRequest(t, `{"choices":[{"message":{"role":"assistant","content":"VERDICT: PASS"},"finish_reason":"stop"}]}`)
	client := NewClient(Config{BaseURL: server.URL, Model: "review-model"})
	req := planRequest(t)
	req.ToolChoice = llm.ToolChoice{Mode: llm.ToolChoiceNone}

	result, err := client.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	wire := <-captured
	var payload struct {
		Tools      []chatTool `json:"tools"`
		ToolChoice string     `json:"tool_choice"`
	}
	if err := json.Unmarshal(wire.body, &payload); err != nil {
		t.Fatal(err)
	}
	// §5 首批契约：none 只控制选择，不得删除或替换调用方给的工具定义。
	if payload.ToolChoice != "none" {
		t.Errorf("tool_choice = %q", payload.ToolChoice)
	}
	if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != llm.PlanGoalToolName {
		t.Errorf("ToolChoice none 误删/误换工具: %s", wire.body)
	}
	if result.Content != "VERDICT: PASS" || len(result.ToolCalls) != 0 {
		t.Errorf("纯文本投票响应被误改: %+v", result)
	}
}

func TestComplete_ToolHistoryPreservesIDsAndSendsEmptyTools(t *testing.T) {
	server, captured := captureOneRequest(t, `{"choices":[{"message":{"role":"assistant","content":"完成"},"finish_reason":"stop"}]}`)
	client := NewClient(Config{BaseURL: server.URL, Model: "qwen3.8"})
	req := &llm.ChatRequest{Messages: []llm.Message{
		{Role: llm.RoleUser, Content: "调用工具"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "call-42", Name: "fs.write", Arguments: `{"path":"hello.txt"}`}}},
		{Role: llm.RoleTool, ToolCallID: "call-42", ToolName: "fs.write", Content: "ok"},
	}}

	if _, err := client.Complete(context.Background(), req); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	wire := <-captured
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(wire.body, &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["tools"]) != "[]" {
		t.Errorf("有 tool 历史时 tools 必须显式为 []，实得 %s（缺席则为空）", raw["tools"])
	}
	var payload struct {
		Messages []chatMessage `json:"messages"`
	}
	if err := json.Unmarshal(wire.body, &payload); err != nil {
		t.Fatal(err)
	}
	assistant := payload.Messages[1]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "call-42" {
		t.Errorf("assistant tool call 未原样回放: %+v", assistant)
	}
	toolResult := payload.Messages[2]
	if toolResult.Role != "tool" || toolResult.ToolCallID != "call-42" || toolResult.Content != "ok" {
		t.Errorf("tool 结果未通过 tool_call_id 关联: %+v", toolResult)
	}
}

func TestBuildRequest_NamedToolChoice(t *testing.T) {
	client := NewClient(Config{Model: "qwen3.8"})
	req := planRequest(t)
	req.ToolChoice = llm.NamedToolChoice(llm.PlanGoalToolName)
	payload, err := client.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	encoded, err := json.Marshal(payload.ToolChoice)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"function","function":{"name":"plan_goal"}}`
	if string(encoded) != want {
		t.Errorf("named tool choice = %s，期望 %s", encoded, want)
	}
}

func TestBuildRequest_RejectsBrokenToolContracts(t *testing.T) {
	client := NewClient(Config{Model: "qwen3.8"})
	tests := []struct {
		name   string
		mutate func(*llm.ChatRequest)
	}{
		{"required 无工具", func(r *llm.ChatRequest) { r.Tools = nil }},
		{"指定未提供工具", func(r *llm.ChatRequest) { r.ToolChoice = llm.NamedToolChoice("missing") }},
		{"tool 结果无 ID", func(r *llm.ChatRequest) {
			r.ToolChoice = llm.ToolChoice{}
			r.Messages = []llm.Message{{Role: llm.RoleTool, Content: "ok"}}
		}},
		{"schema 非 JSON", func(r *llm.ChatRequest) { r.Tools[0].Parameters = json.RawMessage(`{broken`) }},
		{"assistant 调用无 ID", func(r *llm.ChatRequest) {
			r.ToolChoice = llm.ToolChoice{}
			r.Messages = []llm.Message{{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Name: "plan_goal", Arguments: `{}`}}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := planRequest(t)
			tt.mutate(req)
			if _, err := client.buildRequest(req); err == nil {
				t.Fatal("破坏 tool calling 三元关联的请求必须报错")
			}
		})
	}
}

func TestComplete_EmptyChoicesIsError(t *testing.T) {
	server, _ := captureOneRequest(t, `{"choices":[]}`)
	client := NewClient(Config{BaseURL: server.URL, Model: "qwen3.8"})
	if _, err := client.Complete(context.Background(), planRequest(t)); err == nil || !strings.Contains(err.Error(), "empty choices") {
		t.Fatalf("空 Choices 应明确报错而非 panic/假成功，err=%v", err)
	}
}

func TestComplete_ContextDeadlineRemainsDiscoverable(t *testing.T) {
	releaseHandler := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-releaseHandler:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(releaseHandler) // 测试夹具必须可退出；不能把 Close 阻塞误当成被测超时
		server.Close()
	}()
	client := NewClient(Config{BaseURL: server.URL, Model: "qwen3.8"})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := client.Complete(ctx, planRequest(t))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("A10 要求 errors.Is(err, context.DeadlineExceeded)，err=%v", err)
	}
}
