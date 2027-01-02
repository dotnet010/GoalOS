package missionengine_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/llm/faux"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/pkg/events"
)

const cyclicPlanArguments = `{"nodes":[{"id":"1","type":"mission","description":"write artifact","action_type":"fs.write","target":"output/result.html"},{"id":"2","type":"action","description":"open artifact","action_type":"browser.open","target":"output/result.html"},{"id":"3","type":"condition","description":"check artifact","action_type":"fs.read","target":"output/result.html"}],"edges":[{"from":"1","to":"2","type":"sequential"},{"from":"2","to":"3","type":"on_completion"},{"from":"3","to":"1","type":"on_failure"}]}`

const correctedPlanArguments = `{"nodes":[{"id":"1","type":"mission","description":"write artifact","action_type":"fs.write","target":"output/result.html"},{"id":"2","type":"action","description":"open artifact","action_type":"browser.open","target":"output/result.html"},{"id":"3","type":"condition","description":"check artifact","action_type":"fs.read","target":"output/result.html"}],"edges":[{"from":"1","to":"2","type":"sequential"},{"from":"2","to":"3","type":"on_completion"}]}`

func cyclePlanStep(id string, arguments string) faux.Step {
	return faux.ToolCall(llm.ToolCall{ID: id, Name: llm.PlanGoalToolName, Arguments: arguments})
}

func TestGoalAgent_CycleToolResultCorrection(t *testing.T) {
	provider := faux.New(
		cyclePlanStep("call-cycle", cyclicPlanArguments),
		cyclePlanStep("call-corrected", correctedPlanArguments),
	)
	agent := missionengine.NewGoalAgent(completerLLM{completer: provider})

	graph, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_cycle_correction", GoalText: "create an artifact"})
	if err != nil {
		t.Fatalf("valid DAG correction should succeed: %v", err)
	}
	requests := provider.Requests()
	if len(requests) != 2 || provider.Pending() != 0 {
		t.Fatalf("cycle correction must consume exactly two requests: requests=%d pending=%d", len(requests), provider.Pending())
	}
	if len(requests[0].Messages) != 2 {
		t.Fatalf("first request was mutated after capture: messages=%d", len(requests[0].Messages))
	}
	if len(requests[1].Messages) != 4 {
		t.Fatalf("correction must append assistant call and tool result, not raw-retry: messages=%d", len(requests[1].Messages))
	}
	if !reflect.DeepEqual(requests[0].Messages, requests[1].Messages[:2]) {
		t.Fatal("correction must preserve the original system and user messages")
	}
	if !reflect.DeepEqual(requests[0].Tools, requests[1].Tools) || requests[1].ToolChoice != requests[0].ToolChoice {
		t.Fatal("correction must preserve the plan tool schema and required tool choice")
	}
	assistant := requests[1].Messages[2]
	if assistant.Role != llm.RoleAssistant || len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "call-cycle" || assistant.ToolCalls[0].Arguments != cyclicPlanArguments {
		t.Fatalf("first plan_goal call was not replayed exactly: %+v", assistant)
	}
	toolMessage := requests[1].Messages[3]
	if toolMessage.Role != llm.RoleTool || toolMessage.ToolCallID != "call-cycle" || toolMessage.ToolName != llm.PlanGoalToolName {
		t.Fatalf("validation error must be a tool result linked to the first call: %+v", toolMessage)
	}
	var toolResult struct {
		Status      string `json:"status"`
		Error       string `json:"error"`
		Instruction string `json:"instruction"`
	}
	if err := json.Unmarshal([]byte(toolMessage.Content), &toolResult); err != nil {
		t.Fatalf("tool result must be structured JSON: %v", err)
	}
	if toolResult.Status != "rejected" || toolResult.Error != "validation: MissionGraph 包含循环依赖" {
		t.Fatalf("concrete cycle validation error missing from tool result: %+v", toolResult)
	}
	if !strings.Contains(toolResult.Instruction, "plan_goal") || !strings.Contains(toolResult.Instruction, "无环") {
		t.Fatalf("tool result must request a corrected acyclic plan_goal call: %+v", toolResult)
	}
	if graph == nil || len(graph.Nodes) != 3 || len(graph.Edges) != 2 {
		t.Fatalf("corrected DAG was not returned: %+v", graph)
	}
	for _, edge := range graph.Edges {
		if edge.From == "3" && edge.To == "1" {
			t.Fatal("cyclic back-edge survived correction")
		}
	}
}

func TestGoalAgent_SecondCycleFailsWithoutRetry(t *testing.T) {
	provider := faux.New(
		cyclePlanStep("call-cycle-first", cyclicPlanArguments),
		cyclePlanStep("call-cycle-second", cyclicPlanArguments),
	)
	agent := missionengine.NewGoalAgent(completerLLM{completer: provider})

	graph, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_cycle_twice", GoalText: "create an artifact"})
	if err == nil || graph != nil {
		t.Fatalf("second cyclic graph must return an explicit error and no graph: graph=%+v err=%v", graph, err)
	}
	if !strings.Contains(err.Error(), "一次修正后仍无效") || !strings.Contains(err.Error(), "MissionGraph 包含循环依赖") {
		t.Fatalf("terminal error must identify the exhausted correction and concrete cycle: %v", err)
	}
	requests := provider.Requests()
	if len(requests) != 2 || provider.Pending() != 0 {
		t.Fatalf("no third call or unconsumed response is allowed: requests=%d pending=%d", len(requests), provider.Pending())
	}
}

