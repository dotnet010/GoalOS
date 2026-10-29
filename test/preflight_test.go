package test

// preflight_test.go —— **确定性 pre-flight 车道**（秒级，不依赖 LLM）。
//
// 用脚本化 Agent + 真实插件二进制 + 生产创建入口，把 LLM 相关阻塞与
// LLM 无关阻塞二分。**本车道不是 §5.2 证据**，不替代 GOALOS_IGNITION=1
// 的真实点火。
//
// 观测纪律：事件由带锁的共享观测对象记录；不得在 helper 返回时拷贝尚未
// 填充的 slice header。所有终态、载荷、执行次数和物理产物均按实测断言。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/governance"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/internal/pluginrunner"
	"github.com/goalos/goalos/internal/scheduler"
	"github.com/goalos/goalos/internal/statestore"
	"github.com/goalos/goalos/pkg/events"
)

// scriptedAgent 返回固定合法计划的 Agent（唯一被脚本化的部件 = LLM）。
type scriptedAgent struct{ goalID string }

func (s *scriptedAgent) Align(goal string, ctx missionengine.Context) (*missionengine.CompletionCriteria, error) {
	return &missionengine.CompletionCriteria{
		GoalID:            ctx.GoalID,
		GoalType:          "generic",
		SuccessDefinition: goal,
		Complexity:        "low",
	}, nil
}

func (s *scriptedAgent) Analyze(criteria *missionengine.CompletionCriteria, ctx missionengine.Context) (*missionengine.TaskAnalysis, error) {
	return &missionengine.TaskAnalysis{
		GoalID:         ctx.GoalID,
		Complexity:     "low",
		SuggestedFlow:  "generic-v1",
		RiskAssessment: "L1",
		EstimatedSteps: 1,
	}, nil
}

func (s *scriptedAgent) Plan(criteria *missionengine.CompletionCriteria, analysis *missionengine.TaskAnalysis, flowName string, ctx missionengine.Context) (*missionengine.MissionGraph, error) {
	// 终态门检查的是 GoalOutputDir(output)，不是插件进程的 cwd（其父目录）。
	// 同一命令先建 output，再写非零产物；不把测试垃圾写进仓库。
	ws := filepath.ToSlash(scheduler.GoalOutputDir(s.goalID))
	target := fmt.Sprintf("mkdir -p %s && echo preflight-ok > %s/done.txt", ws, ws)
	return &missionengine.MissionGraph{
		GoalID: s.goalID,
		Nodes: []missionengine.GraphNode{
			{ID: "1", Type: "action", Description: "写入产出物", ActionType: "shell.execute", Target: target},
		},
		Edges: []missionengine.GraphEdge{},
	}, nil
}

func (s *scriptedAgent) Verify(code string, actionID string, ctx missionengine.Context) (*missionengine.VerificationResult, error) {
	return &missionengine.VerificationResult{ActionID: actionID, Verdict: "PASS", Reason: "pre-flight stub"}, nil
}

// preflightObservation 是跨 EventBus 同步派发与插件 goroutine 的共享观测面。
type preflightObservation struct {
	mu      sync.Mutex
	seq     int
	byType  map[string][]events.Event
	ordered []string
}

func newPreflightObservation() *preflightObservation {
	return &preflightObservation{byType: make(map[string][]events.Event)}
}

func (o *preflightObservation) record(t *testing.T, evt events.Event) {
	o.mu.Lock()
	o.seq++
	seq := o.seq
	o.byType[evt.Type] = append(o.byType[evt.Type], evt)
	o.ordered = append(o.ordered, fmt.Sprintf("%02d %s", seq, evt.Type))
	o.mu.Unlock()
	t.Logf("[PREFLIGHT-EVENT] seq=%02d type=%s goal=%s source=%s payload=%v",
		seq, evt.Type, evt.GoalID, evt.Source, evt.Payload)
}

func (o *preflightObservation) events(eventType string) []events.Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]events.Event(nil), o.byType[eventType]...)
}

func (o *preflightObservation) count(eventType string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.byType[eventType])
}

