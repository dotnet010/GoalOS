package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/config"
	"github.com/goalos/goalos/internal/daemon"
	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/pkg/events"
)

func writeRestartYAML(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir restart YAML: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write restart YAML: %v", err)
	}
}

func assertReloadConfigEqualsRestart(t *testing.T, got, restart *config.Config) {
	t.Helper()
	gotSnapshot := got.Snapshot()
	restartSnapshot := restart.Snapshot()
	if !reflect.DeepEqual(gotSnapshot.Daemon, restartSnapshot.Daemon) {
		t.Errorf("daemon state differs from restart\n got: %#v\nwant: %#v", gotSnapshot.Daemon, restartSnapshot.Daemon)
	}
	if !reflect.DeepEqual(gotSnapshot.LLM, restartSnapshot.LLM) {
		t.Errorf("LLM state differs from restart\n got: %#v\nwant: %#v", gotSnapshot.LLM, restartSnapshot.LLM)
	}
	if !reflect.DeepEqual(gotSnapshot.MultiLLM, restartSnapshot.MultiLLM) {
		t.Errorf("MultiLLM state differs from restart\n got: %#v\nwant: %#v", gotSnapshot.MultiLLM, restartSnapshot.MultiLLM)
	}
	if !reflect.DeepEqual(gotSnapshot.Policy, restartSnapshot.Policy) {
		t.Errorf("policy state differs from restart\n got: %#v\nwant: %#v", gotSnapshot.Policy, restartSnapshot.Policy)
	}
	if !reflect.DeepEqual(gotSnapshot.Guard, restartSnapshot.Guard) {
		t.Errorf("guard state differs from restart\n got: %#v\nwant: %#v", gotSnapshot.Guard, restartSnapshot.Guard)
	}
	if !reflect.DeepEqual(gotSnapshot.Secrets, restartSnapshot.Secrets) {
		t.Errorf("secrets state differs from restart\n got: %#v\nwant: %#v", gotSnapshot.Secrets, restartSnapshot.Secrets)
	}
	if gotSnapshot.Persona != restartSnapshot.Persona {
		t.Errorf("persona = %q, restart = %q", gotSnapshot.Persona, restartSnapshot.Persona)
	}
}

func TestConfigReload_RestartEquivalentCombinations(t *testing.T) {
	clearReloadTestEnvironment(t)
	enabledProviders := "daemon:\n  autonomy_level: autonomous\npersona: warm\npolicy:\n  approval_timeout: 301\n  token_ttl: 901\n" +
		"multi_llm:\n  enabled: true\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: m1\n      tools: true\n"
	disabledProvidersWithRemovedKeys := "daemon:\n  autonomy_level: approve\npersona: warm\npolicy:\n  approval_timeout: 302\n" +
		"multi_llm:\n  enabled: false\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: m1\n      tools: true\n"
	tests := []struct {
		name          string
		oldYAML       string
		newYAML       string
		runtimeToggle *bool
	}{
		{
			name:    "autonomous enabled to approve disabled and removed keys use defaults",
			oldYAML: enabledProviders,
			newYAML: disabledProvidersWithRemovedKeys,
		},
		{
			name:    "approve disabled to autonomous enabled",
			oldYAML: disabledProvidersWithRemovedKeys,
			newYAML: enabledProviders,
		},
		{
			name:          "runtime MultiLLM toggle does not override YAML",
			oldYAML:       enabledProviders,
			newYAML:       enabledProviders,
			runtimeToggle: func() *bool { value := false; return &value }(),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearReloadTestEnvironment(t)
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			writeRestartYAML(t, path, tc.oldYAML)
			live, err := config.Load(path)
			if err != nil {
				t.Fatalf("load old YAML: %v", err)
			}
			if tc.runtimeToggle != nil {
				live.SetMultiLLMEnabled(*tc.runtimeToggle)
			}
			writeRestartYAML(t, path, tc.newYAML)
			restart, err := config.Load(path)
			if err != nil {
				t.Fatalf("load restart YAML: %v", err)
			}
			if err := live.Reload(path); err != nil {
				t.Fatalf("reload: %v", err)
			}
			assertReloadConfigEqualsRestart(t, live, restart)
		})
	}
}

