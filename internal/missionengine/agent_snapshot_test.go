package missionengine

import (
	"sync"
	"testing"

	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/pkg/events"
)

type trackingAgent struct {
	name    string
	stub    *StubAgent
	calls   *[]string
	mu      *sync.Mutex
	started chan struct{}
	release chan struct{}
}

func (a *trackingAgent) record() {
	a.mu.Lock()
	*a.calls = append(*a.calls, a.name)
	a.mu.Unlock()
}

func (a *trackingAgent) Align(goal string, ctx Context) (*CompletionCriteria, error) {
	if a.started != nil {
		close(a.started)
	}
	if a.release != nil {
		<-a.release
	}
	a.record()
	return a.stub.Align(goal, ctx)
}

func (a *trackingAgent) Analyze(criteria *CompletionCriteria, ctx Context) (*TaskAnalysis, error) {
	a.record()
	return a.stub.Analyze(criteria, ctx)
}

func (a *trackingAgent) Plan(criteria *CompletionCriteria, analysis *TaskAnalysis, flowName string, ctx Context) (*MissionGraph, error) {
	a.record()
	return a.stub.Plan(criteria, analysis, flowName, ctx)
}

func (a *trackingAgent) Verify(code string, actionID string, ctx Context) (*VerificationResult, error) {
	a.record()
	return a.stub.Verify(code, actionID, ctx)
}

func TestEnginePlanUsesOneAgentGeneration(t *testing.T) {
	bus := eventbus.New()
	defer bus.Shutdown()
	engine := New(bus, NewStubAgent())
	var aCalls, bCalls []string
	var mu sync.Mutex
	a := &trackingAgent{name: "A", stub: NewStubAgent(), calls: &aCalls, mu: &mu,
		started: make(chan struct{}), release: make(chan struct{})}
	b := &trackingAgent{name: "B", stub: NewStubAgent(), calls: &bCalls, mu: &mu}
	engine.SetAgents(a, nil)

	firstDone := make(chan struct{})
	go func() {
		engine.handlePlanRequested(events.Event{GoalID: "goal-a", Payload: map[string]interface{}{
			"goal_text": "test", "flow_name": "generic-v1",
		}})
		close(firstDone)
	}()
	<-a.started
	engine.SetAgents(b, nil)
	close(a.release)
	<-firstDone

	secondDone := make(chan struct{})
	go func() {
		engine.handlePlanRequested(events.Event{GoalID: "goal-b", Payload: map[string]interface{}{
			"goal_text": "test", "flow_name": "generic-v1",
		}})
		close(secondDone)
	}()
	<-secondDone

	if len(aCalls) != 3 {
		t.Fatalf("first planning run recorded %d agent calls, want Align/Analyze/Plan: %v", len(aCalls), aCalls)
	}
	for _, name := range aCalls {
		if name != "A" {
			t.Errorf("first planning run mixed agent generation: %v", aCalls)
		}
	}
	if len(bCalls) != 3 {
		t.Fatalf("second planning run recorded %d agent calls, want 3: %v", len(bCalls), bCalls)
	}
	for _, name := range bCalls {
		if name != "B" {
			t.Errorf("second planning run mixed agent generation: %v", bCalls)
		}
	}
}

func TestEngineSetAgentsProvidesConsistentPair(t *testing.T) {
	bus := eventbus.New()
	defer bus.Shutdown()
	engine := New(bus, NewStubAgent())
	primaryA, fallbackA := &StubAgent{}, &StubAgent{}
	primaryB, fallbackB := &StubAgent{}, &StubAgent{}
	engine.SetAgents(primaryA, fallbackA)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			engine.SetAgents(primaryA, fallbackA)
			engine.SetAgents(primaryB, fallbackB)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			primary, fallback := engine.agentSnapshot()
			if primary != primaryA && primary != primaryB {
				t.Errorf("unknown primary agent %p", primary)
				return
			}
			if primary == primaryA && fallback != fallbackA {
				t.Error("primary A was observed with a different fallback")
				return
			}
			if primary == primaryB && fallback != fallbackB {
				t.Error("primary B was observed with a different fallback")
				return
			}
		}
	}()
	wg.Wait()
}
