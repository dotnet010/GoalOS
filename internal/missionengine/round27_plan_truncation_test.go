package missionengine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/llm/faux"
)

const round27ValidPlanArguments = `{"nodes":[{"id":"1","type":"mission","description":"offline synthetic node","action_type":"shell.execute","target":"printf offline"}],"edges":[]}`

func round27PlanWithFaux(t *testing.T, response llm.ChatResponse) (*MissionGraph, *faux.Provider, error) {
	t.Helper()
	provider := faux.New(faux.Static(response))
	agent := NewGoalAgent(&round27CompleterClient{completer: provider})
	graph, err := agent.Plan(nil, nil, "", Context{
		GoalID:   "round27-offline-truncation",
		GoalText: "offline truncation classification",
	})
	return graph, provider, err
}

type round27CompleterClient struct {
	completer llm.Completer
}

func (c *round27CompleterClient) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	return c.completer.Complete(ctx, req)
}

func (c *round27CompleterClient) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	events := make(chan llm.ChatStreamEvent)
	close(events)
	return events, nil
}

func round27AssertPlanOutcome(t *testing.T, graph *MissionGraph, err error, provider *faux.Provider, wantGraph, wantTruncated bool) {
	t.Helper()
	if (graph != nil) != wantGraph || (err == nil) != wantGraph {
		t.Fatalf("unexpected Plan outcome: graph_nil=%t error_present=%t", graph == nil, err != nil)
	}
	var truncated *PlanResponseTruncated
	if got := errors.As(err, &truncated); got != wantTruncated {
		t.Fatalf("PlanResponseTruncated errors.As=%t, want %t", got, wantTruncated)
	}
	var toolCallErr *PlanToolCallError
	if got := errors.As(err, &toolCallErr); got == wantGraph {
		t.Fatalf("PlanToolCallError errors.As=%t, want %t", got, !wantGraph)
	}
	requests := provider.Requests()
	if len(requests) != 1 || provider.Pending() != 0 {
		t.Fatalf("unexpected faux consumption: requests=%d pending=%d", len(requests), provider.Pending())
	}
	if len(requests[0].Tools) != 1 || requests[0].Tools[0].Name != llm.PlanGoalToolName ||
		requests[0].ToolChoice.Mode != llm.ToolChoiceRequired {
		t.Fatal("production plan tool contract changed")
	}
}

func TestRound27PlanResponseTruncatedFaux(t *testing.T) {
	tests := []struct {
		name          string
		response      llm.ChatResponse
		wantGraph     bool
		wantTruncated bool
	}{
		{
			name:          "length_without_tool_call",
			response:      llm.ChatResponse{StopReason: llm.StopReasonLength},
			wantTruncated: true,
		},
		{
			name: "length_content_json_cannot_bypass",
			response: llm.ChatResponse{
				Content: round27ValidPlanArguments, StopReason: llm.StopReasonLength,
			},
			wantTruncated: true,
		},
		{
			name: "length_incomplete_tool_arguments",
			response: llm.ChatResponse{
				StopReason: llm.StopReasonLength,
				ToolCalls:  []llm.ToolCall{{ID: "call-length", Name: llm.PlanGoalToolName, Arguments: `{"nodes":[`}},
			},
			wantTruncated: true,
		},
		{
			name: "stop_content_json_remains_protocol_error_not_truncation",
			response: llm.ChatResponse{
				Content: round27ValidPlanArguments, StopReason: llm.StopReasonStop,
			},
		},
		{
			name: "length_complete_tool_call_preserves_existing_success",
			response: llm.ChatResponse{
				StopReason: llm.StopReasonLength,
				ToolCalls:  []llm.ToolCall{{ID: "call-complete", Name: llm.PlanGoalToolName, Arguments: round27ValidPlanArguments}},
			},
			wantGraph: true,
		},
		{
			name: "stop_complete_tool_call_preserves_existing_success",
			response: llm.ChatResponse{
				StopReason: llm.StopReasonToolUse,
				ToolCalls:  []llm.ToolCall{{ID: "call-stop", Name: llm.PlanGoalToolName, Arguments: round27ValidPlanArguments}},
			},
			wantGraph: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			graph, provider, err := round27PlanWithFaux(t, test.response)
			round27AssertPlanOutcome(t, graph, err, provider, test.wantGraph, test.wantTruncated)
		})
	}
}

type round27SealedLengthResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content   *string           `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

// TestRound27PlanResponseTruncatedSealedReplay 重放两个 round23 与一个 round25
// 已封存真实 length 响应。文件只读，正文和 reasoning 不写日志，不产生网络请求。
func TestRound27PlanResponseTruncatedSealedReplay(t *testing.T) {
	if os.Getenv("GOALOS_ROUND27_TRUNCATION_REPLAY") != "1" {
		t.Skip("round27 封存响应重放默认跳过；仅零请求离线启动器显式启用")
	}
	tests := []struct {
		name       string
		env        string
		wantSHA256 string
	}{
		{name: "round23_first_length", env: "GOALOS_ROUND27_LENGTH_RESPONSE_1", wantSHA256: "7fe02d9fc82ba0cd0e1a8aedf15111fcdb704a1e129850282a1b2c00b15f5ff4"},
		{name: "round23_second_length", env: "GOALOS_ROUND27_LENGTH_RESPONSE_2", wantSHA256: "58cbe95dbcfd6704a655832f511697e29b44c2f47cafc0cf909d61658d838b11"},
		{name: "round25_length", env: "GOALOS_ROUND27_LENGTH_RESPONSE_3", wantSHA256: "9606f52fff98c7a40bac15406a29683e04d2ea18d9c00f10da23a447417bad3d"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := os.Getenv(test.env)
			if path == "" {
				t.Fatal("missing sealed response path")
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprintf("%x", sha256.Sum256(body)); got != test.wantSHA256 {
				t.Fatalf("sealed response digest mismatch: got=%s want=%s", got, test.wantSHA256)
			}
			var sealed round27SealedLengthResponse
			if err := json.Unmarshal(body, &sealed); err != nil {
				t.Fatal(err)
			}
			if len(sealed.Choices) != 1 || sealed.Choices[0].FinishReason != "length" ||
				len(sealed.Choices[0].Message.ToolCalls) != 0 || sealed.Usage.CompletionTokens <= 0 {
				t.Fatal("sealed response is not the preregistered length/no-tool-call shape")
			}
			content := ""
			if sealed.Choices[0].Message.Content != nil {
				content = *sealed.Choices[0].Message.Content
			}
			response := llm.ChatResponse{
				Content: content, StopReason: llm.StopReasonLength,
				Usage: llm.TokenUsage{
					PromptTokens: sealed.Usage.PromptTokens, CompletionTokens: sealed.Usage.CompletionTokens,
					TotalTokens: sealed.Usage.TotalTokens,
				},
			}
			graph, provider, planErr := round27PlanWithFaux(t, response)
			round27AssertPlanOutcome(t, graph, planErr, provider, false, true)
		})
	}
}
