// Package semanticwal 校验 WAL 的事件关系；它独立于六断言，也不读取 state.json。
package semanticwal

import (
	"fmt"
	"sort"
	"strings"

	"github.com/goalos/goalos/pkg/events"
)

// Edge 是计划显式声明的节点依赖。sequential 与 on_completion 都要求前序完成后才派发后继。
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Type string `json:"type"`
}

// Status 是一条不变量的判别结果。N/A 表示没有适用事件，不算空真通过。
type Status string

const (
	StatusPass Status = "PASS"
	StatusFail Status = "FAIL"
	StatusNA   Status = "N/A"
)

// EventCount 同时保留原始事件数和按 (goal_id, action_id) 去重后的数量。
type EventCount struct {
	Raw    int `json:"raw"`
	Unique int `json:"unique"`
}

// FirstViolation 把首个违例定位到原始 WAL seq；零值表示对应前置事件不存在。
type FirstViolation struct {
	Reason       string `json:"reason"`
	TerminalSeq  int    `json:"terminal_seq,omitempty"`
	ProgressSeq  int    `json:"progress_seq,omitempty"`
	CompletedSeq int    `json:"completed_seq,omitempty"`
	RequestedSeq int    `json:"requested_seq,omitempty"`
	StartedSeq   int    `json:"started_seq,omitempty"`
	ApprovedSeq  int    `json:"approved_seq,omitempty"`
	CheckPassSeq int    `json:"check_pass_seq,omitempty"`
}

// InvariantResult 给出机器可读结论和可直接定位到 seq 的违例。
type InvariantResult struct {
	ID             string                `json:"id"`
	Status         Status                `json:"status"`
	Checked        int                   `json:"checked"`
	Summary        string                `json:"summary"`
	Counts         map[string]EventCount `json:"counts,omitempty"`
	FirstViolation *FirstViolation       `json:"first_violation,omitempty"`
	Violations     []string              `json:"violations,omitempty"`
}

// Report 按 I1–I5 固定顺序返回结果。
type Report struct {
	Invariants []InvariantResult `json:"invariants"`
}

// Passed 要求至少一条 PASS、没有 FAIL，且其余结果只能是 N/A。
// 因而 N/A 不冒充单项通过，全 N/A 的空报告也不能冒充整体通过。
func (r Report) Passed() bool {
	if len(r.Invariants) != 5 {
		return false
	}
	hasPass := false
	for _, result := range r.Invariants {
		switch result.Status {
		case StatusPass:
			hasPass = true
		case StatusNA:
		default:
			return false
		}
	}
	return hasPass
}

type actionKey struct {
	goal   string
	action string
}

func (k actionKey) String() string {
	return fmt.Sprintf("goal=%s action=%s", k.goal, k.action)
}

func actionOf(evt events.Event) actionKey {
	actionID := ""
	if evt.ActionID != nil {
		actionID = *evt.ActionID
	}
	if payloadID, ok := evt.Payload["action_id"].(string); ok && payloadID != "" {
		actionID = payloadID
	}
	return actionKey{goal: evt.GoalID, action: actionID}
}

func isGoalTerminal(eventType string) bool {
	switch eventType {
	case events.TypeGoalCompleted, events.TypeGoalFailed, events.TypeGoalStopped, events.TypeGoalCancelled:
		return true
	default:
		return false
	}
}

func isPostTerminalProgress(eventType string) bool {
	switch eventType {
	case events.TypeMissionGenerated, events.TypeActionApproved, events.TypeActionExecutionRequested,
		events.TypeActionStarted, events.TypeActionCompleted:
		return true
	default:
		return false
	}
}

// Validate 只消费事件和显式计划边。输入会先复制再按 seq 排序，不依赖调用方顺序。
func Validate(input []events.Event, edges []Edge) Report {
	evts := append([]events.Event(nil), input...)
	sort.SliceStable(evts, func(i, j int) bool { return evts[i].Seq < evts[j].Seq })
	return Report{Invariants: []InvariantResult{
		validateI1(evts),
		validateI2(evts, edges),
		validateI3(evts),
		validateI4(evts),
		validateI5(evts),
	}}
}

func result(id string, checked int, violations []string, summary string) InvariantResult {
	status := StatusPass
	if checked == 0 {
		status = StatusNA
	}
	if len(violations) > 0 {
		status = StatusFail
	}
	return InvariantResult{ID: id, Status: status, Checked: checked, Summary: summary, Violations: violations}
}