func (o *preflightObservation) trace() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.Join(o.ordered, " → ")
}

func (o *preflightObservation) total() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.seq
}

type preflightExecution struct {
	err   error
	state scheduler.GoalStatus
}

type preflightHarness struct {
	bus         *eventbus.EventBus
	store       *statestore.Store
	obs         *preflightObservation
	home        string
	goalID      string
	artifact    string
	executeDone chan struct{}

	execMu     sync.Mutex
	execResult *preflightExecution
	stopOnce   sync.Once
}

func (h *preflightHarness) execution() *preflightExecution {
	h.execMu.Lock()
	defer h.execMu.Unlock()
	if h.execResult == nil {
		return nil
	}
	copy := *h.execResult
	return &copy
}

func (h *preflightHarness) waitFor(eventType string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	lastTotal := -1
	lastChange := time.Now()
	for time.Now().Before(deadline) {
		total := h.obs.total()
		if total != lastTotal {
			lastTotal = total
			lastChange = time.Now()
		}
		planningDone := h.obs.count(events.TypeMissionGenerated)+h.obs.count(events.TypeMissionGraphRejected) > 0
		pluginDone := h.obs.count(events.TypeActionExecutionRequested) ==
			h.obs.count(events.TypeActionCompleted)+h.obs.count(events.TypeActionFailed)
		// GoalRunner 提前退出并不代表同步/异步事件链已收尾。必须等规划
		// 已落地、插件无未决执行且事件流静默，再取证据快照。
		if time.Since(lastChange) >= 150*time.Millisecond && planningDone && pluginDone &&
			(h.obs.count(eventType) > 0 || h.execution() != nil) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *preflightHarness) waitExecution(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if h.execution() != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *preflightHarness) stop() {
	h.stopOnce.Do(func() {
		// 若生产路径仍阻塞在 post_exec 等待，发送唤醒集中的取消事件，让
		// goroutine 在测试清理阶段退出；断言在此之前已取完观测快照。
		if h.execution() == nil {
			h.bus.Publish(events.NewEvent(events.TypeActionCancelled, h.goalID, "preflight-cleanup").
				WithPayload(map[string]interface{}{"action_id": "cleanup", "reason": "test cleanup"}))
			h.waitExecution(2 * time.Second)
		}
		h.bus.Shutdown()
	})
}

// preflightHome 组装完整管线（除 LLM 外全真）。
func preflightHome(t *testing.T, allowUngated bool) *preflightHarness {
	t.Helper()

	home := t.TempDir()
	// GoalOutputDir 读 HOME；Governance/PluginRunner 走 os.UserHomeDir。
	// Windows 的后者读 USERPROFILE，所以两个输入都必须隔离。
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	resolvedHome, err := os.UserHomeDir()
	if err != nil || filepath.Clean(resolvedHome) != filepath.Clean(home) {
		t.Fatalf("用户目录未隔离：os.UserHomeDir=%q, HOME=%q, err=%v", resolvedHome, home, err)
	}
	// 与 cmd/goalos/main.go:74-90 的启动建目录步骤同形；Governance 自身不建目录。
	if err := os.MkdirAll(filepath.Join(home, ".goalos", "logs"), 0o755); err != nil {
		t.Fatalf("创建隔离审计目录: %v", err)
	}

	const goalID = "goal-preflight"
	h := &preflightHarness{
		obs:         newPreflightObservation(),
		home:        home,
		goalID:      goalID,
		artifact:    filepath.Join(scheduler.GoalOutputDir(goalID), "done.txt"),
		executeDone: make(chan struct{}),
	}
	h.bus = eventbus.New()
	h.store = statestore.New(filepath.Join(home, "events"))
	h.bus.SetPersister(func(evt events.Event) error {
		return h.store.Append(evt.GoalID, evt)
	})

	// 在组件订阅之前挂观测面，保留完整同步/异步混合事件轨迹。
	observedTypes := []string{
		events.TypeGoalCreated,
		events.TypePlanRequested,
		events.TypeMissionGenerated,
		events.TypeMissionGraphRejected,
		events.TypeUserConfirmed,
		events.TypeUserRejected,
		events.TypeActionScheduled,
		events.TypeActionApproved,
		events.TypeActionExecutionRequested,
		events.TypeActionStarted,
		events.TypeActionCompleted,
		events.TypeActionFailed,
		events.TypeCheckPerformed,
		events.TypeDecidePathSelected,
		events.TypeGateBypassedByOverride,
		events.TypeGoalSettlementRequested,
		events.TypeHumanInterventionRequested,
		events.TypeGoalCompleted,
		events.TypeGoalFailed,
	}
	for _, eventType := range observedTypes {
		eventType := eventType
		h.bus.Subscribe(eventType, func(evt events.Event) error {
			h.obs.record(t, evt)
			return nil
		})
	}

	gov := governance.New(h.bus, nil)
	gov.RegisterCapabilities("shell-executor", []string{"shell.execute", "fs.read", "fs.write"})
	gov.SetAutonomyLevel("autonomous")
	gov.Start()
	t.Cleanup(gov.Stop)

	missionEng := missionengine.New(h.bus, &scriptedAgent{goalID: goalID})
	missionEng.SetAutoConfirm(true) // 与 main.go 的 autonomous 接线一致
	missionEng.Start()

	goalAnchor := scheduler.NewGoalAnchorTracker(20)
	sched := scheduler.New(h.bus, h.store, goalAnchor)
	sched.SetAutonomyLevel("autonomous") // 与 main.go 的 autonomous 接线一致
	sched.Start()
	pr := scheduler.NewPipelineRunner(h.bus, h.store)
	pr.SetAllowUngatedActionsUntilM20(allowUngated)

	h.bus.Subscribe(events.TypeGoalCreated, func(evt events.Event) error {
		gr := scheduler.NewGoalRunner(scheduler.GoalFromCreatedEvent(evt), h.bus, h.store, pr, goalAnchor)
		go func() {
			var execErr error
			defer func() {
				if r := recover(); r != nil {
					execErr = fmt.Errorf("GoalRunner panic: %v", r)
				}
				t.Logf("[PREFLIGHT-DEBUG] gr.Execute() exited: err=%v state=%s", execErr, gr.State())
				h.execMu.Lock()
				h.execResult = &preflightExecution{err: execErr, state: gr.State()}
				h.execMu.Unlock()
				close(h.executeDone)
			}()
			execErr = gr.Execute()
		}()
		return nil
	})

	t.Setenv("GOALOS_PLUGINS_DIR", repoPluginsDir(t))
	runner := pluginrunner.New(h.bus, nil, nil)
	runner.Start()
	if n := len(runner.DiscoveredPlugins()); n == 0 {
		t.Fatalf("插件发现为 0——pre-flight 需真实插件（make build-plugins）")
	}
	t.Cleanup(h.stop)
	return h
}

// repoPluginsDir 定位仓库内插件目录（测试在 GoalOS/test/ 下运行）。
func repoPluginsDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	dir := filepath.Join(filepath.Dir(wd), "plugins")
	if entries, err := os.ReadDir(filepath.Join(dir, "capability")); err != nil || len(entries) == 0 {
		t.Skipf("插件目录不可用（%s，err=%v）——需先 make build-plugins", dir, err)
	}
	return dir
}

