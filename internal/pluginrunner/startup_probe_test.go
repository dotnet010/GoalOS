package pluginrunner

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/eventbus"
	"github.com/goalos/goalos/pkg/events"
)

// Test Pyramid: layer=unit (第1层), lane=routine. No OS sandbox or live service is used.
func newStartupProbeTestRunner(t *testing.T, probe func(DiscoveredPlugin) (func(), error)) *Runner {
	t.Helper()
	bus := eventbus.New()
	t.Cleanup(bus.Shutdown)
	plugin := DiscoveredPlugin{
		Manifest: PluginManifest{
			Name:                 "probe_plugin",
			Type:                 "capability",
			DeclaredCapabilities: []string{"shell.execute"},
			NetworkAllowlist:     []string{"example.com"},
		},
		BinaryPath: "missing-plugin",
		PluginDir:  "probe_plugin_dir",
	}
	return &Runner{
		bus:                 bus,
		discovery:           &PluginDiscovery{cache: []DiscoveredPlugin{plugin}},
		startupProbe:        probe,
		startupProbeTimeout: 40 * time.Millisecond,
	}
}

func runStartupProbeTestStart(t *testing.T, r *Runner) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		r.Start()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Runner.Start remained blocked by plugin startup or cleanup")
	}
}

func TestStartupProbeTimeoutMarksUnavailableAndLateSuccessDoesNotRevive(t *testing.T) {
	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldWriter)

	started := make(chan struct{})
	release := make(chan struct{})
	cleaned := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProbe()

	r := newStartupProbeTestRunner(t, func(DiscoveredPlugin) (func(), error) {
		close(started)
		<-release
		return func() { close(cleaned) }, nil
	})
	runStartupProbeTestStart(t, r)

	select {
	case <-started:
	default:
		t.Fatal("old Start returned without invoking the startup probe")
	}
	statuses := r.StartupStatuses()
	if len(statuses) != 1 || statuses[0].Available || !statuses[0].TimedOut || statuses[0].Reason != PluginStartupTimeoutHint {
		t.Fatalf("timeout status = %+v, want one unavailable timeout with Kylin hint", statuses)
	}
	if !strings.Contains(logs.String(), PluginStartupTimeoutHint) {
		t.Fatalf("startup log does not contain exact hint %q: %s", PluginStartupTimeoutHint, logs.String())
	}
	if got := r.DiscoveredPlugins(); len(got) != 0 {
		t.Fatalf("unavailable plugin exposed for capability registration: %+v", got)
	}
	if got := r.FindManifestEndpoints("shell.execute"); got != nil {
		t.Fatalf("unavailable plugin exposed endpoints: %v", got)
	}
	_, err := r.executeAction(events.Event{Payload: map[string]interface{}{
		"action_id": "startup_probe_timeout", "action_type": "shell.execute",
	}})
	if err == nil || !strings.Contains(err.Error(), "plugin startup unavailable") {
		t.Fatalf("unavailable plugin execution error = %v, want startup-unavailable rejection", err)
	}

	releaseProbe()
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("late probe result was not cleaned up")
	}
	statuses = r.StartupStatuses()
	if len(statuses) != 1 || statuses[0].Available || !statuses[0].TimedOut {
		t.Fatalf("late success revived timed-out plugin: %+v", statuses)
	}
}

func TestStartupProbeCleanupCannotBlockStart(t *testing.T) {
	cleanupStarted := make(chan struct{})
	unblockCleanup := make(chan struct{})
	cleanupDone := make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(unblockCleanup) }) }
	defer unblock()

	r := newStartupProbeTestRunner(t, func(DiscoveredPlugin) (func(), error) {
		return func() {
			close(cleanupStarted)
			<-unblockCleanup
			close(cleanupDone)
		}, nil
	})
	runStartupProbeTestStart(t, r)

	select {
	case <-cleanupStarted:
	case <-time.After(time.Second):
		t.Fatal("successful startup probe did not enter cleanup")
	}
	statuses := r.StartupStatuses()
	if len(statuses) != 1 || !statuses[0].Available || statuses[0].TimedOut {
		t.Fatalf("successful probe status = %+v, want available", statuses)
	}
	if got := r.DiscoveredPlugins(); len(got) != 1 {
		t.Fatalf("available plugin registration count = %d, want 1", len(got))
	}

	unblock()
	select {
	case <-cleanupDone:
	case <-time.After(time.Second):
		t.Fatal("cleanup goroutine did not finish after being unblocked")
	}
}

