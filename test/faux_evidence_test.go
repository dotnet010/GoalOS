package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/governance"
	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/llm/faux"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/internal/pluginrunner"
	"github.com/goalos/goalos/internal/scheduler"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
	"github.com/goalos/goalos/test/ignitionkit"
)

const fauxEvidenceChildEnv = "GOALOS_FAUX_EVIDENCE_CHILD"

// fauxChatClient 只存在于子测试进程；生产配置和二进制均不能选择 faux。
type fauxChatClient struct{ provider *faux.Provider }

func (c fauxChatClient) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	return c.provider.Complete(ctx, req)
}

func (c fauxChatClient) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	return nil, errors.New("faux 证据场景仅覆盖非流式 Chat")
}

// s1TraceClient 只在测试边界记录 LLM 调用与 WAL seq，不给生产代码增加打点。
// S1 使用 faux，因此这里记录的是高层调用序号；真实 HTTP 交换序号只由 live wire 证据证明。
type s1TraceClient struct {
	t      *testing.T
	next   ignitionkit.ChatClient
	store  *statestore.Store
	goalID string

	mu     sync.Mutex
	calls  int
	active map[int]context.Context
}

func (c *s1TraceClient) latestSeq() int {
	records, err := c.store.ReplayRecords(c.goalID, 0)
	if err != nil {
		c.t.Logf("S1TRACE wal_read_error=%v", err)
		return -1
	}
	if len(records) == 0 {
		return 0
	}
	var evt events.Event
	if err := json.Unmarshal(records[len(records)-1].JSON, &evt); err != nil {
		c.t.Logf("S1TRACE wal_decode_error=%v", err)
		return -1
	}
	return evt.Seq
}

func (c *s1TraceClient) latestSeqOfType(eventType string) int {
	records, err := c.store.ReplayRecords(c.goalID, 0)
	if err != nil {
		c.t.Logf("S1TRACE wal_read_error=%v", err)
		return -1
	}
	for i := len(records) - 1; i >= 0; i-- {
		var evt events.Event
		if err := json.Unmarshal(records[i].JSON, &evt); err != nil {
			c.t.Logf("S1TRACE wal_decode_error=%v", err)
			return -1
		}
		if evt.Type == eventType {
			return evt.Seq
		}
	}
	return 0
}

func (c *s1TraceClient) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	if c.active == nil {
		c.active = make(map[int]context.Context)
	}
	c.active[call] = ctx
	c.mu.Unlock()
	tool := "none"
	if len(req.Tools) > 0 {
		tool = req.Tools[0].Name
	}
	c.t.Logf("S1TRACE llm_start call=%d tool=%s wal_seq=%d goal_failed_seq=%d ctx_err=%v",
		call, tool, c.latestSeq(), c.latestSeqOfType(events.TypeGoalFailed), ctx.Err())
	resp, err := c.next.Chat(ctx, req)
	c.mu.Lock()
	delete(c.active, call)
	c.mu.Unlock()
	c.t.Logf("S1TRACE llm_end call=%d wal_seq=%d ctx_err=%v err=%v", call, c.latestSeq(), ctx.Err(), err)
	return resp, err
}

func (c *s1TraceClient) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	return nil, errors.New("S1TRACE 不覆盖流式调用")
}

func (c *s1TraceClient) goalFailed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t.Logf("S1TRACE goal_failed wal_seq=%d active_llm=%d", c.latestSeqOfType(events.TypeGoalFailed), len(c.active))
	for call, ctx := range c.active {
		c.t.Logf("S1TRACE goal_failed_active_call=%d ctx_err=%v", call, ctx.Err())
	}
}

func shellSingleQuote(path string) string {
	return "'" + strings.ReplaceAll(filepath.ToSlash(path), "'", "'\"'\"'") + "'"
}