func (h *preflightHarness) publishGoal(title string) {
	h.bus.Publish(events.NewEvent(events.TypeGoalCreated, h.goalID, "daemon").
		WithPayload(map[string]interface{}{"title": title}))
}

func (h *preflightHarness) logEvidence(t *testing.T) {
	t.Helper()
	execResult := h.execution()
	if execResult == nil {
		t.Logf("[PREFLIGHT-DEBUG] gr.Execute() 尚未返回（阻塞/仍在运行）")
	} else {
		t.Logf("[PREFLIGHT-DEBUG] execution state=%s err=%v", execResult.state, execResult.err)
	}
	t.Logf("[PREFLIGHT-TRACE] %s", h.obs.trace())
	for _, eventType := range []string{
		events.TypeActionExecutionRequested,
		events.TypeActionApproved,
		events.TypeActionStarted,
		events.TypeActionCompleted,
		events.TypeActionFailed,
		events.TypeCheckPerformed,
		events.TypeGateBypassedByOverride,
		events.TypeHumanInterventionRequested,
		events.TypeGoalSettlementRequested,
		events.TypeGoalCompleted,
		events.TypeGoalFailed,
	} {
		t.Logf("[PREFLIGHT-COUNT] %s=%d", eventType, h.obs.count(eventType))
	}
	if data, err := os.ReadFile(h.artifact); err == nil {
		t.Logf("[PREFLIGHT-ARTIFACT] path=%s size=%d content=%q", h.artifact, len(data), strings.TrimSpace(string(data)))
	} else {
		t.Logf("[PREFLIGHT-ARTIFACT] path=%s read_error=%v", h.artifact, err)
	}
}