func validateI1(evts []events.Event) InvariantResult {
	terminalByGoal := make(map[string]events.Event)
	violations := []string{}
	checked := 0
	var first *FirstViolation
	for _, evt := range evts {
		if terminal, ok := terminalByGoal[evt.GoalID]; ok && isPostTerminalProgress(evt.Type) {
			reason := fmt.Sprintf(
				"终态 %s seq=%d 后仍有 %s seq=%d (%s)", terminal.Type, terminal.Seq, evt.Type, evt.Seq, actionOf(evt).String())
			violations = append(violations, reason)
			if first == nil {
				first = &FirstViolation{Reason: reason, TerminalSeq: terminal.Seq, ProgressSeq: evt.Seq}
			}
		}
		if isGoalTerminal(evt.Type) {
			if _, exists := terminalByGoal[evt.GoalID]; !exists {
				terminalByGoal[evt.GoalID] = evt
				checked++
			}
		}
	}
	res := result("I1", checked, violations, "Goal 终态后不得再生成 mission、审批、执行请求、启动或完成事件")
	res.FirstViolation = first
	return res
}

func missionNodeActions(evts []events.Event) map[string]map[string]string {
	byGoal := make(map[string]map[string]string)
	for _, evt := range evts {
		if evt.Type != events.TypeMissionGenerated {
			continue
		}
		nodes, ok := evt.Payload["nodes"].([]interface{})
		if !ok {
			continue
		}
		mapping := byGoal[evt.GoalID]
		if mapping == nil {
			mapping = make(map[string]string)
			byGoal[evt.GoalID] = mapping
		}
		for i, raw := range nodes {
			node, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			nodeID, ok := node["id"].(string)
			if ok && nodeID != "" {
				mapping[nodeID] = fmt.Sprintf("%s_act_%02d", evt.GoalID, i+1)
			}
		}
	}
	return byGoal
}

func firstSeqByAction(evts []events.Event, eventType string) map[actionKey]int {
	first := make(map[actionKey]int)
	for _, evt := range evts {
		if evt.Type != eventType {
			continue
		}
		key := actionOf(evt)
		if previous, exists := first[key]; !exists || evt.Seq < previous {
			first[key] = evt.Seq
		}
	}
	return first
}

func dependencyEdge(edgeType string) bool {
	return edgeType == "on_completion" || edgeType == "sequential"
}

func validateI2(evts []events.Event, edges []Edge) InvariantResult {
	completed := firstSeqByAction(evts, events.TypeActionCompleted)
	requested := firstSeqByAction(evts, events.TypeActionExecutionRequested)
	started := firstSeqByAction(evts, events.TypeActionStarted)
	nodeActions := missionNodeActions(evts)
	goals := make(map[string]bool)
	for _, evt := range evts {
		goals[evt.GoalID] = true
	}
	goalList := make([]string, 0, len(goals))
	for goalID := range goals {
		goalList = append(goalList, goalID)
	}
	sort.Strings(goalList)

	violations := []string{}
	checked := 0
	var first *FirstViolation
	record := func(reason string, location FirstViolation) {
		violations = append(violations, reason)
		if first == nil {
			location.Reason = reason
			first = &location
		}
	}
	for _, goalID := range goalList {
		for _, edge := range edges {
			if !dependencyEdge(edge.Type) {
				continue
			}
			checked++
			fromAction, toAction := edge.From, edge.To
			if mapping := nodeActions[goalID]; mapping != nil {
				if mapped := mapping[edge.From]; mapped != "" {
					fromAction = mapped
				}
				if mapped := mapping[edge.To]; mapped != "" {
					toAction = mapped
				}
			}
			fromKey := actionKey{goal: goalID, action: fromAction}
			toKey := actionKey{goal: goalID, action: toAction}
			completedSeq, hasCompleted := completed[fromKey]
			requestedSeq, hasRequested := requested[toKey]
			if !hasCompleted || !hasRequested {
				reason := fmt.Sprintf(
					"依赖 %s(%s→%s) 端点证据不全：Completed[%s]=%d Requested[%s]=%d",
					edge.Type, edge.From, edge.To, fromKey.String(), completedSeq, toKey.String(), requestedSeq)
				record(reason, FirstViolation{CompletedSeq: completedSeq, RequestedSeq: requestedSeq})
				continue
			}
			if completedSeq >= requestedSeq {
				reason := fmt.Sprintf(
					"依赖 %s(%s→%s) 倒序：Completed[%s]=%d 必须早于 Requested[%s]=%d",
					edge.Type, edge.From, edge.To, fromKey.String(), completedSeq, toKey.String(), requestedSeq)
				record(reason, FirstViolation{CompletedSeq: completedSeq, RequestedSeq: requestedSeq})
			}
			if startedSeq := started[toKey]; startedSeq > 0 && completedSeq >= startedSeq {
				reason := fmt.Sprintf(
					"依赖 %s(%s→%s) 倒序：Completed[%s]=%d 必须早于 Started[%s]=%d",
					edge.Type, edge.From, edge.To, fromKey.String(), completedSeq, toKey.String(), startedSeq)
				record(reason, FirstViolation{CompletedSeq: completedSeq, StartedSeq: startedSeq})
			}
		}
	}
	res := result("I2", checked, violations, "每条 on_completion/sequential 显式依赖均要求前序 Completed 早于后继 Requested/Started")
	res.FirstViolation = first
	return res
}