func fauxPlanArguments(t *testing.T, p *ignitionkit.Pack, scenario string) string {
	t.Helper()
	targetDir := p.WorkPath("targets")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatalf("创建 faux 目标目录: %v", err)
	}
	var nodes []map[string]interface{}
	edges := []map[string]interface{}{}
	switch scenario {
	case "S1":
		target := filepath.Join(targetDir, "s1.txt")
		nodes = []map[string]interface{}{{
			"id": "1", "type": "action", "description": "写入单节点证据目标",
			"action_type": "shell.execute", "target": "printf 'Hello World\\n' > " + shellSingleQuote(target),
		}}
	case "S2":
		target := filepath.Join(targetDir, "s2.txt")
		nodes = []map[string]interface{}{
			{"id": "1", "type": "action", "description": "写入依赖源", "action_type": "shell.execute",
				"target": "printf 's2-dependency\\n' > " + shellSingleQuote(target)},
			{"id": "2", "type": "action", "description": "读取依赖源", "action_type": "shell.execute",
				"target": "cat " + shellSingleQuote(target)},
		}
		edges = append(edges, map[string]interface{}{"from": "1", "to": "2", "type": "on_completion"})
	case "S2Prime":
		// S2 无论红绿均独立运行；字面路径仅传给 shell，不传给 Windows 原生文件 API。
		nodes = []map[string]interface{}{
			{"id": "1", "type": "action", "description": "写入字面 tmp 目标", "action_type": "shell.execute",
				"target": "printf 'Hello World\\n' > /tmp/hello.txt"},
			{"id": "2", "type": "action", "description": "读取字面 tmp 目标", "action_type": "shell.execute",
				"target": "cat /tmp/hello.txt"},
		}
		edges = append(edges, map[string]interface{}{"from": "1", "to": "2", "type": "on_completion"})
	case "S3":
		nodes = []map[string]interface{}{{
			"id": "1", "type": "action", "description": "产生可审计的命令失败",
			"action_type": "shell.execute", "target": "printf 's3-stdout\\n'; printf 's3-stderr\\n' >&2; exit 7",
		}}
	default:
		t.Fatalf("未知 faux 场景 %q", scenario)
	}
	data, err := json.Marshal(map[string]interface{}{"nodes": nodes, "edges": edges})
	if err != nil {
		t.Fatalf("编码 faux 计划: %v", err)
	}
	return string(data)
}

func newFauxProvider(t *testing.T, p *ignitionkit.Pack, scenario string) *faux.Provider {
	t.Helper()
	align := `{"criteria":{"goal_type":"automation","success_definition":"执行固定证据场景","acceptance_criteria":["保留完整 WAL"],"constraints":[],"must_have":[],"complexity":"low"},"analysis":{"complexity":"low","required_capabilities":["shell.execute"],"suggested_flow":"generic-v1","risk_assessment":"L1","estimated_steps":1,"reasoning":"确定性测试"}}`
	return faux.New(
		faux.ToolCall(llm.ToolCall{
			ID: "call-faux-align-" + scenario, Name: llm.AlignAnalyzeToolName, Arguments: align,
		}),
		faux.ToolCall(llm.ToolCall{
			ID: "call-faux-" + scenario, Name: llm.PlanGoalToolName, Arguments: fauxPlanArguments(t, p, scenario),
		}),
	)
}

// TestFauxEvidenceChild 是包装层的子进程入口；普通回归无场景环境时明确跳过。
func TestFauxEvidenceChild(t *testing.T) {
	scenario := os.Getenv(fauxEvidenceChildEnv)
	if scenario == "" {
		t.Skip("faux 证据子进程仅由父测试包装启动")
	}
	p, err := ignitionkit.Open(os.Getenv(ignitionkit.RunDirEnv))
	if err != nil {
		t.Fatalf("ERROR: 打开证据包: %v", err)
	}
	if p.Scenario != scenario {
		t.Fatalf("ERROR: 场景与 run 元数据不符: %q / %q", scenario, p.Scenario)
	}
	runFauxEvidence(t, p, scenario)
}

