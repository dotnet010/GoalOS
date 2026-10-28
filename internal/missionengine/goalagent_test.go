package missionengine_test

import (
	"context"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/missionengine"
)

// mockLLM 是 LLMClient 接口的 mock 实现。
type mockLLM struct {
	response    string
	err         error
	plainText   bool
	omitCallID  bool
	lastRequest *llm.ChatRequest
}

func (m *mockLLM) Chat(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	m.lastRequest = req
	if m.err != nil {
		return nil, m.err
	}
	if m.plainText || len(req.Tools) == 0 {
		return &llm.ChatResponse{Content: m.response}, nil
	}
	callID := "call-plan-test"
	if m.omitCallID {
		callID = ""
	}
	return &llm.ChatResponse{ToolCalls: []llm.ToolCall{{
		ID: callID, Name: req.Tools[0].Name, Arguments: m.response,
	}}, StopReason: llm.StopReasonToolUse}, nil
}

func (m *mockLLM) ChatStream(_ context.Context, _ *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	ch := make(chan llm.ChatStreamEvent, 1)
	ch <- llm.ChatStreamEvent{Content: m.response, Done: true}
	close(ch)
	return ch, nil
}

func TestGoalAgent_ParseValidJSON(t *testing.T) {
	mock := &mockLLM{
		response: `{"nodes":[{"id":"1","type":"mission","description":"分析需求","action_type":"web.search","target":"需求分析"},{"id":"2","type":"mission","description":"设计方案","action_type":"shell.execute","target":"echo design"}],"edges":[{"from":"1","to":"2","type":"sequential"}]}`,
	}
	agent := missionengine.NewGoalAgent(mock)

	graph, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_001", GoalText: "test"})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if len(graph.Nodes) != 2 {
		t.Errorf("expected 2 nodes, got %d", len(graph.Nodes))
	}
	if graph.Nodes[0].Description != "分析需求" {
		t.Errorf("expected 分析需求, got %s", graph.Nodes[0].Description)
	}
	if len(mock.lastRequest.Tools) != 1 || mock.lastRequest.Tools[0].Name != llm.PlanGoalToolName {
		t.Errorf("规划请求必须把 plan_goal schema 交给 Provider: %+v", mock.lastRequest.Tools)
	}
	if mock.lastRequest.ToolChoice.Mode != llm.ToolChoiceRequired {
		t.Errorf("规划必须要求结构化工具调用，ToolChoice=%+v", mock.lastRequest.ToolChoice)
	}
}

func TestGoalAgent_FallbackOnParseError(t *testing.T) {
	// R-724: fallbackPlan 已删除——LLM 返回非 JSON 时应诚实失败
	agent := missionengine.NewGoalAgent(&mockLLM{
		response: "这是一段文字，不是JSON",
	})

	_, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_001", GoalText: "test"})
	if err == nil {
		t.Fatal("R-724: expected error when LLM returns non-JSON, got nil")
	}
}

func TestGoalAgent_RejectsPlainTextInsteadOfToolCall(t *testing.T) {
	// 即使文本里偶然嵌入合法 MissionGraph，也不能冒充标准 tool calling 成功。
	agent := missionengine.NewGoalAgent(&mockLLM{
		response:  "好的，以下是任务拆解：\n```json\n{\"nodes\":[{\"id\":\"1\",\"type\":\"mission\",\"description\":\"分析需求\",\"action_type\":\"web.search\",\"target\":\"test\"}],\"edges\":[]}\n```",
		plainText: true,
	})

	_, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_001", GoalText: "test"})
	requirePlanToolCallError(t, err)
}

func TestGoalAgent_RejectsToolCallWithoutID(t *testing.T) {
	agent := missionengine.NewGoalAgent(&mockLLM{
		response:   `{"nodes":[{"id":"1","type":"action","description":"写文件","action_type":"shell.execute","target":"printf Hello"}],"edges":[]}`,
		omitCallID: true,
	})
	_, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_001", GoalText: "test"})
	requirePlanToolCallError(t, err)
}

func TestGoalAgent_LLMError(t *testing.T) {
	agent := missionengine.NewGoalAgent(&mockLLM{
		err: context.DeadlineExceeded,
	})

	_, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_001", GoalText: "test"})
	if err == nil {
		t.Fatal("expected error when LLM fails, got nil")
	}
}