func TestConfigReload_InvalidPortMatchesRestartRejection(t *testing.T) {
	clearReloadTestEnvironment(t)
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	writeRestartYAML(t, path, "policy:\n  approval_timeout: 301\n")
	live, err := config.Load(path)
	if err != nil {
		t.Fatalf("load valid YAML: %v", err)
	}
	before := live.Snapshot()
	writeRestartYAML(t, path, "daemon:\n  port: 70000\npolicy:\n  approval_timeout: 302\n")
	if _, err := config.Load(path); err == nil {
		t.Fatal("fresh restart accepted invalid port 70000")
	}
	if err := live.Reload(path); err == nil {
		t.Error("reload accepted invalid port 70000 by pinning it before validation; restart rejects it")
	}
	assertReloadConfigEqualsRestart(t, live, before)
}

func observeConfirmationForTest(t *testing.T, bus *eventbus.EventBus, engine *missionengine.Engine, goalID string) string {
	t.Helper()
	observed := make(chan string, 1)
	bus.Subscribe(events.TypeUserConfirmed, func(events.Event) error {
		observed <- events.TypeUserConfirmed
		return nil
	})
	bus.Subscribe(events.TypeUserRejected, func(events.Event) error {
		observed <- events.TypeUserRejected
		return nil
	})
	engine.Start()
	bus.Publish(events.Event{
		Type: events.TypePlanRequested, GoalID: goalID, Source: "restart-contract-test",
		Payload: map[string]interface{}{"goal_text": "local stub planning"},
	})
	select {
	case eventType := <-observed:
		return eventType
	case <-time.After(5 * time.Second):
		t.Fatal("no confirmation decision after local stub planning")
		return ""
	}
}

func TestReloadCoordinator_AutoConfirmDisableMatchesRestart(t *testing.T) {
	clearReloadTestEnvironment(t)
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	writeRestartYAML(t, path, "daemon:\n  autonomy_level: autonomous\n")
	live, err := config.Load(path)
	if err != nil {
		t.Fatalf("load autonomous YAML: %v", err)
	}
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	engine := missionengine.New(bus, missionengine.NewStubAgent())
	engine.SetAutoConfirm(live.Daemon.AutonomyLevel == "autonomous")
	reloader := newConfigReloadCoordinator(api, live, bus, engine, path)

	writeRestartYAML(t, path, "daemon:\n  autonomy_level: approve\n")
	restart, err := config.Load(path)
	if err != nil {
		t.Fatalf("load approve restart YAML: %v", err)
	}
	if _, _, err := reloader.Reload(); err != nil {
		t.Fatalf("approve reload: %v", err)
	}
	// Reload construction must never send a model request. Replace only the test
	// planning agent after capturing reload state; autoConfirm remains reload-owned.
	engine.SetAgents(missionengine.NewStubAgent(), nil)
	got := observeConfirmationForTest(t, bus, engine, "reload-auto-confirm-off")

	restartBus := eventbus.New()
	defer restartBus.Shutdown()
	restartEngine := missionengine.New(restartBus, missionengine.NewStubAgent())
	restartEngine.SetAutoConfirm(restart.Daemon.AutonomyLevel == "autonomous")
	want := observeConfirmationForTest(t, restartBus, restartEngine, "restart-auto-confirm-off")
	if want != events.TypeUserRejected {
		t.Fatalf("restart oracle emitted %s, want UserRejected", want)
	}
	if got != want {
		t.Errorf("reload confirmation = %s, restart = %s; autonomous-to-approve did not take effect", got, want)
	}
}

func TestBuildReloadAgents_DefaultMatchesStartup(t *testing.T) {
	clearReloadTestEnvironment(t)
	bus := eventbus.New()
	defer bus.Shutdown()
	primary, _ := buildReloadAgents(config.Default(), bus)
	if _, ok := primary.(*missionengine.StubAgent); !ok {
		t.Errorf("default reload primary = %T, fresh startup uses *missionengine.StubAgent", primary)
	}
}

