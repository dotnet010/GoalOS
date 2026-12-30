package releasecheck_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func entrypointTestShellQuote(v string) string {
	return "'" + strings.ReplaceAll(filepath.ToSlash(v), "'", "'\"'\"'") + "'"
}

func writeEntrypointTestFile(t *testing.T, name, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// TestDockerEntrypoint_ReusedVolumeReconcilesOnlyPlugins — layer: integration, lane: routine。
// 用同一脚本的临时 source/state 路径模拟升级复用卷：旧插件必须删除，配置和日志必须保留。
func TestDockerEntrypoint_ReusedVolumeReconcilesOnlyPlugins(t *testing.T) {
	root := smokeRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "docker_entrypoint.sh"))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("entrypoint 集成测试需要 sh: %v", err)
	}

	tmp := t.TempDir()
	source := filepath.Join(tmp, "image plugins")
	state := filepath.Join(tmp, "daemon state")
	for _, plugin := range []string{"shell-executor", "websearch"} {
		dir := filepath.Join(source, "capability", plugin)
		writeEntrypointTestFile(t, filepath.Join(dir, "plugin.json"), `{"version":"v2"}`+"\n", 0o644)
		writeEntrypointTestFile(t, filepath.Join(dir, "binary"), "v2-binary\n", 0o755)
	}
	writeEntrypointTestFile(t, filepath.Join(state, "plugins", "capability", "shell-executor", "plugin.json"), `{"version":"v1"}`+"\n", 0o644)
	writeEntrypointTestFile(t, filepath.Join(state, "plugins", "capability", "retired", "plugin.json"), `{"version":"retired"}`+"\n", 0o644)
	writeEntrypointTestFile(t, filepath.Join(state, "config", "daemon.yaml"), "preserve-config\n", 0o600)
	writeEntrypointTestFile(t, filepath.Join(state, "logs", "daemon.log"), "preserve-log\n", 0o600)
	writeEntrypointTestFile(t, filepath.Join(state, "events", "goal.json"), "preserve-event\n", 0o600)

	started := filepath.Join(state, "entrypoint-exec.txt")
	fakeDaemon := filepath.Join(tmp, "fake-daemon")
	writeEntrypointTestFile(t, fakeDaemon, "#!/bin/sh\nset -eu\nprintf started > "+entrypointTestShellQuote(started)+"\n", 0o755)
	script := strings.NewReplacer(
		"/app/plugins", entrypointTestShellQuote(source),
		"/root/.goalos", entrypointTestShellQuote(state),
		"exec goalos-daemon", "exec "+entrypointTestShellQuote(fakeDaemon),
	).Replace(string(raw))
	scriptPath := filepath.Join(tmp, "entrypoint-under-test.sh")
	writeEntrypointTestFile(t, scriptPath, script, 0o755)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sh, filepath.ToSlash(scriptPath))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("entrypoint 执行失败: %v\n%s", err, out)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("entrypoint 未 exec daemon: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "plugins", "capability", "retired")); !os.IsNotExist(err) {
		t.Fatalf("升级后已下线插件仍残留: stat err=%v", err)
	}
	manifestCount := 0
	if err := filepath.WalkDir(filepath.Join(state, "plugins"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "plugin.json" {
			manifestCount++
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if manifestCount != 2 {
		t.Fatalf("复用卷对账后 manifest 数=%d，必须恰好为 2", manifestCount)
	}
	for _, kept := range []string{
		filepath.Join(state, "config", "daemon.yaml"),
		filepath.Join(state, "logs", "daemon.log"),
		filepath.Join(state, "events", "goal.json"),
	} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("非插件状态被删除 %s: %v", kept, err)
		}
	}
}