func TestStartupProbeSuccessPreservesNormalDiscovery(t *testing.T) {
	calls := 0
	r := newStartupProbeTestRunner(t, func(DiscoveredPlugin) (func(), error) {
		calls++
		return func() {}, nil
	})
	runStartupProbeTestStart(t, r)

	if calls != 1 {
		t.Fatalf("startup probe calls = %d, want 1", calls)
	}
	if got := r.FindManifestEndpoints("shell.execute"); len(got) != 1 || got[0] != "example.com" {
		t.Fatalf("available plugin endpoints = %v, want declared example.com endpoint", got)
	}
	statuses := r.StartupStatuses()
	if len(statuses) != 1 || !statuses[0].Available || statuses[0].Reason != "" {
		t.Fatalf("normal startup status = %+v, want available without error", statuses)
	}
}

func TestProbePluginStartupPreparesSandboxAndClassifiesDeclaredShell(t *testing.T) {
	original := startupProcessForProbe
	defer func() { startupProcessForProbe = original }()
	var gotCfg ExecConfig
	startupProcessForProbe = func(cfg ExecConfig, _ string, shellPlugin bool) (*pluginProcess, error) {
		gotCfg = cfg
		for _, dir := range []string{cfg.WorkDir, cfg.TmpDir} {
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				t.Errorf("probe directory %s was not prepared: info=%v err=%v", dir, info, err)
			}
		}
		if !shellPlugin {
			t.Error("custom binary declaring shell.execute was not routed through the shell sandbox")
		}
		return &pluginProcess{}, nil
	}
	cleanup, err := probePluginStartup(DiscoveredPlugin{Manifest: PluginManifest{
		Name: "custom_shell", DeclaredCapabilities: []string{"fs.read", "shell.execute"},
	}, BinaryPath: "custom_binary"})
	if err != nil || cleanup == nil {
		t.Fatalf("probe startup returned cleanup=%v err=%v", cleanup != nil, err)
	}
	base := filepath.Dir(gotCfg.WorkDir)
	cleanup()
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Fatalf("probe base %s remains after cleanup: %v", base, err)
	}
}

func TestStartupProbeDuplicateNamesKeepIndependentState(t *testing.T) {
	bus := eventbus.New()
	t.Cleanup(bus.Shutdown)
	healthy := DiscoveredPlugin{Manifest: PluginManifest{Name: "shared", DeclaredCapabilities: []string{"shell.execute"}}, PluginDir: "healthy"}
	blocked := DiscoveredPlugin{Manifest: PluginManifest{Name: "shared", DeclaredCapabilities: []string{"shell.execute"}}, PluginDir: "blocked"}
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProbe()
	r := &Runner{
		bus: bus, discovery: &PluginDiscovery{cache: []DiscoveredPlugin{healthy, blocked}}, startupProbeTimeout: 40 * time.Millisecond,
		startupProbe: func(p DiscoveredPlugin) (func(), error) {
			if p.PluginDir == "blocked" {
				<-release
			}
			return func() {}, nil
		},
	}
	runStartupProbeTestStart(t, r)
	statuses := r.StartupStatuses()
	if len(statuses) != 2 || !statuses[0].Available || statuses[0].TimedOut || statuses[1].Available || !statuses[1].TimedOut {
		t.Fatalf("duplicate-name states aliased: %+v", statuses)
	}
	if got := r.DiscoveredPlugins(); len(got) != 1 || got[0].PluginDir != "healthy" {
		t.Fatalf("healthy duplicate-name plugin was not preserved: %+v", got)
	}
	releaseProbe()
}
