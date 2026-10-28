package missionengine_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/llm/faux"
	"github.com/goalos/goalos/internal/missionengine"
)

const validSingleNodePlan = `{"nodes":[{"id":"1","type":"action","description":"写文件","action_type":"shell.execute","target":"printf Hello"}],"edges":[]}`

// completerLLM 只在测试中把新 Completer 接到旧 LLMClient；生产构造路径不引用 faux。
type completerLLM struct{ completer llm.Completer }

func (c completerLLM) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	return c.completer.Complete(ctx, req)
}

func (c completerLLM) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	return nil, errors.New("faux ChatStream 不在本批非流式范围")
}

func requirePlanToolCallError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("违反结构化 tool calling 契约时必须失败")
	}
	var contractErr *missionengine.PlanToolCallError
	if !errors.As(err, &contractErr) {
		t.Fatalf("错误必须可用 errors.As 判别为 *PlanToolCallError，实得 %T: %v", err, err)
	}
}

func TestGoalAgent_FauxStructuredSingleNodePlan(t *testing.T) {
	provider := faux.New(faux.ToolCall(llm.ToolCall{
		ID: "call-faux-plan", Name: llm.PlanGoalToolName, Arguments: validSingleNodePlan,
	}))
	agent := missionengine.NewGoalAgent(completerLLM{completer: provider})

	graph, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_faux", GoalText: "写文件"})
	if err != nil {
		t.Fatalf("固定结构化计划应成功: %v", err)
	}
	if len(graph.Nodes) != 1 || graph.Nodes[0].ID != "1" || graph.Nodes[0].Target != "printf Hello" {
		t.Errorf("faux 单节点计划未被原样采用: %+v", graph.Nodes)
	}
	requests := provider.Requests()
	if len(requests) != 1 || len(requests[0].Tools) != 1 || requests[0].Tools[0].Name != llm.PlanGoalToolName {
		t.Fatalf("生产 GoalAgent 未向 faux 发送 plan_goal schema: %+v", requests)
	}
	if requests[0].ToolChoice.Mode != llm.ToolChoiceRequired {
		t.Errorf("生产 GoalAgent 的 ToolChoice=%q，期望 required", requests[0].ToolChoice.Mode)
	}
}

func TestGoalAgent_RejectsBrokenStructuredToolCalls(t *testing.T) {
	validCall := llm.ToolCall{ID: "call-valid", Name: llm.PlanGoalToolName, Arguments: validSingleNodePlan}
	secondCall := llm.ToolCall{ID: "call-second", Name: llm.PlanGoalToolName, Arguments: validSingleNodePlan}
	tests := []struct {
		name     string
		response llm.ChatResponse
	}{
		{
			name: "两个调用",
			response: llm.ChatResponse{
				ToolCalls: []llm.ToolCall{validCall, secondCall}, StopReason: llm.StopReasonToolUse,
			},
		},
		{
			name: "空 arguments",
			response: llm.ChatResponse{
				ToolCalls: []llm.ToolCall{{ID: "call-empty", Name: llm.PlanGoalToolName, Arguments: " \n"}},
			},
		},
		{
			name: "JSON 字符串双编码",
			response: llm.ChatResponse{
				ToolCalls: []llm.ToolCall{{
					ID: "call-double", Name: llm.PlanGoalToolName, Arguments: strconv.Quote(validSingleNodePlan),
				}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := faux.New(faux.Static(tt.response))
			agent := missionengine.NewGoalAgent(completerLLM{completer: provider})
			_, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_faux_reject", GoalText: "test"})
			requirePlanToolCallError(t, err)
		})
	}
}