func requireSingleEvent(t *testing.T, h *preflightHarness, eventType string) events.Event {
	t.Helper()
	got := h.obs.events(eventType)
	if len(got) != 1 {
		t.Errorf("%s 应恰好 1 条，实际 %d 条", eventType, len(got))
		return events.Event{}
	}
	return got[0]
}

func requireInternalState(t *testing.T, h *preflightHarness, want string) {
	t.Helper()
	state, err := h.store.LoadState(h.goalID)
	if err != nil {
		t.Errorf("读取终态快照失败: %v", err)
		return
	}
	if !strings.EqualFold(state.InternalState, want) {
		t.Errorf("终态快照 InternalState 应为 %s，实际 %q", want, state.InternalState)
	}
}

func requireWAL(t *testing.T, h *preflightHarness) {
	t.Helper()
	if err := h.store.VerifyWAL(h.goalID); err != nil {
		t.Errorf("WAL 校验失败: %v", err)
	}
	replayed, err := h.store.Replay(h.goalID, 0)
	if err != nil {
		t.Errorf("WAL 回放失败: %v", err)
	} else if len(replayed) == 0 {
		t.Error("WAL 不应为空")
	}
}

// TestPreflight_SwitchOff_GateSpecEmpty_Escalates：空 GateSpec 默认必须
// REJECT → ESCALATE → Failed + HumanInterventionRequested，且不得执行插件。
func TestPreflight_SwitchOff_GateSpecEmpty_Escalates(t *testing.T) {
	h := preflightHome(t, false)
	h.publishGoal("pre-flight: 验证空 GateSpec 的 ESCALATE 行为")
	h.waitFor(events.TypeHumanInterventionRequested, 4*time.Second)
	h.waitExecution(time.Second)
	h.logEvidence(t)

	requireSingleEvent(t, h, events.TypeHumanInterventionRequested)
	interventions := h.obs.events(events.TypeHumanInterventionRequested)
	if len(interventions) == 1 {
		payload := interventions[0].Payload
		if got := payload["goal_id"]; got != h.goalID {
			t.Errorf("HumanInterventionRequested.goal_id=%v，应为 %s", got, h.goalID)
		}
		if got, _ := payload["failed_action_id"].(string); got == "" {
			t.Error("HumanInterventionRequested.failed_action_id 不应为空")
		}
		if got := payload["reason"]; got != "check_rejected" {
			t.Errorf("HumanInterventionRequested.reason=%v，应为 check_rejected", got)
		}
		if got, ok := payload["new_session_attempts"]; !ok || fmt.Sprint(got) != "0" {
			t.Errorf("HumanInterventionRequested.new_session_attempts=%v (present=%v)，应为 0", got, ok)
		}
		if options, ok := payload["resume_options"].([]string); !ok || len(options) == 0 {
			t.Errorf("HumanInterventionRequested.resume_options 应为非空 []string，实际 %T %v", payload["resume_options"], payload["resume_options"])
		}
	}
	failed := requireSingleEvent(t, h, events.TypeGoalFailed)
	if failed.Source != "goalrunner" || failed.Payload["reason"] != "check_rejected" {
		t.Errorf("GoalFailed 应为 goalrunner/check_rejected，实际 source=%q payload=%v", failed.Source, failed.Payload)
	}
	if execResult := h.execution(); execResult == nil || execResult.state != scheduler.StatusFailed {
		t.Errorf("GoalRunner 终态应为 Failed，实际 %+v", execResult)
	}
	requireInternalState(t, h, "failed")
	if got := h.obs.count(events.TypeGoalCompleted); got != 0 {
		t.Errorf("GoalCompleted 不应出现，实际 %d", got)
	}
	if got := h.obs.count(events.TypeGateBypassedByOverride); got != 0 {
		t.Errorf("GateBypassedByOverride 不应出现，实际 %d", got)
	}
	check := requireSingleEvent(t, h, events.TypeCheckPerformed)
	if check.Payload["result"] != string(scheduler.CheckREJECT) {
		t.Errorf("CheckPerformed.result=%v，应为 REJECT", check.Payload["result"])
	}

	// 架构闸口：无论 Check 已判 REJECT，还是因独立时序缺陷尚未运行，
	// 未经 CheckPASS 都不得派发 Exec 或产生子进程副作用。
	for _, eventType := range []string{events.TypeActionExecutionRequested, events.TypeActionStarted, events.TypeActionCompleted} {
		if got := h.obs.count(eventType); got != 0 {
			t.Errorf("未经 CheckPASS，%s 应为 0 条，实际 %d——存在 Check→Exec 旁路", eventType, got)
		}
	}
	if _, err := os.Stat(h.artifact); err == nil {
		t.Errorf("未经 CheckPASS，插件仍产出文件 %s——存在真实执行旁路", h.artifact)
	} else if !os.IsNotExist(err) {
		t.Errorf("检查拒绝路径产物时发生非预期错误: %v", err)
	}
	requireWAL(t, h)
}

