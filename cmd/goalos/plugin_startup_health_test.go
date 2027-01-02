package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goalos/goalos/internal/pluginrunner"
)

// Test Pyramid: layer=unit (第1层), lane=routine. Loopback httptest only.
func TestPluginStartupHealthTimeoutHint(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "pid": 42, "uptime": "1s"})
	})
	statuses := []pluginrunner.PluginStartupStatus{{
		Name: "probe_plugin", Available: false, TimedOut: true, Reason: pluginrunner.PluginStartupTimeoutHint,
	}}
	handler := withPluginStartupHealth(next, func() []pluginrunner.PluginStartupStatus { return statuses })
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", rec.Code)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health response is not JSON: %v", err)
	}
	if body["status"] != "ok" || body["pid"] != float64(42) || body["uptime"] != "1s" {
		t.Fatalf("base health fields changed: %+v", body)
	}
	if body["plugin_startup_hint"] != pluginrunner.PluginStartupTimeoutHint {
		t.Fatalf("health hint = %q, want exact Kylin hint", body["plugin_startup_hint"])
	}
	if _, ok := body["plugin_startup"].([]interface{}); !ok {
		t.Fatalf("health plugin_startup = %#v, want status array", body["plugin_startup"])
	}
}

func TestPluginStartupHealthWithoutTimeoutDelegates(t *testing.T) {
	const raw = "{\"status\":\"ok\",\"pid\":7,\"uptime\":\"2s\"}\n"
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Health-Test", "preserved")
		_, _ = w.Write([]byte(raw))
	})
	handler := withPluginStartupHealth(next, func() []pluginrunner.PluginStartupStatus {
		return []pluginrunner.PluginStartupStatus{{Name: "probe_plugin", Available: true}}
	})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Body.String() != raw || rec.Header().Get("X-Health-Test") != "preserved" {
		t.Fatalf("non-timeout health was not delegated unchanged: body=%q headers=%v", rec.Body.String(), rec.Header())
	}
}