func TestReloadCoordinator_FailedReloadPreservesRuntimeState(t *testing.T) {
	clearReloadTestEnvironment(t)
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	writeRestartYAML(t, path, "daemon:\n  autonomy_level: autonomous\npersona: warm\npolicy:\n  approval_timeout: 301\n")
	live, err := config.Load(path)
	if err != nil {
		t.Fatalf("load old YAML: %v", err)
	}
	bus := eventbus.New()
	defer bus.Shutdown()
	primary := missionengine.NewStubAgent()
	fallback := missionengine.NewStubAgent()
	engine := missionengine.New(bus, primary)
	engine.SetAgents(primary, fallback)
	engine.SetAutoConfirm(true)
	reloader := newConfigReloadCoordinator(daemon.NewHandler(), live, bus, engine, path)
	before := live.Snapshot()

	writeRestartYAML(t, path, "daemon:\n  autonomy_level: approve\npersona: minimal\npolicy:\n  approval_timeout: -5\n")
	if _, _, err := reloader.Reload(); err == nil {
		t.Fatal("invalid reload succeeded")
	}
	assertReloadConfigEqualsRestart(t, live, before)
	gotPrimary, gotFallback := engine.AgentSnapshot()
	if gotPrimary != primary || gotFallback != fallback {
		t.Errorf("failed reload changed agents: got (%T, %T), want original pair", gotPrimary, gotFallback)
	}
	if got := observeConfirmationForTest(t, bus, engine, "failed-reload-preserves-auto-confirm"); got != events.TypeUserConfirmed {
		t.Errorf("failed reload changed autoConfirm: event = %s, want UserConfirmed", got)
	}
}

type restartAgentDescriptor struct {
	Kind        string
	Model       string
	BaseURL     string
	APIKey      string
	MaxTokens   int
	PlanTimeout time.Duration
}

func (d restartAgentDescriptor) redacted() string {
	return fmt.Sprintf("kind=%s model=%q baseURL=%q maxTokens=%d planTimeout=%s apiKeyPresent=%t",
		d.Kind, d.Model, d.BaseURL, d.MaxTokens, d.PlanTimeout, d.APIKey != "")
}

func describeAgentForTest(t *testing.T, agent missionengine.Agent) restartAgentDescriptor {
	t.Helper()
	if agent == nil {
		return restartAgentDescriptor{Kind: "nil"}
	}
	if _, ok := agent.(*missionengine.StubAgent); ok {
		return restartAgentDescriptor{Kind: "stub"}
	}
	if _, ok := agent.(*missionengine.GoalAgent); !ok {
		t.Fatalf("unsupported agent type for restart descriptor: %T", agent)
	}
	goal := reflect.ValueOf(agent).Elem()
	client := goal.FieldByName("llm").Elem()
	descriptor := restartAgentDescriptor{
		Kind:        client.Type().String(),
		PlanTimeout: time.Duration(goal.FieldByName("planTimeout").Int()),
	}
	if client.Kind() != reflect.Ptr || client.IsNil() {
		t.Fatalf("GoalAgent has invalid LLM client: %s", client.Kind())
	}
	client = client.Elem()
	for name, target := range map[string]*string{"model": &descriptor.Model, "baseURL": &descriptor.BaseURL, "apiKey": &descriptor.APIKey} {
		field := client.FieldByName(name)
		if field.IsValid() {
			*target = field.String()
		}
	}
	if field := client.FieldByName("maxTokens"); field.IsValid() {
		descriptor.MaxTokens = int(field.Int())
	}
	return descriptor
}

func autoConfirmForTest(t *testing.T, engine *missionengine.Engine) bool {
	t.Helper()
	return reflect.ValueOf(engine).Elem().FieldByName("autoConfirm").Bool()
}

func assertAgentDescriptor(t *testing.T, label string, got, want restartAgentDescriptor) {
	t.Helper()
	if got != want {
		t.Errorf("%s differs from fresh restart\n got: %s\nwant: %s", label, got.redacted(), want.redacted())
	}
}

