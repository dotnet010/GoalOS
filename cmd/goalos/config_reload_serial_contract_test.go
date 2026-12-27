package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/config"
	"github.com/goalos/goalos/internal/daemon"
	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/pkg/events"
)

func clearReloadTestEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"GOALOS_PORT", "GOALOS_AUTONOMY", "GOALOS_PERSONA",
		"GOALOS_LLM_PROVIDER", "GOALOS_LLM_MODEL", "GOALOS_LLM_BASE_URL",
		"GOALOS_LLM_API_KEY", "GOALOS_LLM_TEMPERATURE",
		"OLLAMA_MODEL", "OLLAMA_BASE_URL", "ANTHROPIC_API_KEY",
	} {
		t.Setenv(key, "")
	}
}

func writeReloadTestConfig(t *testing.T, home string, approvalTimeout int) string {
	t.Helper()
	dir := filepath.Join(home, ".goalos", "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	path := filepath.Join(dir, "daemon.yaml")
	body := fmt.Sprintf("policy:\n  approval_timeout: %d\n", approvalTimeout)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func configGenerationForTest(t *testing.T, api *daemon.Handler) int64 {
	t.Helper()
	w := httptest.NewRecorder()
	api.HandleSystemStatus(w, httptest.NewRequest(http.MethodGet, "/api/system/status", nil))
	value, err := strconv.ParseInt(w.Header().Get("X-GoalOS-Config-Version"), 10, 64)
	if err != nil {
		return -1
	}
	return value
}

type reloadEventObservation struct {
	generation      int64
	approvalTimeout float64
}

// TestHTTPConfigReload_ConcurrentIncrementBeforeEventAndSerializes proves the
// public reload path is one serial transaction, with generation incremented
// before each ConfigReloaded event. The original RED revision used only
// origin/main production seams; this revision adds deterministic coordinator
// hooks at the turn wait and actual Publish boundaries.
func TestHTTPConfigReload_ConcurrentIncrementBeforeEventAndSerializes(t *testing.T) {
	clearReloadTestEnvironment(t)
	home := t.TempDir()
	writeReloadTestConfig(t, home, 301)
	cfg := config.Default()
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	missionEng := missionengine.New(bus, missionengine.NewStubAgent())
	reloader := newConfigReloadCoordinator(api, cfg, bus, missionEng, home+"/.goalos/config/daemon.yaml")
	mux := buildHTTPMux(api, daemon.NewSSEManager(), cfg, bus, missionEng, home, reloader)
	before := configGenerationForTest(t, api)

	secondAttempted := make(chan struct{})
	secondAtPublish := make(chan struct{})
	var attemptID, publishID atomic.Int64
	reloader.beforeWait = func() {
		if attemptID.Add(1) == 2 {
			close(secondAttempted)
		}
	}
	reloader.beforePublish = func() {
		if publishID.Add(1) == 2 {
			close(secondAtPublish)
		}
	}

	firstEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	defer release()

	var eventID atomic.Int64
	observations := make(chan reloadEventObservation, 2)
	bus.Subscribe(events.TypeConfigReloaded, func(evt events.Event) error {
		id := eventID.Add(1)
		observations <- reloadEventObservation{
			generation:      configGenerationForTest(t, api),
			approvalTimeout: evt.Payload["approval_timeout_seconds"].(float64),
		}
		if id == 1 {
			close(firstEntered)
			<-releaseFirst
		} else if id == 2 {
			close(secondEntered)
		}
		return nil
	})

	responses := make(chan *httptest.ResponseRecorder, 2)
	request := func() {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/system/reload", nil))
		responses <- recorder
	}
	go request()
	select {
	case <-firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("first ConfigReloaded event did not arrive")
	}

	writeReloadTestConfig(t, home, 302)
	go request()
	select {
	case <-secondAttempted:
	case <-time.After(5 * time.Second):
		t.Fatal("second reload did not reach its turn wait")
	}
	secondEarly := false
	select {
	case <-secondAtPublish:
		secondEarly = true
	case <-time.After(250 * time.Millisecond):
	}
	release()
	for i := 0; i < 2; i++ {
		select {
		case response := <-responses:
			if response.Code != http.StatusOK {
				t.Errorf("reload response status = %d, want 200; body=%s", response.Code, response.Body.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatal("reload request did not complete")
		}
	}
	if secondEarly {
		t.Error("second ConfigReloaded event entered while the first reload was still blocked")
	}

	for i := 0; i < 2; i++ {
		select {
		case observation := <-observations:
			wantGeneration := before + int64(i+1)
			if observation.generation != wantGeneration {
				t.Errorf("event %d observed generation %d, want %d", i+1, observation.generation, wantGeneration)
			}
			wantTimeout := float64(301 + i)
			if observation.approvalTimeout != wantTimeout {
				t.Errorf("event %d approval timeout = %v, want %v", i+1, observation.approvalTimeout, wantTimeout)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing event observation %d", i+1)
		}
	}
	if after := configGenerationForTest(t, api); after != before+2 {
		t.Errorf("final generation = %d, want %d", after, before+2)
	}
}

// TestConfigReload_InvalidDoesNotMutateLiveConfig checks both Config.Reload and
// the real HTTP handler: failure must not commit a candidate or publish success.
func TestConfigReload_InvalidDoesNotMutateLiveConfig(t *testing.T) {
	t.Run("direct_reload", func(t *testing.T) {
		clearReloadTestEnvironment(t)
		home := t.TempDir()
		path := writeReloadTestConfig(t, home, -5)
		cfg := config.Default()
		before := cfg.Policy.ApprovalTimeout
		if err := cfg.Reload(path); err == nil {
			t.Fatal("invalid reload succeeded")
		}
		if cfg.Policy.ApprovalTimeout != before {
			t.Errorf("failed reload mutated approval timeout from %d to %d", before, cfg.Policy.ApprovalTimeout)
		}
	})

	t.Run("http_reload", func(t *testing.T) {
		clearReloadTestEnvironment(t)
		home := t.TempDir()
		writeReloadTestConfig(t, home, -5)
		cfg := config.Default()
		beforeTimeout := cfg.Policy.ApprovalTimeout
		api := daemon.NewHandler()
		beforeGeneration := configGenerationForTest(t, api)
		bus := eventbus.New()
		defer bus.Shutdown()
		missionEng := missionengine.New(bus, missionengine.NewStubAgent())
		var eventCount atomic.Int64
		bus.Subscribe(events.TypeConfigReloaded, func(events.Event) error {
			eventCount.Add(1)
			return nil
		})
		mux := buildHTTPMux(api, daemon.NewSSEManager(), cfg, bus, missionEng, home)
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/system/reload", nil))
		if recorder.Code != http.StatusInternalServerError {
			t.Errorf("invalid reload status = %d, want 500", recorder.Code)
		}
		if cfg.Policy.ApprovalTimeout != beforeTimeout {
			t.Errorf("failed HTTP reload mutated approval timeout from %d to %d", beforeTimeout, cfg.Policy.ApprovalTimeout)
		}
		if after := configGenerationForTest(t, api); after != beforeGeneration {
			t.Errorf("failed reload changed generation from %d to %d", beforeGeneration, after)
		}
		if got := eventCount.Load(); got != 0 {
			t.Errorf("failed reload published %d ConfigReloaded events", got)
		}
	})
}