func runFauxEvidence(t *testing.T, p *ignitionkit.Pack, scenario string) {
	t.Helper()
	t.Setenv("HOME", p.WorkHome())
	t.Setenv("USERPROFILE", p.WorkHome())
	if err := os.MkdirAll(filepath.Join(p.WorkHome(), ".goalos", "logs"), 0o700); err != nil {
		t.Fatalf("ERROR: 创建隔离审计目录: %v", err)
	}
	bus := eventbus.New()
	store := statestore.New(filepath.Join(p.WorkHome(), "events"))
	bus.SetPersister(func(evt events.Event) error { return store.Append(evt.GoalID, evt) })

	observed := make(chan events.Event, 128)
	for _, eventType := range []string{
		events.TypeActionCompleted, events.TypeActionFailed, events.TypeGoalCompleted, events.TypeGoalFailed,
	} {
		eventType := eventType
		bus.Subscribe(eventType, func(evt events.Event) error {
			observed <- evt
			return nil
		})
	}

	goalAnchor := scheduler.NewGoalAnchorTracker(20)
	sched := scheduler.New(bus, store, goalAnchor)
	sched.SetAutonomyLevel("autonomous")
	sched.Start()
	gov := governance.New(bus, nil)
	gov.RegisterCapabilities("test-plugin", []string{"fs.read", "fs.write", "shell.execute"})
	gov.SetAutonomyLevel("autonomous")
	gov.Start()
	t.Cleanup(gov.Stop)

	provider := newFauxProvider(t, p, scenario)
	recorder := ignitionkit.NewLLMRecorder(p, fauxChatClient{provider: provider})
	var chatClient ignitionkit.ChatClient = recorder
	if scenario == "S1" {
		traced := &s1TraceClient{t: t, next: recorder, store: store, goalID: p.GoalID}
		chatClient = traced
		bus.Subscribe(events.TypeGoalFailed, func(events.Event) error {
			traced.goalFailed()
			return nil
		})
	}
	goalAgent := missionengine.NewGoalAgentWithBus(chatClient, bus)
	goalAgent.SetPlanTimeout(5 * time.Second)
	missionEng := missionengine.New(bus, goalAgent)
	missionEng.SetAutoConfirm(true)
	missionEng.Start()

	pr := scheduler.NewPipelineRunner(bus, store)
	bus.Subscribe(events.TypeGoalCreated, func(evt events.Event) error {
		gr := scheduler.NewGoalRunner(scheduler.GoalFromCreatedEvent(evt), bus, store, pr, goalAnchor)
		go func() { _ = gr.Execute() }()
		return nil
	})
	runner := pluginrunner.New(bus, nil, nil)
	runner.Start()
	if len(runner.DiscoveredPlugins()) == 0 {
		t.Fatal("ERROR: 真实 shell 插件未发现；需先 make build-plugins")
	}

	bus.Publish(events.NewEvent(events.TypeGoalCreated, p.GoalID, "daemon").WithPayload(map[string]interface{}{
		"title": "faux 确定性证据场景 " + scenario, "description": "第六轮 S 场景",
	}))

	expectedActions := 1
	if scenario == "S2" || scenario == "S2Prime" {
		expectedActions = 2
	}
	actionTerminal := make(map[string]bool)
	goalTerminal := false
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	for !(goalTerminal && len(actionTerminal) >= expectedActions) {
		select {
		case evt := <-observed:
			switch evt.Type {
			case events.TypeActionCompleted, events.TypeActionFailed:
				actionID, _ := evt.Payload["action_id"].(string)
				if actionID != "" {
					actionTerminal[actionID] = true
				}
			case events.TypeGoalCompleted, events.TypeGoalFailed:
				goalTerminal = true
			}
		case <-deadline.C:
			t.Logf("观察窗口结束：goal_terminal=%v action_terminal=%v", goalTerminal, actionTerminal)
			goto observedDone
		}
	}

observedDone:
	if pending := provider.Pending(); pending != 0 {
		t.Errorf("faux 脚本未完整消费：剩余 %d 步", pending)
	}
	if state, err := store.LoadState(p.GoalID); err == nil {
		t.Logf("归档前状态：internal_state=%q", state.InternalState)
	} else {
		t.Logf("归档前状态不可读：%v", err)
	}
}

type fauxRun struct {
	pack   *ignitionkit.Pack
	child  ignitionkit.ChildResult
	runErr error
}

func startFauxRun(t *testing.T, scenario string) fauxRun {
	t.Helper()
	t.Setenv("GOALOS_PLUGINS_DIR", repoPluginsDir(t))
	root, err := ignitionkit.DefaultRoot()
	if err != nil {
		t.Fatalf("ERROR: 证据根目录: %v", err)
	}
	goalID := "goal_faux_" + strings.ToLower(scenario)
	p, err := ignitionkit.Create(root, scenario, goalID)
	if err != nil {
		t.Fatalf("ERROR: 创建证据包: %v", err)
	}
	t.Logf("证据目录：%s", p.RunDir)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	child, runErr := p.RunChild(ctx, "TestFauxEvidenceChild", fauxEvidenceChildEnv+"="+scenario)
	return fauxRun{pack: p, child: child, runErr: runErr}
}