func TestReloadCoordinator_RuntimeStateMatchesRestartCombinations(t *testing.T) {
	clearReloadTestEnvironment(t)
	cloudKind := "*missionengine.CloudLLMClient"
	disabledWithFallback := "daemon:\n  autonomy_level: approve\npolicy:\n  approval_timeout: 302\n" +
		"multi_llm:\n  enabled: false\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: new-secondary\n      base_url: https://example.com/secondary\n      api_key: fixture-secondary\n      max_tokens: 2222\n      tools: true\n"
	enabledCloud := "daemon:\n  autonomy_level: autonomous\n" +
		"llm:\n  provider: anthropic\n  model: new-primary\n  base_url: https://example.com/primary\n  api_key: fixture-primary\n  max_tokens: 3333\n  plan_timeout: 42s\n  tools: true\n" +
		"multi_llm:\n  enabled: true\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: enabled-secondary\n      base_url: https://example.com/enabled-secondary\n      api_key: fixture-enabled-secondary\n      max_tokens: 4444\n      tools: true\n"
	enabledDefaultPrimary := "multi_llm:\n  enabled: true\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: yaml-secondary\n      base_url: https://example.com/yaml-secondary\n      api_key: fixture-yaml-secondary\n      max_tokens: 5555\n      tools: true\n"
	tests := []struct {
		name           string
		oldYAML        string
		newYAML        string
		runtimeDisable bool
		wantPrimary    restartAgentDescriptor
		wantFallback   restartAgentDescriptor
		wantAuto       bool
	}{
		{
			name:        "cloud autonomous to default approve disabled uses new fallback parameters",
			oldYAML:     "daemon:\n  autonomy_level: autonomous\nllm:\n  model: old-primary\n  base_url: https://example.com/old-primary\n  api_key: fixture-old-primary\n  tools: true\n",
			newYAML:     disabledWithFallback,
			wantPrimary: restartAgentDescriptor{Kind: "stub"},
			wantFallback: restartAgentDescriptor{Kind: cloudKind, Model: "new-secondary", BaseURL: "https://example.com/secondary",
				APIKey: "fixture-secondary", MaxTokens: 2222},
			wantAuto: false,
		},
		{
			name:    "default approve to cloud autonomous enabled",
			oldYAML: "daemon:\n  autonomy_level: approve\n",
			newYAML: enabledCloud,
			wantPrimary: restartAgentDescriptor{Kind: cloudKind, Model: "new-primary", BaseURL: "https://example.com/primary",
				APIKey: "fixture-primary", MaxTokens: 3333, PlanTimeout: 42 * time.Second},
			wantFallback: restartAgentDescriptor{Kind: cloudKind, Model: "enabled-secondary", BaseURL: "https://example.com/enabled-secondary",
				APIKey: "fixture-enabled-secondary", MaxTokens: 4444},
			wantAuto: true,
		},
		{
			name:        "omitted autonomy and providers return to restart defaults",
			oldYAML:     "daemon:\n  autonomy_level: autonomous\n" + enabledDefaultPrimary,
			newYAML:     "policy:\n  approval_timeout: 303\n",
			wantPrimary: restartAgentDescriptor{Kind: "stub"}, wantFallback: restartAgentDescriptor{Kind: "nil"}, wantAuto: false,
		},
		{
			name:           "runtime MultiLLM disable is overwritten by YAML restart state",
			oldYAML:        enabledDefaultPrimary,
			newYAML:        enabledDefaultPrimary,
			runtimeDisable: true,
			wantPrimary:    restartAgentDescriptor{Kind: "stub"},
			wantFallback: restartAgentDescriptor{Kind: cloudKind, Model: "yaml-secondary", BaseURL: "https://example.com/yaml-secondary",
				APIKey: "fixture-yaml-secondary", MaxTokens: 5555},
			wantAuto: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearReloadTestEnvironment(t)
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			writeRestartYAML(t, path, tc.oldYAML)
			live, err := config.Load(path)
			if err != nil {
				t.Fatalf("load old YAML: %v", err)
			}
			if tc.runtimeDisable {
				live.SetMultiLLMEnabled(false)
			}
			api := daemon.NewHandler()
			bus := eventbus.New()
			defer bus.Shutdown()
			engine := missionengine.New(bus, missionengine.NewStubAgent())
			engine.SetAutoConfirm(live.Daemon.AutonomyLevel == "autonomous")
			reloader := newConfigReloadCoordinator(api, live, bus, engine, path)
			beforeGeneration := configGenerationForTest(t, api)
			var reloadEvents []events.Event
			bus.Subscribe(events.TypeConfigReloaded, func(evt events.Event) error {
				reloadEvents = append(reloadEvents, evt)
				return nil
			})

			writeRestartYAML(t, path, tc.newYAML)
			restart, err := config.Load(path)
			if err != nil {
				t.Fatalf("load restart YAML: %v", err)
			}
			if _, generation, err := reloader.Reload(); err != nil {
				t.Fatalf("reload: %v", err)
			} else if generation != beforeGeneration+1 {
				t.Errorf("generation = %d, want %d", generation, beforeGeneration+1)
			}
			assertReloadConfigEqualsRestart(t, live, restart)
			primary, fallback := engine.AgentSnapshot()
			assertAgentDescriptor(t, "primary", describeAgentForTest(t, primary), tc.wantPrimary)
			assertAgentDescriptor(t, "fallback", describeAgentForTest(t, fallback), tc.wantFallback)
			if got := autoConfirmForTest(t, engine); got != tc.wantAuto {
				t.Errorf("autoConfirm = %t, restart = %t", got, tc.wantAuto)
			}
			if len(reloadEvents) != 1 {
				t.Fatalf("ConfigReloaded events = %d, want 1", len(reloadEvents))
			}
			payload := reloadEvents[0].Payload
			if payload["autonomy_level"] != restart.Daemon.AutonomyLevel {
				t.Errorf("event autonomy = %v, restart = %q", payload["autonomy_level"], restart.Daemon.AutonomyLevel)
			}
			if payload["approval_timeout_seconds"] != float64(restart.Policy.ApprovalTimeout) {
				t.Errorf("event approval timeout = %v, restart = %d", payload["approval_timeout_seconds"], restart.Policy.ApprovalTimeout)
			}
			if payload["token_ttl_seconds"] != float64(restart.Policy.TokenTTL) {
				t.Errorf("event token TTL = %v, restart = %d", payload["token_ttl_seconds"], restart.Policy.TokenTTL)
			}
		})
	}
}

