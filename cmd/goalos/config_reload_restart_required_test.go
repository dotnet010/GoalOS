package main

import (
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

func TestConfigReload_RestartRequiredFieldsAreRejected(t *testing.T) {
	clearReloadTestEnvironment(t)
	validWorkload := func(hash string) string {
		return "daemon:\n  trusted_workloads:\n    - publisher_key: " + strings.Repeat(hash, 64) + "\n      artifact_hash: " + strings.Repeat(hash, 64) + "\n"
	}
	tests := []struct {
		name    string
		oldYAML string
		newYAML string
		field   string
	}{
		{name: "listener port", oldYAML: "policy:\n  approval_timeout: 301\n", newYAML: "daemon:\n  port: 18929\npolicy:\n  approval_timeout: 302\n", field: "daemon.port"},
		{name: "startup persona renderer", oldYAML: "persona: warm\n", newYAML: "persona: minimal\n", field: "persona"},
		{name: "bound socket path", oldYAML: "daemon:\n  socket_path: ~/.goalos/run/a.sock\n", newYAML: "daemon:\n  socket_path: ~/.goalos/run/b.sock\n", field: "daemon.socket_path"},
		{name: "startup LAN trust", oldYAML: "daemon:\n  trust_lan: false\n", newYAML: "daemon:\n  trust_lan: true\n", field: "daemon.trust_lan"},
		{name: "startup trusted workloads", oldYAML: validWorkload("a"), newYAML: validWorkload("b"), field: "daemon.trusted_workloads"},
		{name: "startup primary zone policy", oldYAML: "llm:\n  force_public_zone: false\n", newYAML: "llm:\n  force_public_zone: true\n", field: "llm.force_public_zone"},
		{name: "startup guard budget", oldYAML: "guard:\n  scan_budget_bytes_per_session: 1\n", newYAML: "guard:\n  scan_budget_bytes_per_session: 2\n", field: "guard.scan_budget_bytes_per_session"},
		{name: "startup secrets path", oldYAML: "secrets:\n  key_path: ~/.goalos/a.key\n", newYAML: "secrets:\n  key_path: ~/.goalos/b.key\n", field: "secrets.key_path"},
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
			before := live.Snapshot()
			writeRestartYAML(t, path, tc.newYAML)
			err = live.Reload(path)
			if err == nil {
				t.Fatalf("reload silently succeeded with restart-required field %s", tc.field)
			}
			wantText := "需重启"
			if tc.field == "persona" || tc.field == "llm.force_public_zone" || tc.field == "guard.scan_budget_bytes_per_session" {
				wantText = "当前不支持热重载"
			}
			if !strings.Contains(err.Error(), wantText) || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error %q does not identify %s field %s", err, wantText, tc.field)
			}
			assertReloadConfigEqualsRestart(t, live, before)
		})
	}
}

func TestHTTPConfigReload_PortChangeIsNotSilentSuccess(t *testing.T) {
	clearReloadTestEnvironment(t)
	home := t.TempDir()
	path := writeReloadTestConfig(t, home, 301)
	cfg := config.Default()
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	engine := missionengine.New(bus, missionengine.NewStubAgent())
	reloader := newConfigReloadCoordinator(api, cfg, bus, engine, path)
	mux := buildHTTPMux(api, daemon.NewSSEManager(), cfg, bus, engine, home, reloader)
	beforeGeneration := configGenerationForTest(t, api)
	eventCount := 0
	bus.Subscribe(events.TypeConfigReloaded, func(events.Event) error {
		eventCount++
		return nil
	})
	writeRestartYAML(t, path, "daemon:\n  port: 18929\npolicy:\n  approval_timeout: 302\n")
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/system/reload", nil))
	if recorder.Code == http.StatusOK {
		t.Fatal("HTTP port-changing reload returned silent success")
	}
	if recorder.Code != http.StatusInternalServerError {
		t.Errorf("HTTP status = %d, want 500 for rejected restart-required reload", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "需重启") || !strings.Contains(body, "daemon.port") {
		t.Errorf("HTTP error does not identify restart-required daemon.port: %q", body)
	}
	if got := cfg.Snapshot().Daemon.Port; got != 18920 {
		t.Errorf("live port = %d, want unchanged 18920", got)
	}
	if got := configGenerationForTest(t, api); got != beforeGeneration {
		t.Errorf("generation = %d, want unchanged %d", got, beforeGeneration)
	}
	if eventCount != 0 {
		t.Errorf("ConfigReloaded events = %d, want 0", eventCount)
	}
}