func (r fauxRun) finish(t *testing.T) {
	t.Helper()
	if err := r.pack.RunSemanticWAL(); err != nil {
		t.Errorf("ERROR: semanticwal 无法运行，本次运行无效: %v", err)
	} else if err := r.pack.Seal(); err != nil {
		t.Errorf("ERROR: 证据包封存失败，本次运行无效: %v", err)
	}
	if r.runErr != nil {
		t.Errorf("ERROR: 运行/证据采集失败，本次运行无效: %v", r.runErr)
	}
	if r.child.ExitCode != 0 {
		t.Errorf("子测试数字退出码=%d（stdout/stderr 已归档）", r.child.ExitCode)
	}
}

func evaluateOriginalCriteria(t *testing.T, p *ignitionkit.Pack) (ignitionkit.CriteriaReport, error) {
	t.Helper()
	bashPath, err := resolveVerifiedBash()
	if err != nil {
		return ignitionkit.CriteriaReport{}, err
	}
	scriptPath, err := filepath.Abs(filepath.Join("e2e", "ignition_test.sh"))
	if err != nil {
		return ignitionkit.CriteriaReport{}, err
	}
	return ignitionkit.EvaluateSixCriteria(p, bashPath, scriptPath)
}

func TestFauxS1_OriginalCriteria(t *testing.T) {
	run := startFauxRun(t, "S1")
	report, criteriaErr := evaluateOriginalCriteria(t, run.pack)
	for _, result := range report.Results {
		if result.ID == 1 {
			t.Logf("①单独标注（根因 B，不计入 S1 通过）：passed=%v", result.Passed)
		}
	}
	if criteriaErr == nil {
		criteriaErr = report.Require(2, 3, 4, 5)
	}
	run.finish(t)
	if criteriaErr != nil {
		t.Errorf("S1 原判据②③④⑤：%v", criteriaErr)
	}
}

func actionEventCounts(evts []events.Event, eventType string) map[string]int {
	counts := make(map[string]int)
	for _, evt := range evts {
		if evt.Type != eventType {
			continue
		}
		actionID, _ := evt.Payload["action_id"].(string)
		if actionID == "" && evt.ActionID != nil {
			actionID = *evt.ActionID
		}
		counts[actionID]++
	}
	return counts
}

func eventSequences(evts []events.Event, eventType, actionID string) []int {
	var seqs []int
	for _, evt := range evts {
		if evt.Type != eventType {
			continue
		}
		got, _ := evt.Payload["action_id"].(string)
		if got == "" && evt.ActionID != nil {
			got = *evt.ActionID
		}
		if actionID == "" || got == actionID {
			seqs = append(seqs, evt.Seq)
		}
	}
	return seqs
}

func evaluateS2(t *testing.T, p *ignitionkit.Pack, wantOutput string) error {
	t.Helper()
	evts, err := p.Events()
	if err != nil {
		return fmt.Errorf("读取 S2 WAL: %w", err)
	}
	act1 := p.GoalID + "_act_01"
	act2 := p.GoalID + "_act_02"
	failures := []string{}
	completed1 := eventSequences(evts, events.TypeActionCompleted, act1)
	requested2 := eventSequences(evts, events.TypeActionExecutionRequested, act2)
	if len(completed1) != 1 || len(requested2) != 1 || completed1[0] >= requested2[0] {
		failures = append(failures, fmt.Sprintf("依赖 seq 不成立：Completed[1]=%v Requested[2]=%v", completed1, requested2))
	}
	for _, eventType := range []string{
		events.TypeActionExecutionRequested, events.TypeActionApproved, events.TypePluginProcessStarted,
	} {
		counts := actionEventCounts(evts, eventType)
		if len(counts) != 2 || counts[act1] != 1 || counts[act2] != 1 {
			failures = append(failures, fmt.Sprintf("%s 按 action_id 去重计数=%v", eventType, counts))
		}
	}
	for _, actionID := range []string{act1, act2} {
		if got := eventSequences(evts, events.TypeActionCompleted, actionID); len(got) != 1 {
			failures = append(failures, fmt.Sprintf("%s ActionCompleted seq=%v", actionID, got))
		}
	}
	evidence2 := false
	for _, evt := range evts {
		if evt.Type != events.TypeActionExecutionEvidence {
			continue
		}
		actionID, _ := evt.Payload["action_id"].(string)
		available, _ := evt.Payload["exit_code_available"].(bool)
		if !available {
			failures = append(failures, fmt.Sprintf("%s 缺真实命令退出码", actionID))
		}
		if actionID == act2 {
			stdout, _ := evt.Payload["stdout"].(string)
			evidence2 = strings.Contains(stdout, wantOutput)
		}
	}
	if !evidence2 {
		failures = append(failures, fmt.Sprintf("act_02 stdout 未包含 %q", wantOutput))
	}
	report := map[string]interface{}{
		"scenario": p.Scenario, "completed_act_01_seq": completed1, "requested_act_02_seq": requested2,
		"failures": failures, "wal": p.EvidencePath(filepath.Join("wal", "events.jsonl")),
	}
	if err := p.WriteJSON(filepath.Join("scenario", "report.json"), report); err != nil {
		return err
	}
	if len(failures) > 0 {
		return fmt.Errorf("S2 依赖/执行判据失败：%s", strings.Join(failures, "; "))
	}
	return nil
}

