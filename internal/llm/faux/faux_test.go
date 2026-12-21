package faux

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/goalos/goalos/internal/llm"
)

func TestProvider_ToolCallAndMultiTurn(t *testing.T) {
	call := llm.ToolCall{ID: "call-42", Name: "record_result", Arguments: `{"ok":true}`}
	provider := New(
		ToolCall(call),
		func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
			if len(req.Messages) != 3 {
				t.Fatalf("第二轮应收到完整工具历史，实得 %d 条消息", len(req.Messages))
			}
			assistant := req.Messages[1]
			if len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != call.ID {
				t.Errorf("assistant 调用 ID 未保留: %+v", assistant.ToolCalls)
			}
			result := req.Messages[2]
			if result.Role != llm.RoleTool || result.ToolCallID != call.ID || result.Content != "ok" {
				t.Errorf("tool 结果未关联原调用: %+v", result)
			}
			return &llm.ChatResponse{Content: "done", StopReason: llm.StopReasonStop}, nil
		},
	)
	tool := llm.Tool{Name: "record_result", Parameters: json.RawMessage(`{"type":"object"}`)}
	firstRequest := &llm.ChatRequest{
		Messages:   []llm.Message{{Role: llm.RoleUser, Content: "记录"}},
		Tools:      []llm.Tool{tool},
		ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	}

	first, err := provider.Complete(context.Background(), firstRequest)
	if err != nil {
		t.Fatal(err)
	}
	if first.Content != "" || len(first.ToolCalls) != 1 || first.ToolCalls[0] != call {
		t.Errorf("结构化调用未按脚本返回: %+v", first)
	}
	if first.StopReason != llm.StopReasonToolUse {
		t.Errorf("StopReason=%q，期望 toolUse", first.StopReason)
	}

	secondRequest := &llm.ChatRequest{Messages: []llm.Message{
		{Role: llm.RoleUser, Content: "记录"},
		{Role: llm.RoleAssistant, ToolCalls: first.ToolCalls},
		{Role: llm.RoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: "ok"},
	}}
	second, err := provider.Complete(context.Background(), secondRequest)
	if err != nil {
		t.Fatal(err)
	}
	if second.Content != "done" || len(second.ToolCalls) != 0 {
		t.Errorf("第二轮文本响应错误: %+v", second)
	}
	if provider.Pending() != 0 {
		t.Errorf("脚本应已消费完，剩余 %d", provider.Pending())
	}

	requests := provider.Requests()
	if len(requests) != 2 || len(requests[0].Tools) != 1 || requests[0].Tools[0].Name != tool.Name {
		t.Fatalf("请求快照未保留工具定义: %+v", requests)
	}
	if requests[0].ToolChoice.Mode != llm.ToolChoiceRequired {
		t.Errorf("请求快照丢失 ToolChoice: %+v", requests[0].ToolChoice)
	}
}

func TestProvider_ExhaustionAndCancellationAreErrors(t *testing.T) {
	provider := New(Text("only"))
	if _, err := provider.Complete(context.Background(), &llm.ChatRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Complete(context.Background(), &llm.ChatRequest{}); err == nil {
		t.Fatal("脚本耗尽必须显式报错，不得伪造成功响应")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	provider = New(Text("must not run"))
	if _, err := provider.Complete(cancelled, &llm.ChatRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消必须可由 errors.Is 判别，err=%v", err)
	}
	if provider.Pending() != 1 || len(provider.Requests()) != 0 {
		t.Errorf("已取消请求不得消费脚本: pending=%d requests=%d", provider.Pending(), len(provider.Requests()))
	}
}

func TestProvider_ClonesRequestsAndResponses(t *testing.T) {
	step := ToolCall(llm.ToolCall{ID: "call-copy", Name: "plan_goal", Arguments: `{"nodes":[]}`})
	provider := New(step, step)
	req := &llm.ChatRequest{Tools: []llm.Tool{{Name: "plan_goal", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	response, err := provider.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	response.ToolCalls[0].ID = "mutated-response"
	req.Tools[0].Name = "mutated-request"

	requests := provider.Requests()
	if requests[0].Tools[0].Name != "plan_goal" {
		t.Errorf("调用方后续修改污染了请求快照: %+v", requests[0].Tools)
	}
	second, err := provider.Complete(context.Background(), &llm.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if second.ToolCalls[0].ID != "call-copy" {
		t.Errorf("固定响应被外部修改: %+v", second.ToolCalls)
	}

	emptyTools := &llm.ChatRequest{Tools: []llm.Tool{}}
	provider = New(Text("ok"))
	if _, err := provider.Complete(context.Background(), emptyTools); err != nil {
		t.Fatal(err)
	}
	if provider.Requests()[0].Tools == nil {
		t.Error("显式空工具列表在快照中不得退化为 nil")
	}
}
