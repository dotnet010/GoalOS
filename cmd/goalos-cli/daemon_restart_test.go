// CLI daemon 子命令诚实语义契约测试（P4 honest restart）。
//
// 契约：
//   - goalos daemon restart MUST 返回非零退出码（1），stderr 含 RESTART_NOT_SUPPORTED 与“不支持自动重启”。
//   - MUST NOT 落入默认自然语言目标分支（不发 POST /api/goals、不打印“目标已创建”、不触发后续模型执行）。
//   - MUST NOT 启动 daemon 或真实模型请求（daemon 不可达时也不自动拉起进程）。
//   - 不引入真实 supervisor。
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const cliRestartHelperEnv = "GOALOS_CLI_HELPER_PROCESS"

// TestGoalOSCLIHelperProcess 以子进程方式调用真实 main()，从而覆盖真实 os.Args 分派与 os.Exit。
func TestGoalOSCLIHelperProcess(t *testing.T) {
	if os.Getenv(cliRestartHelperEnv) != "1" {
		return
	}
	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		os.Exit(99)
	}
	os.Args = append([]string{"goalos"}, os.Args[sep+1:]...)
	main()
	os.Exit(0)
}

func cliRestartMergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		replaced := false
		for ok := range overrides {
			if strings.EqualFold(key, ok) {
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, kv)
		}
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

type cliRunResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	Elapsed  time.Duration
}

func runGoalOSCLI(t *testing.T, args []string, daemonURL string) cliRunResult {
	t.Helper()
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// 隔离工作目录与 HOME；放置同名占位文件以便捕获任何 startDaemon 尝试（一旦执行会失败并退出 2）。
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "goalos-daemon"), []byte("sentinel non-binary placeholder\n"), 0700); err != nil {
		t.Fatalf("write placeholder goalos-daemon: %v", err)
	}
	homeDir := t.TempDir()

	cmdArgs := append([]string{"-test.run=^TestGoalOSCLIHelperProcess$", "--"}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exePath, cmdArgs...)
	cmd.Dir = workDir
	env := cliRestartMergeEnv(os.Environ(), map[string]string{
		cliRestartHelperEnv: "1",
		"GOALOS_DAEMON_URL": daemonURL,
		"HOME":              homeDir,
		"USERPROFILE":       homeDir,
	})
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(start)
	if ctx.Err() != nil {
		t.Fatalf("CLI subprocess timed out after %s: args=%v stdout=%q stderr=%q", elapsed, args, stdout.String(), stderr.String())
	}

	exitCode := 0
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("CLI subprocess failed to run: %v", runErr)
		}
	}
	return cliRunResult{ExitCode: exitCode, Stdout: stdout.String(), Stderr: stderr.String(), Elapsed: elapsed}
}

// fakeDaemonRecorder 是只绑回环临时端口的假 daemon：即使旧代码误发 POST /api/goals 并拿到 201，
// 也只会记录请求且绝不触发任何真实模型调用。
type fakeDaemonRecorder struct {
	srv *httptest.Server
	mu  sync.Mutex
	req []string
}

func newFakeDaemonRecorder(t *testing.T) *fakeDaemonRecorder {
	t.Helper()
	f := &fakeDaemonRecorder{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("fake daemon read body: %v", err)
		}
		f.mu.Lock()
		f.req = append(f.req, fmt.Sprintf("%s %s body=%s", r.Method, r.URL.Path, strings.TrimSpace(string(b))))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"goal_id":"goal_fake_1","status":"created"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDaemonRecorder) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.req...)
}

func assertNoGoalOrAutoStartOutput(t *testing.T, res cliRunResult) {
	t.Helper()
	combined := res.Stdout + "\n" + res.Stderr
	for _, bad := range []string{"目标已创建", "状态: 进行中", "client: create goal", "Daemon 未运行。正在启动", "无法启动 Daemon"} {
		if strings.Contains(combined, bad) {
			t.Errorf("CLI output contains forbidden goal/auto-start signature %q:\nstdout=%q\nstderr=%q", bad, res.Stdout, res.Stderr)
		}
	}
}

