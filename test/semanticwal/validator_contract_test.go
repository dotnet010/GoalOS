package semanticwal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
)

const testGoalID = "goal_semantic_faux"

func testEvent(seq int, eventType, actionID string, payload map[string]interface{}) events.Event {
	if payload == nil {
		payload = map[string]interface{}{}
	}
	if actionID != "" {
		payload["action_id"] = actionID
	}
	return events.Event{
		Seq: seq, Type: eventType, Version: "1.0", GoalID: testGoalID,
		Source: "semanticwal-test", Payload: payload,
	}
}

// goodFauxEvents 是测试构造的良好基线，不声称来自一次完整生产运行。
func goodFauxEvents() []events.Event {
	act1 := testGoalID + "_act_01"
	act2 := testGoalID + "_act_02"
	return []events.Event{
		testEvent(1, events.TypeMissionGenerated, "", map[string]interface{}{
			"nodes": []interface{}{
				map[string]interface{}{"id": "1", "action_type": "shell.execute"},
				map[string]interface{}{"id": "2", "action_type": "shell.execute"},
			},
		}),
		testEvent(2, events.TypeCheckPerformed, act1, map[string]interface{}{"result": "PASS"}),
		testEvent(3, events.TypeActionApproved, act1, nil),
		testEvent(4, events.TypeActionExecutionRequested, act1, nil),
		testEvent(5, events.TypeActionStarted, act1, nil),
		testEvent(6, events.TypePluginProcessStarted, act1, nil),
		testEvent(7, events.TypeActionCompleted, act1, nil),
		testEvent(8, events.TypeCheckPerformed, act2, map[string]interface{}{"result": "PASS"}),
		testEvent(9, events.TypeActionApproved, act2, nil),
		testEvent(10, events.TypeActionExecutionRequested, act2, nil),
		testEvent(11, events.TypeActionStarted, act2, nil),
		testEvent(12, events.TypePluginProcessStarted, act2, nil),
		testEvent(13, events.TypeActionCompleted, act2, nil),
		testEvent(14, events.TypeGoalCompleted, "", nil),
	}
}

func goodEdges() []Edge {
	return []Edge{{From: "1", To: "2", Type: "on_completion"}}
}

func invariantByID(t *testing.T, report Report, id string) InvariantResult {
	t.Helper()
	for _, result := range report.Invariants {
		if result.ID == id {
			return result
		}
	}
	t.Fatalf("报告缺不变量 %s: %+v", id, report)
	return InvariantResult{}
}

func TestKnownGoodFauxWAL_AllInvariantsPass(t *testing.T) {
	root := t.TempDir()
	store := statestore.New(filepath.Join(root, "events"))
	for _, evt := range goodFauxEvents() {
		if err := store.Append(testGoalID, evt); err != nil {
			t.Fatalf("写良好 faux WAL: %v", err)
		}
	}
	walPath := filepath.Join(root, "events", testGoalID, "events.jsonl")
	evts, err := LoadWAL(walPath)
	if err != nil {
		t.Fatalf("读良好 faux WAL: %v", err)
	}
	report := Validate(evts, goodEdges())
	if !report.Passed() {
		encoded, _ := json.MarshalIndent(report, "", "  ")
		t.Fatalf("良好 faux WAL 必须 I1–I5 全绿:\n%s", encoded)
	}
	if got := len(report.Invariants); got != 5 {
		t.Fatalf("不变量数量=%d，期望 5", got)
	}
	i2 := invariantByID(t, report, "I2")
	if i2.Status != StatusPass || i2.Checked != 1 {
		t.Fatalf("良好 faux 必须提供非空 I2 绿：status=%s checked=%d", i2.Status, i2.Checked)
	}
	for _, eventType := range []string{
		events.TypeActionApproved, events.TypeActionExecutionRequested,
		events.TypeActionStarted, events.TypePluginProcessStarted,
	} {
		count := invariantByID(t, report, "I3").Counts[eventType]
		if count.Raw != 2 || count.Unique != 2 {
			t.Errorf("%s 去重前后计数=%+v，期望 raw=2 unique=2", eventType, count)
		}
	}
}

func TestNoApplicableEvents_IsNAInsteadOfVacuousPass(t *testing.T) {
	report := Validate(goodFauxEvents(), nil)
	i2 := invariantByID(t, report, "I2")
	if i2.Status != StatusNA || i2.Checked != 0 {
		t.Fatalf("0 条声明边必须是 N/A，不得空真 PASS：%+v", i2)
	}

	terminalOnly := Validate([]events.Event{
		testEvent(1, events.TypeGoalCompleted, "", nil),
	}, nil)
	for _, id := range []string{"I2", "I3", "I4", "I5"} {
		if got := invariantByID(t, terminalOnly, id).Status; got != StatusNA {
			t.Errorf("终态后无推进事件时 %s 应 N/A，实得 %s", id, got)
		}
	}
	if got := invariantByID(t, terminalOnly, "I1").Status; got != StatusPass {
		t.Errorf("存在终态且没有越界推进时 I1 应为实质 PASS，实得 %s", got)
	}
	if !terminalOnly.Passed() {
		t.Error("一条实质 PASS、其余 N/A 不应被整体判失败")
	}
	if Validate(nil, nil).Passed() {
		t.Error("全 N/A 的空报告不得冒充整体通过")
	}
}

