package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/config"
	"github.com/goalos/goalos/internal/daemon"
	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/pkg/events"
)

type allowedForProviderFixture struct {
	name       string
	model      string
	baseURL    string
	allowedFor []string // nil=省略键；非 nil 空切片=显式空列表。
}

func allowedForProvider(name string, allowedFor ...string) allowedForProviderFixture {
	return allowedForProviderFixture{
		name: name, model: "model-" + name,
		baseURL: "https://example.com/" + name, allowedFor: allowedFor,
	}
}

func renderAllowedForReloadYAML(providers []allowedForProviderFixture, approvalTimeout int) string {
	var b strings.Builder
	b.WriteString("multi_llm:\n  enabled: true\n  providers:")
	if len(providers) == 0 {
		b.WriteString(" []\n")
	} else {
		b.WriteByte('\n')
	}
	for _, p := range providers {
		fmt.Fprintf(&b, "    - name: %s\n      model: %s\n      base_url: %s\n      tools: true\n", p.name, p.model, p.baseURL)
		if p.allowedFor != nil {
			if len(p.allowedFor) == 0 {
				b.WriteString("      allowed_for: []\n")
			} else {
				fmt.Fprintf(&b, "      allowed_for: [%s]\n", strings.Join(p.allowedFor, ", "))
			}
		}
	}
	fmt.Fprintf(&b, "policy:\n  approval_timeout: %d\n", approvalTimeout)
	return b.String()
}

func TestConfigReload_AllowedForMixedEditsRejected(t *testing.T) {
	tests := []struct {
		name string
		old  []allowedForProviderFixture
		new  []allowedForProviderFixture
	}{
		{
			name: "add provider while editing survivor",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R0")},
			new:  []allowedForProviderFixture{allowedForProvider("p0", "R5"), allowedForProvider("p1", "R0"), allowedForProvider("p2", "R0")},
		},
		{
			name: "remove provider while editing survivor",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R0")},
			new:  []allowedForProviderFixture{allowedForProvider("p0", "R1")},
		},
		{
			name: "remove head and edit shifted survivor",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1"), allowedForProvider("p2", "R2")},
			new:  []allowedForProviderFixture{allowedForProvider("p1", "R0"), allowedForProvider("p2", "R2")},
		},
		{
			name: "equal count replacement cannot launder survivor edit by position",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
			new:  []allowedForProviderFixture{allowedForProvider("p1", "R0"), allowedForProvider("p2", "R1")},
		},
		{
			name: "reorder with edits is not a pure reorder",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
			new:  []allowedForProviderFixture{allowedForProvider("p1", "R0"), allowedForProvider("p0", "R1")},
		},
		{
			name: "duplicate names do not overwrite comparison state",
			old:  []allowedForProviderFixture{allowedForProvider("dup", "R0"), allowedForProvider("dup", "R1")},
			new:  []allowedForProviderFixture{allowedForProvider("dup", "R5"), allowedForProvider("dup", "R1"), allowedForProvider("p2", "R0")},
		},
		{
			name: "hot model edit cannot launder allowed_for edit",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
			new: []allowedForProviderFixture{
				{name: "p0", model: "model-p0-v2", baseURL: "https://example.com/p0", allowedFor: []string{"R5"}},
				allowedForProvider("p1", "R1"), allowedForProvider("p2", "R2"),
			},
		},
		{
			name: "hot base URL edit cannot launder allowed_for edit",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
			new: []allowedForProviderFixture{
				{name: "p0", model: "model-p0", baseURL: "https://example.com/p0-v2", allowedFor: []string{"R5"}},
				allowedForProvider("p1", "R1"), allowedForProvider("p2", "R2"),
			},
		},
		{
			name: "clear survivor allowed_for during addition",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R0")},
			new: []allowedForProviderFixture{
				{name: "p0", model: "model-p0", baseURL: "https://example.com/p0"},
				allowedForProvider("p1", "R0"), allowedForProvider("p2", "R0"),
			},
		},
		{
			name: "narrow survivor allowed_for during addition",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0", "R1"), allowedForProvider("p1", "R0")},
			new:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R0"), allowedForProvider("p2", "R2")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearReloadTestEnvironment(t)
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			writeRestartYAML(t, path, renderAllowedForReloadYAML(tc.old, 301))
			live, err := config.Load(path)
			if err != nil {
				t.Fatalf("load old YAML: %v", err)
			}
			candidatePath := filepath.Join(t.TempDir(), "candidate.yaml")
			writeRestartYAML(t, candidatePath, renderAllowedForReloadYAML(tc.new, 302))
			if _, err := config.Load(candidatePath); err != nil {
				t.Fatalf("candidate must be valid on fresh restart: %v", err)
			}
			before := live.Snapshot()
			writeRestartYAML(t, path, renderAllowedForReloadYAML(tc.new, 302))
			err = live.Reload(path)
			if err == nil {
				t.Fatal("mixed allowed_for edit silently reloaded")
			}
			if !strings.Contains(err.Error(), "当前不支持热重载") || !strings.Contains(err.Error(), "multi_llm.providers.allowed_for") {
				t.Errorf("error does not identify non-hot allowed_for: %q", err)
			}
			assertReloadConfigEqualsRestart(t, live, before)
			if got := live.Snapshot().Policy.ApprovalTimeout; got != 301 {
				t.Errorf("hot field piggybacked rejected edit: approval_timeout=%d, want 301", got)
			}
		})
	}
}