// TestPreflight_SwitchOn_GateSpecEmpty_Completed：显式开启 B-04 甲后，
// 断言 GoalCompleted + GateBypassedByOverride + §5.2 中不依赖 LLM 的条款。
func TestPreflight_SwitchOn_GateSpecEmpty_Completed(t *testing.T) {
	h := preflightHome(t, true)
	h.publishGoal("pre-flight: 验证开关开启的放行")
	h.waitFor(events.TypeGoalCompleted, 6*time.Second)
	h.waitExecution(time.Second)
	h.logEvidence(t)

	requireSingleEvent(t, h, events.TypeActionExecutionRequested) // §5.2 ②
	requireSingleEvent(t, h, events.TypeActionApproved)           // §5.2 ③
	requireSingleEvent(t, h, events.TypeActionStarted)            // §5.2 ④
	requireSingleEvent(t, h, events.TypeActionCompleted)
	completed := requireSingleEvent(t, h, events.TypeGoalCompleted) // §5.2 ⑤
	if completed.Source != "goalrunner" {
		t.Errorf("GoalCompleted 唯一发布者应为 goalrunner，实际 %q", completed.Source)
	}
	if got, _ := completed.Payload["artifact_path"].(string); got == "" {
		t.Error("GoalCompleted.artifact_path 不应为空")
	}
	requireSingleEvent(t, h, events.TypeGateBypassedByOverride)
	if got := h.obs.count(events.TypeHumanInterventionRequested); got != 0 {
		t.Errorf("开关开启时不应发 HumanInterventionRequested，实际 %d", got)
	}
	if got := h.obs.count(events.TypeGoalFailed); got != 0 {
		t.Errorf("开关开启时不应发 GoalFailed，实际 %d", got)
	}
	if execResult := h.execution(); execResult == nil || execResult.state != scheduler.StatusCompleted {
		t.Errorf("GoalRunner 终态应为 Completed，实际 %+v", execResult)
	}
	requireInternalState(t, h, "completed") // §5.2 ①
	if data, err := os.ReadFile(h.artifact); err != nil || strings.TrimSpace(string(data)) != "preflight-ok" {
		t.Errorf("物理产物应为非空 preflight-ok：path=%s content=%q err=%v", h.artifact, string(data), err)
	}
	requireWAL(t, h) // §5.2 ⑥（pre-flight 自检，不冒充真实点火证据）
}