func TestGoalAgent_ValidFirstPlanKeepsSingleCall(t *testing.T) {
	provider := faux.New(cyclePlanStep("call-valid", correctedPlanArguments))
	agent := missionengine.NewGoalAgent(completerLLM{completer: provider})
	if _, err := agent.Plan(nil, nil, "", missionengine.Context{GoalID: "goal_valid_first", GoalText: "create an artifact"}); err != nil {
		t.Fatalf("valid first plan should succeed: %v", err)
	}
	if got := len(provider.Requests()); got != 1 {
		t.Fatalf("valid first plan must not be retried: requests=%d", got)
	}
}

type planFuncAgent struct {
	plan func(*missionengine.CompletionCriteria, *missionengine.TaskAnalysis, string, missionengine.Context) (*missionengine.MissionGraph, error)
}

func (a *planFuncAgent) Align(goal string, ctx missionengine.Context) (*missionengine.CompletionCriteria, error) {
	return &missionengine.CompletionCriteria{GoalID: ctx.GoalID, GoalType: "other", SuccessDefinition: goal, Complexity: "medium"}, nil
}

func (a *planFuncAgent) Analyze(criteria *missionengine.CompletionCriteria, _ missionengine.Context) (*missionengine.TaskAnalysis, error) {
	return &missionengine.TaskAnalysis{GoalID: criteria.GoalID, Complexity: "medium", SuggestedFlow: "generic-v1"}, nil
}

func (a *planFuncAgent) Plan(criteria *missionengine.CompletionCriteria, analysis *missionengine.TaskAnalysis, flowName string, ctx missionengine.Context) (*missionengine.MissionGraph, error) {
	return a.plan(criteria, analysis, flowName, ctx)
}

func (a *planFuncAgent) Verify(_ string, actionID string, _ missionengine.Context) (*missionengine.VerificationResult, error) {
	return &missionengine.VerificationResult{ActionID: actionID, Verdict: "WARN", Reason: "test stub"}, nil
}

func validFallbackGraph(ctx missionengine.Context) *missionengine.MissionGraph {
	return &missionengine.MissionGraph{
		GoalID: ctx.GoalID,
		Nodes: []missionengine.GraphNode{{
			ID: "1", Type: "action", Description: "write artifact", ActionType: "fs.write", Target: "output/result.html",
		}},
	}
}

func runEnginePlan(t *testing.T, primary, fallback missionengine.Agent) (generated, rejected []events.Event) {
	t.Helper()
	bus := eventbus.New()
	defer bus.Shutdown()
	bus.Subscribe(events.TypeMissionGenerated, func(evt events.Event) error {
		generated = append(generated, evt)
		return nil
	})
	bus.Subscribe(events.TypeMissionGraphRejected, func(evt events.Event) error {
		rejected = append(rejected, evt)
		return nil
	})
	engine := missionengine.New(bus, primary)
	engine.SetFallbackAgent(fallback)
	engine.Start()
	bus.Publish(events.Event{
		Type: events.TypePlanRequested, GoalID: "goal_engine_cycle", Source: "test",
		Payload: map[string]interface{}{"goal_text": "create an artifact", "goal_anchor_check": false},
	})
	return generated, rejected
}

func TestMissionEngine_SecondCycleIsTerminalWithoutFallback(t *testing.T) {
	provider := faux.New(
		cyclePlanStep("call-engine-cycle-first", cyclicPlanArguments),
		cyclePlanStep("call-engine-cycle-second", cyclicPlanArguments),
	)
	goalAgent := missionengine.NewGoalAgent(completerLLM{completer: provider})
	primary := &planFuncAgent{plan: goalAgent.Plan}
	fallbackCalls := 0
	fallback := &planFuncAgent{plan: func(_ *missionengine.CompletionCriteria, _ *missionengine.TaskAnalysis, _ string, ctx missionengine.Context) (*missionengine.MissionGraph, error) {
		fallbackCalls++
		return validFallbackGraph(ctx), nil
	}}

	generated, rejected := runEnginePlan(t, primary, fallback)
	if fallbackCalls != 0 {
		t.Errorf("an exhausted graph correction is terminal, not a provider failure: fallback calls=%d", fallbackCalls)
	}
	if got := len(provider.Requests()); got != 2 || provider.Pending() != 0 {
		t.Errorf("primary must stop after exactly two planning requests: requests=%d pending=%d", got, provider.Pending())
	}
	if len(generated) != 0 {
		t.Errorf("fallback must not turn a second cyclic plan into MissionGenerated: %+v", generated)
	}
	if len(rejected) != 1 {
		t.Fatalf("second cyclic plan must publish exactly one MissionGraphRejected: %+v", rejected)
	}
	reason, _ := rejected[0].Payload["error"].(string)
	if !strings.Contains(reason, "一次修正后仍无效") || !strings.Contains(reason, "MissionGraph 包含循环依赖") {
		t.Fatalf("rejection must retain the exhausted correction and concrete cycle: %q", reason)
	}
}

func TestMissionEngine_ProviderFailureStillUsesFallback(t *testing.T) {
	primary := &planFuncAgent{plan: func(_ *missionengine.CompletionCriteria, _ *missionengine.TaskAnalysis, _ string, _ missionengine.Context) (*missionengine.MissionGraph, error) {
		return nil, errors.New("provider unavailable")
	}}
	fallbackCalls := 0
	fallback := &planFuncAgent{plan: func(_ *missionengine.CompletionCriteria, _ *missionengine.TaskAnalysis, _ string, ctx missionengine.Context) (*missionengine.MissionGraph, error) {
		fallbackCalls++
		return validFallbackGraph(ctx), nil
	}}

	generated, rejected := runEnginePlan(t, primary, fallback)
	if fallbackCalls != 1 {
		t.Fatalf("ordinary provider failures must retain fallback behavior: calls=%d", fallbackCalls)
	}
	if len(generated) != 1 || len(rejected) != 0 {
		t.Fatalf("valid fallback graph should be published: generated=%d rejected=%d", len(generated), len(rejected))
	}
}