func assertExplicitRestartUnsupported(t *testing.T, res cliRunResult) {
	t.Helper()
	if res.ExitCode != 1 {
		t.Errorf("daemon restart exit code = %d, want exact nonzero 1 (must not be 0 success, 2 auto-start failure, or reserved 124/125)\nstdout=%q\nstderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stderr, "RESTART_NOT_SUPPORTED") {
		t.Errorf("stderr missing machine-readable RESTART_NOT_SUPPORTED: %q", res.Stderr)
	}
	if !strings.Contains(res.Stderr, "不支持自动重启") {
		t.Errorf("stderr missing clear Chinese 不支持自动重启: %q", res.Stderr)
	}
	assertNoGoalOrAutoStartOutput(t, res)
}

func TestCLIDaemonRestart_ReturnsUnsupportedWithoutGoalOrSuccess(t *testing.T) {
	fake := newFakeDaemonRecorder(t)
	res := runGoalOSCLI(t, []string{"daemon", "restart"}, fake.srv.URL)

	assertExplicitRestartUnsupported(t, res)
	if reqs := fake.snapshot(); len(reqs) != 0 {
		t.Errorf("daemon restart contacted daemon HTTP %d times, want 0 (no goal create, no restart HTTP, no downstream model): %v", len(reqs), reqs)
	}
}

func TestCLIDaemonRestart_NeverAutoStartsWhenDaemonUnreachable(t *testing.T) {
	// 端口 1 为本机必然拒绝连接的地址；工作目录内含 goalos-daemon 占位文件。
	res := runGoalOSCLI(t, []string{"daemon", "restart"}, "http://127.0.0.1:1")

	assertExplicitRestartUnsupported(t, res)
	if res.Elapsed > 10*time.Second {
		t.Errorf("daemon restart blocked %s on unreachable daemon, want immediate local rejection", res.Elapsed)
	}
}

func TestCLIDaemonNamespace_NeverFallsBackToGoal(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"bare daemon", []string{"daemon"}},
		{"unknown daemon subcommand", []string{"daemon", "unknown-sub"}},
		{"unknown daemon subcommand with extra words", []string{"daemon", "unknown-sub", "some goal words"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeDaemonRecorder(t)
			res := runGoalOSCLI(t, tc.args, fake.srv.URL)
			if res.ExitCode == 0 || res.ExitCode == 124 || res.ExitCode == 125 {
				t.Errorf("args=%v exit code=%d, want non-reserved nonzero exit", tc.args, res.ExitCode)
			}
			assertNoGoalOrAutoStartOutput(t, res)
			if strings.TrimSpace(res.Stderr) == "" {
				t.Errorf("args=%v produced no stderr explanation", tc.args)
			}
			if reqs := fake.snapshot(); len(reqs) != 0 {
				t.Errorf("args=%v contacted daemon HTTP %d times, want 0: %v", tc.args, len(reqs), reqs)
			}
		})
	}
}

// TestCLIDaemonVersionControl 正对照：证明子进程捕获能观测到真实 exit 0 与 stdout（非恒假红夹具）。
func TestCLIDaemonVersionControl(t *testing.T) {
	fake := newFakeDaemonRecorder(t)
	res := runGoalOSCLI(t, []string{"version"}, fake.srv.URL)
	if res.ExitCode != 0 {
		t.Fatalf("goalos version exit=%d, want 0 (stderr=%q)", res.ExitCode, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "goalos version") {
		t.Errorf("goalos version stdout=%q, want containing 'goalos version'", res.Stdout)
	}
	if reqs := fake.snapshot(); len(reqs) != 0 {
		t.Errorf("goalos version unexpectedly contacted daemon: %v", reqs)
	}
}

// TestCLICustomDaemonURLNeverAutoStartsLocalDaemon — layer: integration, lane: routine。
func TestCLICustomDaemonURLNeverAutoStartsLocalDaemon(t *testing.T) {
	// 绑定再关闭回环端口，得到当前不可连接的自定义端点；不访问任何外部服务。
	srv := newFakeDaemonRecorder(t)
	customURL := srv.srv.URL
	srv.srv.Close()
	res := runGoalOSCLI(t, []string{"health"}, customURL)
	if res.ExitCode != 2 {
		t.Fatalf("自定义不可达端点应明确退出 2: %+v", res)
	}
	if !strings.Contains(res.Stderr, "自定义 GOALOS_DAEMON_URL 不自动启动本地 daemon") {
		t.Fatalf("缺少自定义端点不自动启动的明确错误: %+v", res)
	}
	assertNoGoalOrAutoStartOutput(t, res)
}