func TestReloadCoordinator_InvalidCandidatesPreserveEntireRuntimeState(t *testing.T) {
	clearReloadTestEnvironment(t)
	oldYAML := "daemon:\n  autonomy_level: autonomous\npersona: warm\n" +
		"llm:\n  model: old-primary\n  base_url: https://example.com/old-primary\n  api_key: fixture-old-primary\n  tools: true\n" +
		"policy:\n  approval_timeout: 301\n  token_ttl: 901\n"
	tests := []struct {
		name    string
		newYAML string
	}{
		{name: "negative approval timeout", newYAML: "daemon:\n  autonomy_level: approve\npolicy:\n  approval_timeout: -5\n"},
		{name: "invalid port", newYAML: "daemon:\n  port: 70000\npolicy:\n  approval_timeout: 302\n"},
		{name: "real provider without tools", newYAML: "llm:\n  model: new-primary\n  base_url: https://example.com/new-primary\n  api_key: fixture-new-primary\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearReloadTestEnvironment(t)
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			writeRestartYAML(t, path, oldYAML)
			live, err := config.Load(path)
			if err != nil {
				t.Fatalf("load old YAML: %v", err)
			}
			api := daemon.NewHandler()
			bus := eventbus.New()
			defer bus.Shutdown()
			engine := missionengine.New(bus, missionengine.NewStubAgent())
			initialPrimary, initialFallback := buildReloadAgents(live, bus)
			engine.SetAgents(initialPrimary, initialFallback)
			engine.SetAutoConfirm(true)
			reloader := newConfigReloadCoordinator(api, live, bus, engine, path)
			beforeConfig := live.Snapshot()
			beforePrimary, beforeFallback := engine.AgentSnapshot()
			beforePrimaryDescriptor := describeAgentForTest(t, beforePrimary)
			beforeFallbackDescriptor := describeAgentForTest(t, beforeFallback)
			beforeGeneration := configGenerationForTest(t, api)
			eventCount := 0
			bus.Subscribe(events.TypeConfigReloaded, func(events.Event) error { eventCount++; return nil })

			writeRestartYAML(t, path, tc.newYAML)
			if _, err := config.Load(path); err == nil {
				t.Fatal("restart oracle accepted invalid candidate")
			}
			if _, _, err := reloader.Reload(); err == nil {
				t.Error("reload accepted candidate that fresh restart rejects")
			}
			assertReloadConfigEqualsRestart(t, live, beforeConfig)
			primary, fallback := engine.AgentSnapshot()
			assertAgentDescriptor(t, "primary after failed reload", describeAgentForTest(t, primary), beforePrimaryDescriptor)
			assertAgentDescriptor(t, "fallback after failed reload", describeAgentForTest(t, fallback), beforeFallbackDescriptor)
			if got := autoConfirmForTest(t, engine); !got {
				t.Error("failed reload turned autoConfirm off")
			}
			if got := configGenerationForTest(t, api); got != beforeGeneration {
				t.Errorf("generation after failed reload = %d, want %d", got, beforeGeneration)
			}
			if eventCount != 0 {
				t.Errorf("ConfigReloaded events after failed reload = %d, want 0", eventCount)
			}
		})
	}
}