func validateI3(evts []events.Event) InvariantResult {
	tracked := []string{
		events.TypeActionApproved, events.TypeActionExecutionRequested,
		events.TypeActionStarted, events.TypePluginProcessStarted,
	}
	raw := make(map[string]int)
	byAction := make(map[string]map[actionKey]int)
	actions := make(map[actionKey]bool)
	violations := []string{}
	for _, eventType := range tracked {
		byAction[eventType] = make(map[actionKey]int)
	}
	for _, evt := range evts {
		counts, ok := byAction[evt.Type]
		if !ok {
			continue
		}
		key := actionOf(evt)
		raw[evt.Type]++
		counts[key]++
		actions[key] = true
		if key.action == "" {
			violations = append(violations, fmt.Sprintf("%s seq=%d 缺 action_id", evt.Type, evt.Seq))
		}
	}
	actionList := make([]actionKey, 0, len(actions))
	for key := range actions {
		actionList = append(actionList, key)
	}
	sort.Slice(actionList, func(i, j int) bool {
		if actionList[i].goal == actionList[j].goal {
			return actionList[i].action < actionList[j].action
		}
		return actionList[i].goal < actionList[j].goal
	})
	for _, key := range actionList {
		for _, eventType := range tracked {
			if count := byAction[eventType][key]; count != 1 {
				violations = append(violations, fmt.Sprintf("%s 的 %s 次数=%d，要求恰一次", key.String(), eventType, count))
			}
		}
	}
	counts := make(map[string]EventCount, len(tracked))
	for _, eventType := range tracked {
		counts[eventType] = EventCount{Raw: raw[eventType], Unique: len(byAction[eventType])}
	}
	checked := 0
	for _, count := range raw {
		checked += count
	}
	res := result("I3", checked, violations, "每 action 的 Approved/Requested/Started/PluginProcessStarted 各恰一次")
	res.Counts = counts
	return res
}

func validateI4(evts []events.Event) InvariantResult {
	approved := firstSeqByAction(evts, events.TypeActionApproved)
	checkPassed := make(map[actionKey]int)
	for _, evt := range evts {
		if evt.Type != events.TypeCheckPerformed {
			continue
		}
		checkResult, _ := evt.Payload["result"].(string)
		if !strings.EqualFold(checkResult, "PASS") {
			continue
		}
		key := actionOf(evt)
		if previous, exists := checkPassed[key]; !exists || evt.Seq < previous {
			checkPassed[key] = evt.Seq
		}
	}
	violations := []string{}
	checked := 0
	var first *FirstViolation
	for _, evt := range evts {
		if evt.Type != events.TypeActionStarted {
			continue
		}
		checked++
		key := actionOf(evt)
		approvedSeq := approved[key]
		checkSeq := checkPassed[key]
		missingApproved := approvedSeq == 0 || approvedSeq >= evt.Seq
		missingCheck := checkSeq == 0 || checkSeq >= evt.Seq
		if missingApproved {
			violations = append(violations, fmt.Sprintf(
				"Started seq=%d 前无 ActionApproved (%s, Approved seq=%d)", evt.Seq, key.String(), approvedSeq))
		}
		if missingCheck {
			violations = append(violations, fmt.Sprintf(
				"Started seq=%d 前无 CheckPerformed(result=PASS) (%s, CheckPASS seq=%d)", evt.Seq, key.String(), checkSeq))
		}
		if first == nil && (missingApproved || missingCheck) {
			first = &FirstViolation{
				Reason: "Started 缺少治理前置", StartedSeq: evt.Seq,
				ApprovedSeq: approvedSeq, CheckPassSeq: checkSeq,
			}
		}
	}
	res := result("I4", checked, violations, "每 action 启动前必须已有同 action 的 ActionApproved 与 CheckPerformed(result=PASS)")
	res.FirstViolation = first
	return res
}

func validateI5(evts []events.Event) InvariantResult {
	requested := firstSeqByAction(evts, events.TypeActionExecutionRequested)
	started := firstSeqByAction(evts, events.TypeActionStarted)
	violations := []string{}
	if len(requested) != len(started) {
		violations = append(violations, fmt.Sprintf(
			"Requested 去重节点数=%d，已启动执行节点数=%d，要求相等", len(requested), len(started)))
	}
	return result("I5", len(requested), violations, "ActionExecutionRequested 去重数量等于 ActionStarted 去重数量")
}