func TestFauxS2_DependencyOrder(t *testing.T) {
	run := startFauxRun(t, "S2")
	s2Err := evaluateS2(t, run.pack, "s2-dependency")
	run.finish(t)
	if s2Err != nil {
		t.Errorf("S2 红：scheduler/executor 依赖语义独立立案，不并入 LLM 修复：%v", s2Err)
		t.Log("S2 仍为红；按第七轮裁定继续独立运行 S2′，分别判别顺序与字面路径")
	}
	t.Run("S2Prime_literal_tmp_path", func(t *testing.T) {
		prime := startFauxRun(t, "S2Prime")
		primeErr := evaluateS2(t, prime.pack, "Hello World")
		prime.finish(t)
		if primeErr != nil {
			t.Errorf("S2′ 字面 /tmp 路径判别失败：%v", primeErr)
		}
	})
}

func evaluateS3(t *testing.T, p *ignitionkit.Pack) error {
	t.Helper()
	evts, err := p.Events()
	if err != nil {
		return err
	}
	actionID := p.GoalID + "_act_01"
	failures := eventSequences(evts, events.TypeActionFailed, actionID)
	goalFailed := eventSequences(evts, events.TypeGoalFailed, "")
	var problems []string
	converged := false
	if len(failures) == 0 {
		problems = append(problems, "没有 action 失败事件")
	} else {
		last := failures[len(failures)-1]
		for _, seq := range goalFailed {
			if seq > last {
				converged = true
			}
		}
		if !converged {
			problems = append(problems, fmt.Sprintf("最后 ActionFailed seq=%d 之后无 GoalFailed；GoalFailed seq=%v", last, goalFailed))
		}
	}
	exit7 := false
	stdoutOK := false
	stderrOK := false
	for _, evt := range evts {
		if evt.Type != events.TypeActionExecutionEvidence {
			continue
		}
		if code, ok := evt.Payload["exit_code"].(float64); ok && int(code) == 7 {
			exit7 = true
		}
		stdout, _ := evt.Payload["stdout"].(string)
		stderr, _ := evt.Payload["stderr"].(string)
		stdoutOK = stdoutOK || strings.Contains(stdout, "s3-stdout")
		stderrOK = stderrOK || strings.Contains(stderr, "s3-stderr")
	}
	if !exit7 || !stdoutOK || !stderrOK {
		problems = append(problems, fmt.Sprintf("失败证据不完整：exit7=%v stdout=%v stderr=%v", exit7, stdoutOK, stderrOK))
	}
	report := map[string]interface{}{
		"action_failed_seq": failures, "goal_failed_seq": goalFailed, "converged_after_failure": converged,
		"exit_code_7": exit7, "stdout_complete": stdoutOK, "stderr_complete": stderrOK, "problems": problems,
	}
	if err := p.WriteJSON(filepath.Join("scenario", "report.json"), report); err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("S3 未在 action 失败后有界收敛：%s", strings.Join(problems, "; "))
	}
	return nil
}

func TestFauxS3_FailureConverges(t *testing.T) {
	run := startFauxRun(t, "S3")
	s3Err := evaluateS3(t, run.pack)
	run.finish(t)
	if s3Err != nil {
		t.Errorf("S3 红：%v", s3Err)
	}
}