func TestFirstViolation_ReportsOriginalSeqPair(t *testing.T) {
	i1Events := append(goodFauxEvents(),
		testEvent(15, events.TypeActionCompleted, testGoalID+"_act_01", nil))
	i1 := invariantByID(t, Validate(i1Events, goodEdges()), "I1")
	if i1.FirstViolation == nil || i1.FirstViolation.TerminalSeq != 14 || i1.FirstViolation.ProgressSeq != 15 {
		t.Fatalf("I1 首个违例必须给出终态 seq→推进 seq：%+v", i1.FirstViolation)
	}

	i4Events := goodFauxEvents()
	i4Events[1].Payload["result"] = "FAIL"
	i4 := invariantByID(t, Validate(i4Events, goodEdges()), "I4")
	if i4.FirstViolation == nil || i4.FirstViolation.StartedSeq != 5 ||
		i4.FirstViolation.ApprovedSeq != 3 || i4.FirstViolation.CheckPassSeq != 0 {
		t.Fatalf("I4 首个违例必须给出 Started seq 及前置 seq：%+v", i4.FirstViolation)
	}
}

func TestEveryInvariant_HasAViolatingWAL(t *testing.T) {
	tests := []struct {
		name   string
		target string
		mutate func([]events.Event) []events.Event
	}{
		{
			name: "I1_terminal_then_execution", target: "I1",
			mutate: func(evts []events.Event) []events.Event {
				return append(evts, testEvent(15, events.TypeActionCompleted, testGoalID+"_act_01", nil))
			},
		},
		{
			name: "I2_successor_requested_before_predecessor_completed", target: "I2",
			mutate: func(evts []events.Event) []events.Event {
				evts[9].Seq = 6 // act_02 Requested 早于 act_01 Completed seq=7。
				return evts
			},
		},
		{
			name: "I3_duplicate_approved", target: "I3",
			mutate: func(evts []events.Event) []events.Event {
				evts[13].Seq = 15
				return append(evts, testEvent(14, events.TypeActionApproved, testGoalID+"_act_01", nil))
			},
		},
		{
			name: "I4_check_not_pass", target: "I4",
			mutate: func(evts []events.Event) []events.Event {
				evts[7].Payload["result"] = "FAIL"
				return evts
			},
		},
		{
			name: "I5_requested_without_execution", target: "I5",
			mutate: func(evts []events.Event) []events.Event {
				return append(evts[:10], evts[11:]...) // 删除 act_02 Started。
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := Validate(test.mutate(goodFauxEvents()), goodEdges())
			result := invariantByID(t, report, test.target)
			if result.Status != StatusFail {
				t.Fatalf("手工违例未使 %s 变红: %+v", test.target, result)
			}
			if len(result.Violations) == 0 {
				t.Fatalf("%s 变红但没有可定位违例", test.target)
			}
			if report.Passed() {
				t.Fatalf("含 %s 违例的报告不得整体通过", test.target)
			}
		})
	}
}

func TestI2_SequentialEdgeAlsoDetectsInversion(t *testing.T) {
	evts := goodFauxEvents()
	evts[9].Seq = 6
	report := Validate(evts, []Edge{{From: "1", To: "2", Type: "sequential"}})
	if got := invariantByID(t, report, "I2").Status; got != StatusFail {
		t.Fatalf("sequential 显式边倒序必须变红，实得 %s", got)
	}
}

func TestLoadEdges_FromArchivedStructuredPlan(t *testing.T) {
	response := llm.ChatResponse{ToolCalls: []llm.ToolCall{{
		ID: "call-semantic-plan", Name: llm.PlanGoalToolName,
		Arguments: `{"nodes":[],"edges":[{"from":"1","to":"2","type":"on_completion"}]}`,
	}}}
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plan-response.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	edges, err := LoadEdges(path)
	if err != nil {
		t.Fatalf("读取归档结构化计划: %v", err)
	}
	if len(edges) != 1 || edges[0] != (Edge{From: "1", To: "2", Type: "on_completion"}) {
		t.Fatalf("计划边=%+v", edges)
	}
}

func TestLoadEdges_RejectsContentOnlyResponse(t *testing.T) {
	data, err := json.Marshal(llm.ChatResponse{Content: `{"edges":[]}`})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "content-only.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEdges(path); err == nil {
		t.Fatal("Content 中的计划文本不得被当作结构化计划边")
	}
}

func TestLoadEdges_RejectsMultiplePlanCallsEvenIfFirstHasEmptyArguments(t *testing.T) {
	response := llm.ChatResponse{ToolCalls: []llm.ToolCall{
		{ID: "call-empty", Name: llm.PlanGoalToolName, Arguments: ""},
		{ID: "call-second", Name: llm.PlanGoalToolName, Arguments: `{"edges":[]}`},
	}}
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "multiple-plans.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEdges(path); err == nil {
		t.Fatal("多个 plan_goal ToolCall 必须拒绝，即使第一个 arguments 为空")
	}
}