func TestConfigReload_PureProviderChangesRemainSupported(t *testing.T) {
	emptyAllowedFor := allowedForProvider("p0")
	emptyAllowedFor.allowedFor = []string{}
	tests := []struct {
		name string
		old  []allowedForProviderFixture
		new  []allowedForProviderFixture
	}{
		{
			name: "pure addition may carry its own allowed_for",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
			new:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1"), allowedForProvider("p2", "R5")},
		},
		{
			name: "zero to two providers",
			old:  []allowedForProviderFixture{},
			new:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
		},
		{
			name: "pure removal with index shift",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1"), allowedForProvider("p2", "R2")},
			new:  []allowedForProviderFixture{allowedForProvider("p1", "R1"), allowedForProvider("p2", "R2")},
		},
		{
			name: "pure reorder",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
			new:  []allowedForProviderFixture{allowedForProvider("p1", "R1"), allowedForProvider("p0", "R0")},
		},
		{
			name: "pure removal to zero",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R1")},
			new:  []allowedForProviderFixture{},
		},
		{
			name: "hot model and base URL edits retain allowed_for",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R1"), allowedForProvider("p1", "R0")},
			new: []allowedForProviderFixture{
				{name: "p0", model: "model-p0-v2", baseURL: "https://example.com/p0-v2", allowedFor: []string{"R1"}},
				allowedForProvider("p1", "R0"),
			},
		},
		{
			name: "hot model edit during pure addition",
			old:  []allowedForProviderFixture{allowedForProvider("p0", "R1"), allowedForProvider("p1", "R0")},
			new: []allowedForProviderFixture{
				{name: "p0", model: "model-p0-v2", baseURL: "https://example.com/p0", allowedFor: []string{"R1"}},
				allowedForProvider("p1", "R0"), allowedForProvider("p2", "R2"),
			},
		},
		{
			name: "omitted and explicit empty allowed_for are equivalent",
			old:  []allowedForProviderFixture{allowedForProvider("p0"), allowedForProvider("p1", "R0")},
			new:  []allowedForProviderFixture{emptyAllowedFor, allowedForProvider("p1", "R0"), allowedForProvider("p2", "R2")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearReloadTestEnvironment(t)
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			writeRestartYAML(t, path, renderAllowedForReloadYAML(tc.old, 301))
			live, err := config.Load(path)
			if err != nil {
				t.Fatalf("load old YAML: %v", err)
			}
			candidatePath := filepath.Join(t.TempDir(), "candidate.yaml")
			writeRestartYAML(t, candidatePath, renderAllowedForReloadYAML(tc.new, 302))
			restart, err := config.Load(candidatePath)
			if err != nil {
				t.Fatalf("load restart oracle: %v", err)
			}
			writeRestartYAML(t, path, renderAllowedForReloadYAML(tc.new, 302))
			if err := live.Reload(path); err != nil {
				t.Fatalf("supported provider change was rejected: %v", err)
			}
			assertReloadConfigEqualsRestart(t, live, restart)
		})
	}
}

