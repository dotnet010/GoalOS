package main

import (
	"net/http"
	"net/http/httptest"
	"os"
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

func TestReloadCoordinator_CrossEntrySerializesSIGHUPAndHTTP(t *testing.T) {
	clearReloadTestEnvironment(t)
	home := t.TempDir()
	path := writeReloadTestConfig(t, home, 301)
	cfg := config.Default()
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	missionEng := missionengine.New(bus, missionengine.NewStubAgent())
	reloader := newConfigReloadCoordinator(api, cfg, bus, missionEng, path)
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
	var once sync.Once
	release := func() { once.Do(func() { close(releaseFirst) }) }
	defer release()
	var eventID atomic.Int64
	observations := make(chan reloadEventObservation, 2)
	bus.Subscribe(events.TypeConfigReloaded, func(evt events.Event) error {
		id := eventID.Add(1)
		observations <- reloadEventObservation{generation: configGenerationForTest(t, api), approvalTimeout: evt.Payload["approval_timeout_seconds"].(float64)}
		if id == 1 {
			close(firstEntered)
			<-releaseFirst
		} else if id == 2 {
			close(secondEntered)
		}
		return nil
	})

	firstDone := make(chan error, 1)
	go func() {
		_, err := reloadFromSIGHUP(reloader)
		firstDone <- err
	}()
	select {
	case <-firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP-path event did not arrive")
	}

	writeReloadTestConfig(t, home, 302)
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/system/reload", nil))
		response <- recorder
	}()
	select {
	case <-secondAttempted:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP reload did not reach its turn wait")
	}
	secondEarly := false
	select {
	case <-secondAtPublish:
		secondEarly = true
	case <-time.After(250 * time.Millisecond):
	}
	release()
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("SIGHUP-path reload failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SIGHUP-path reload did not complete")
	}
	var recorder *httptest.ResponseRecorder
	select {
	case recorder = <-response:
	case <-time.After(10 * time.Second):
		t.Fatal("HTTP reload did not complete")
	}
	if secondEarly {
		t.Error("HTTP event entered before SIGHUP-path event completed")
	}
	if recorder.Code != http.StatusOK {
		t.Errorf("HTTP status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get("X-GoalOS-Config-Version"); got != strconv.FormatInt(before+2, 10) {
		t.Errorf("response generation = %q, want 2", got)
	}
	for i := 0; i < 2; i++ {
		select {
		case observation := <-observations:
			if want := before + int64(i+1); observation.generation != want {
				t.Errorf("event %d generation = %d, want %d", i+1, observation.generation, want)
			}
			if want := float64(301 + i); observation.approvalTimeout != want {
				t.Errorf("event %d timeout = %v, want %v", i+1, observation.approvalTimeout, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing event observation %d", i+1)
		}
	}
}

func TestReloadCoordinator_FailedTurnReleasesQueue(t *testing.T) {
	clearReloadTestEnvironment(t)
	home := t.TempDir()
	path := writeReloadTestConfig(t, home, -5)
	cfg := config.Default()
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	reloader := newConfigReloadCoordinator(api, cfg, bus, missionengine.New(bus, missionengine.NewStubAgent()), path)
	before := configGenerationForTest(t, api)
	if _, _, err := reloader.Reload(); err == nil {
		t.Fatal("invalid reload succeeded")
	}
	writeReloadTestConfig(t, home, 303)
	done := make(chan error, 1)
	go func() {
		_, _, err := reloader.Reload()
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("successor reload failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failed reload left its successor blocked")
	}
	if after := configGenerationForTest(t, api); after != before+1 {
		t.Errorf("generation after one failure and one success = %d, want %d", after, before+1)
	}
}

func TestReloadCoordinator_ZeroValueDoesNotHang(t *testing.T) {
	clearReloadTestEnvironment(t)
	home := t.TempDir()
	path := writeReloadTestConfig(t, home, 304)
	cfg := config.Default()
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	reloader := &configReloadCoordinator{api: api, cfg: cfg, bus: bus,
		missionEng: missionengine.New(bus, missionengine.NewStubAgent()), configPath: path}
	done := make(chan error, 1)
	go func() {
		_, _, err := reloader.Reload()
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("zero-value coordinator reload failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("zero-value coordinator blocked on nil publishTail")
	}
}

func TestBuildReloadAgents_ConfiguredCloudEndpointDoesNotInstallStub(t *testing.T) {
	clearReloadTestEnvironment(t)
	bus := eventbus.New()
	defer bus.Shutdown()
	cfg := config.Default()
	cfg.LLM.BaseURL = "https://example.com/v1"
	primary, fallback := buildReloadAgents(cfg, bus)
	if _, ok := primary.(*missionengine.StubAgent); ok {
		t.Errorf("configured cloud primary = %T, must not silently become StubAgent", primary)
	}
	if _, ok := primary.(*missionengine.GoalAgent); !ok {
		t.Errorf("configured cloud primary = %T, want *missionengine.GoalAgent", primary)
	}
	if fallback != nil {
		t.Errorf("default fallback agent = %T, want nil", fallback)
	}
}

func TestReloadCoordinator_MultiLLMDisableUsesFreshRestartFallback(t *testing.T) {
	clearReloadTestEnvironment(t)
	home := t.TempDir()
	path := writeReloadTestConfig(t, home, 301)
	body := []byte("multi_llm:\n  enabled: true\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: m1\n      tools: true\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write enabled MultiLLM config: %v", err)
	}
	cfg := config.Default()
	cfg.MultiLLM.Enabled = true
	cfg.MultiLLM.Providers = []config.MultiLLMProvider{{Name: "p0", Model: "m0"}, {Name: "p1", Model: "m1"}}
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	missionEng := missionengine.New(bus, missionengine.NewStubAgent())
	reloader := newConfigReloadCoordinator(api, cfg, bus, missionEng, path)
	if _, _, err := reloader.Reload(); err != nil {
		t.Fatalf("enable MultiLLM reload failed: %v", err)
	}
	_, previousFallback := missionEng.AgentSnapshot()
	if previousFallback == nil {
		t.Fatal("enabled MultiLLM reload did not install fallback")
	}
	disabledBody := []byte("multi_llm:\n  enabled: false\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: m1\n      tools: true\npolicy:\n  approval_timeout: 302\n")
	if err := os.WriteFile(path, disabledBody, 0o600); err != nil {
		t.Fatalf("write disabled MultiLLM config: %v", err)
	}
	if _, _, err := reloader.Reload(); err != nil {
		t.Fatalf("disable MultiLLM reload failed: %v", err)
	}
	_, fallback := missionEng.AgentSnapshot()
	if fallback == nil || fallback == previousFallback {
		t.Errorf("disabled MultiLLM did not replace the previous reload fallback with a fresh-start fallback: %T", fallback)
	}
	if _, ok := fallback.(*missionengine.GoalAgent); !ok {
		t.Errorf("disabled two-provider fresh-start fallback = %T, want *missionengine.GoalAgent", fallback)
	}
}

func TestReloadCoordinator_MultiLLMSingleProviderClearsFallback(t *testing.T) {
	clearReloadTestEnvironment(t)
	home := t.TempDir()
	path := writeReloadTestConfig(t, home, 301)
	cfg := config.Default()
	api := daemon.NewHandler()
	bus := eventbus.New()
	defer bus.Shutdown()
	startupFallback := missionengine.NewStubAgent()
	missionEng := missionengine.New(bus, missionengine.NewStubAgent())
	missionEng.SetAgents(missionengine.NewStubAgent(), startupFallback)
	reloader := newConfigReloadCoordinator(api, cfg, bus, missionEng, path)

	enabledBody := []byte("multi_llm:\n  enabled: true\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n    - name: p1\n      model: m1\n      tools: true\n")
	if err := os.WriteFile(path, enabledBody, 0o600); err != nil {
		t.Fatalf("write enabled MultiLLM config: %v", err)
	}
	if _, _, err := reloader.Reload(); err != nil {
		t.Fatalf("enable MultiLLM reload failed: %v", err)
	}
	_, fallback := missionEng.AgentSnapshot()
	if fallback == nil || fallback == startupFallback {
		t.Fatal("enabled MultiLLM did not install its reload-specific fallback")
	}
	// Fresh startup installs a fallback only for a provider list with a second entry.
	// A disabled one-provider YAML must therefore clear both previous generations.
	disabledBody := []byte("multi_llm:\n  enabled: false\n  providers:\n    - name: p0\n      model: m0\n      tools: true\n")
	if err := os.WriteFile(path, disabledBody, 0o600); err != nil {
		t.Fatalf("write single-provider config: %v", err)
	}
	if _, _, err := reloader.Reload(); err != nil {
		t.Fatalf("single-provider reload failed: %v", err)
	}
	primary, fallback := missionEng.AgentSnapshot()
	if fallback != nil {
		t.Errorf("single-provider fallback = %T, want fresh-start nil", fallback)
	}
	if _, ok := primary.(*missionengine.StubAgent); !ok {
		t.Errorf("default primary = %T, want fresh-start *missionengine.StubAgent", primary)
	}
}

func TestBuildReloadAgents_MultiLLMFallbackFollowsStartupProviderList(t *testing.T) {
	clearReloadTestEnvironment(t)
	bus := eventbus.New()
	defer bus.Shutdown()
	providers := []config.MultiLLMProvider{{Name: "p0", Model: "m0"}, {Name: "p1", Model: "m1"}}
	cfg := config.Default()
	cfg.MultiLLM.Enabled = false
	cfg.MultiLLM.Providers = providers
	_, fallback := buildReloadAgents(cfg, bus)
	if _, ok := fallback.(*missionengine.GoalAgent); !ok {
		t.Errorf("disabled two-provider fresh-start fallback = %T, want *missionengine.GoalAgent", fallback)
	}
	cfg.MultiLLM.Enabled = true
	_, fallback = buildReloadAgents(cfg, bus)
	if _, ok := fallback.(*missionengine.GoalAgent); !ok {
		t.Errorf("enabled two-provider fallback = %T, want *missionengine.GoalAgent", fallback)
	}
	cfg.MultiLLM.Providers = providers[:1]
	_, fallback = buildReloadAgents(cfg, bus)
	if fallback != nil {
		t.Errorf("single-provider fallback = %T, want nil", fallback)
	}
}