func TestConfigReload_AllowedForMixedEditEntryPointsReject(t *testing.T) {
	oldProviders := []allowedForProviderFixture{allowedForProvider("p0", "R0"), allowedForProvider("p1", "R0")}
	newProviders := []allowedForProviderFixture{allowedForProvider("p0", "R5"), allowedForProvider("p1", "R0"), allowedForProvider("p2", "R0")}
	for _, entryPoint := range []string{"http", "sighup"} {
		t.Run(entryPoint, func(t *testing.T) {
			clearReloadTestEnvironment(t)
			home := t.TempDir()
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			writeRestartYAML(t, path, renderAllowedForReloadYAML(oldProviders, 301))
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatalf("load old YAML: %v", err)
			}
			candidatePath := filepath.Join(t.TempDir(), "candidate.yaml")
			writeRestartYAML(t, candidatePath, renderAllowedForReloadYAML(newProviders, 302))
			if _, err := config.Load(candidatePath); err != nil {
				t.Fatalf("candidate must be valid on fresh restart: %v", err)
			}

			api := daemon.NewHandler()
			bus := eventbus.New()
			defer bus.Shutdown()
			engine := missionengine.New(bus, missionengine.NewStubAgent())
			primary, fallback := buildReloadAgents(cfg, bus)
			engine.SetAgents(primary, fallback)
			reloader := newConfigReloadCoordinator(api, cfg, bus, engine, path)
			mux := buildHTTPMux(api, daemon.NewSSEManager(), cfg, bus, engine, home, reloader)
			before := cfg.Snapshot()
			beforeGeneration := configGenerationForTest(t, api)
			beforePrimary, beforeFallback := engine.AgentSnapshot()
			beforeAuto := autoConfirmForTest(t, engine)
			eventCount := 0
			bus.Subscribe(events.TypeConfigReloaded, func(events.Event) error {
				eventCount++
				return nil
			})
			writeRestartYAML(t, path, renderAllowedForReloadYAML(newProviders, 302))

			switch entryPoint {
			case "http":
				recorder := httptest.NewRecorder()
				mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/system/reload", nil))
				if recorder.Code != http.StatusInternalServerError {
					t.Errorf("HTTP status=%d, want 500; body=%q", recorder.Code, recorder.Body.String())
				}
				body := recorder.Body.String()
				if !strings.Contains(body, "当前不支持热重载") || !strings.Contains(body, "multi_llm.providers.allowed_for") {
					t.Errorf("HTTP error does not identify allowed_for: %q", body)
				}
				if got := recorder.Header().Get("X-GoalOS-Config-Version"); got != "" {
					t.Errorf("rejected HTTP reload emitted generation header %q", got)
				}
			case "sighup":
				snapshot, err := reloadFromSIGHUP(reloader)
				if err == nil || snapshot != nil {
					t.Fatalf("SIGHUP mixed edit returned snapshot=%v err=%v, want nil and rejection", snapshot, err)
				}
				if !strings.Contains(err.Error(), "当前不支持热重载") || !strings.Contains(err.Error(), "multi_llm.providers.allowed_for") {
					t.Errorf("SIGHUP error does not identify allowed_for: %q", err)
				}
			}

			assertReloadConfigEqualsRestart(t, cfg, before)
			gotPrimary, gotFallback := engine.AgentSnapshot()
			if gotPrimary != beforePrimary || gotFallback != beforeFallback {
				t.Error("rejected mixed edit replaced live agents")
			}
			if got := autoConfirmForTest(t, engine); got != beforeAuto {
				t.Errorf("rejected mixed edit changed autoConfirm from %t to %t", beforeAuto, got)
			}
			if got := configGenerationForTest(t, api); got != beforeGeneration {
				t.Errorf("generation=%d, want unchanged %d", got, beforeGeneration)
			}
			if eventCount != 0 {
				t.Errorf("ConfigReloaded events=%d, want 0", eventCount)
			}
		})
	}
}
