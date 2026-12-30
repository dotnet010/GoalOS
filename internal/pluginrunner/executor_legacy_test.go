package pluginrunner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// buildPluginWebsearchForTest 编译真实 plugin-websearch 二进制用于离线 start/IPC/shutdown 回归测试。
// 测试绝不发起真实网络请求：Action target 为空或子进程 env 白名单不含任何 API key。
func buildPluginWebsearchForTest(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go toolchain not in PATH: %v", err)
	}
	name := "plugin-websearch"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.Command(goBin, "build", "-trimpath", "-buildvcs=false", "-o", out, "./cmd/plugin-websearch")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build plugin-websearch failed: %v\n%s", err, output)
	}
	return out
}

// TestIsShellExecutorPlugin_Routing — layer: unit, lane: routine。
func TestIsShellExecutorPlugin_Routing(t *testing.T) {
	cases := []struct {
		name string
		bin  string
		act  string
		want bool
	}{
		{"plugin_shell_linux_binary", "/home/u/.goalos/plugins/capability/shell-executor/plugin-shell", "fs.write", true},
		{"plugin_shell_windows_exe", `C:\goalos\plugins\plugin-shell.exe`, "fs.read", true},
		{"shell_action_helper_binary", "/tmp/pluginrunner.test", "shell.execute", true},
		{"shell_run_action", "/tmp/pluginrunner.test", "shell.run", true},
		{"websearch_binary", "/home/u/plugins/plugin-websearch", "web.search", false},
		{"websearch_exe_web_action", `C:\plugins\plugin-websearch.exe`, "web.search", false},
		{"generic_non_shell", os.Args[0], "web.search", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isShellExecutorPlugin(ExecConfig{BinaryPath: tc.bin}, ActionRequest{ActionType: tc.act})
			if got != tc.want {
				t.Fatalf("isShellExecutorPlugin(bin=%q, act=%q)=%v want %v", tc.bin, tc.act, got, tc.want)
			}
		})
	}
}

// 证明非 shell 插件：
//   - 能启动、走 legacy 单行 JSON IPC、双向 HMAC result 正常回传、shutdown 优雅处理退出；
//   - 全程只启动 1 个进程（无 __goalos-probe precheck 额外进程、无 shell seccomp/attestation）；
//   - 零真实网络请求。
//
// TestExecute_NonShellLegacyStartShutdownNoPrecheck — layer: integration, lane: routine。
func TestExecute_NonShellLegacyStartShutdownNoPrecheck(t *testing.T) {
	ws := t.TempDir()
	tmpDir := filepath.Join(t.TempDir(), "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := ExecConfig{
		BinaryPath: os.Args[0],
		Args:       []string{"-test.run=^TestExecutorContractHelperProcess$", "--", "non-shell-ipc"},
		WorkDir:    ws,
		TmpDir:     tmpDir,
		Timeout:    10 * time.Second,
		RiskLevel:  "L2",
	}
	action := ActionRequest{ActionID: "act-non-shell-1", ActionType: "web.search", Target: "offline-query"}
	res, err := Execute(cfg, action)
	if err != nil {
		t.Fatalf("非 shell 插件 legacy Execute 失败（疑似走了 shell precheck/seccomp/attestation）: %v", err)
	}
	if res == nil || res.Status != "success" || res.Output != "non-shell-exec-ok" || res.ActionID != "act-non-shell-1" {
		t.Fatalf("非 shell result 异常: %+v", res)
	}

	data, rerr := os.ReadFile(filepath.Join(ws, "non-shell-invocations.log"))
	if rerr != nil {
		t.Fatalf("读取夹具调用记录失败: %v", rerr)
	}
	var starts, seccompLines, execLines, shutdownLines, eofLines int
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "start "):
			starts++
			if strings.Contains(l, "__goalos-probe") {
				t.Fatalf("CRITICAL: 非 shell 插件被以 __goalos-probe 预检拉起: %s", l)
			}
		case l == "init-seccomp-profile:present":
			seccompLines++
		case l == "init-seccomp-profile:absent":
			// 允许
		case strings.HasPrefix(l, "execute:"):
			execLines++
		case l == "shutdown":
			shutdownLines++
		case l == "eof-before-shutdown":
			eofLines++
		}
	}
	if starts != 1 {
		t.Fatalf("非 shell 插件启动进程数=%d want 1（>1 说明执行了额外 shell precheck 探针）: log=%q", starts, string(data))
	}
	if seccompLines != 0 {
		t.Fatalf("非 shell init 不得携带 shell seccomp_profile: log=%q", string(data))
	}
	if execLines != 1 || shutdownLines != 1 || eofLines != 0 {
		t.Fatalf("execute/shutdown 消息计数异常（shutdown 应真实处理而非 EOF/强杀）: exec=%d shutdown=%d eof=%d log=%q", execLines, shutdownLines, eofLines, string(data))
	}
	for _, name := range []string{"non-shell-executed.txt", "non-shell-shutdown.txt"} {
		if _, serr := os.Stat(filepath.Join(ws, name)); serr != nil {
			t.Fatalf("缺少预期标记文件 %s: %v", name, serr)
		}
	}
}

// TestExecute_WebsearchOfflineStartShutdown — layer: integration, lane: routine。
// 真实 plugin-websearch（无 API key、空 query 两路均不触 HTTP）离线启动/执行/shutdown 零回归。
func TestExecute_WebsearchOfflineStartShutdown(t *testing.T) {
	webBin := buildPluginWebsearchForTest(t)
	t.Setenv("SERPER_API_KEY", "")
	t.Setenv("BRAVE_API_KEY", "")
	t.Setenv("BING_API_KEY", "")

	for _, tc := range []struct {
		name      string
		target    string
		wantInErr string
	}{
		{"empty_query_no_network", "", "no search query specified"},
		{"no_api_key_no_network", "offline-goalos-query", "no search API key set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			cfg := ExecConfig{
				BinaryPath: webBin,
				WorkDir:    ws,
				TmpDir:     filepath.Join(t.TempDir(), "tmp"),
				Timeout:    15 * time.Second,
				RiskLevel:  "L2",
			}
			start := time.Now()
			res, err := Execute(cfg, ActionRequest{
				ActionID:   "act-web-offline",
				ActionType: "web.search",
				Target:     tc.target,
			})
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("plugin-websearch 离线执行返回 error（不得走 shell precheck 或被禁用）: %v (elapsed=%v)", err, elapsed)
			}
			if res == nil || res.Status != "failure" || !strings.Contains(res.Error, tc.wantInErr) {
				t.Fatalf("plugin-websearch 业务结果不符（期望 status=failure 且 error 含 %q）: %+v", tc.wantInErr, res)
			}
			if strings.Contains(res.Error, "sandbox_required") || strings.Contains(res.Error, "__goalos-probe") {
				t.Fatalf("plugin-websearch 命中 shell 专用沙箱/探针错误: %q", res.Error)
			}
			t.Logf("plugin-websearch offline roundtrip ok in %v: status=%s err=%q", elapsed, res.Status, res.Error)
		})
	}
}

// TestExecute_NonShellSandboxDeniesOutsideWorkspaceWrite — layer: integration, lane: routine。
// 非 shell 插件仍必须受平台沙箱约束；裸跑旧路径会在宿主直接写出 workspace。
func TestExecute_NonShellSandboxDeniesOutsideWorkspaceWrite(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "non-shell-outside-write.txt")
	res, err := Execute(ExecConfig{
		BinaryPath: os.Args[0],
		Args:       []string{"-test.run=^TestExecutorContractHelperProcess$", "--", "non-shell-ipc"},
		WorkDir:    ws,
		TmpDir:     filepath.Join(root, "tmp"),
		Timeout:    10 * time.Second,
	}, ActionRequest{ActionID: "act-non-shell-outside-write", ActionType: "web.search", Target: outside})
	if err != nil {
		t.Fatalf("非 shell 沙箱执行 IPC 失败: %v", err)
	}
	if res == nil || res.Status != "failure" {
		t.Fatalf("越界写必须返回 failure，实际=%+v", res)
	}
	if _, statErr := os.Stat(outside); !os.IsNotExist(statErr) {
		t.Fatalf("非 shell 插件越界写成功（平台沙箱被绕过）: stat=%v", statErr)
	}
}

// TestExecute_NonShellBlockedWriteHonorsTimeout — layer: integration, lane: routine。
// 插件 init 后停止读取 stdin，大于 pipe 容量的 execute 不得让配置超时失效。
func TestExecute_NonShellBlockedWriteHonorsTimeout(t *testing.T) {
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := Execute(ExecConfig{
			BinaryPath: os.Args[0],
			Args:       []string{"-test.run=^TestExecutorContractHelperProcess$", "--", "non-shell-stall"},
			WorkDir:    t.TempDir(),
			TmpDir:     t.TempDir(),
			Timeout:    1500 * time.Millisecond,
		}, ActionRequest{ActionID: "act-blocked-write", ActionType: "web.search", Target: strings.Repeat("X", 4<<20)})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "timeout") {
			t.Fatalf("阻塞写必须返回 timeout error，实际=%v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("阻塞写超时返回过慢: %v", elapsed)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("插件停止读取 stdin 后 Execute 永久阻塞，Timeout 未生效")
	}
}

type blockingExecutorWriteCloser struct {
	started   chan struct{}
	closed    chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func newBlockingExecutorWriteCloser() *blockingExecutorWriteCloser {
	return &blockingExecutorWriteCloser{started: make(chan struct{}), closed: make(chan struct{})}
}

func (w *blockingExecutorWriteCloser) Write(_ []byte) (int, error) {
	w.startOnce.Do(func() { close(w.started) })
	<-w.closed
	return 0, os.ErrClosed
}

func (w *blockingExecutorWriteCloser) Close() error {
	w.closeOnce.Do(func() { close(w.closed) })
	return nil
}

// TestPluginProcessAbortUnblocksStdinWrite — layer: unit, lane: routine。
// abort 必须先关闭管道再绞杀，不能只记 kill 而留下永久阻塞的写 goroutine。
func TestPluginProcessAbortUnblocksStdinWrite(t *testing.T) {
	stdin := newBlockingExecutorWriteCloser()
	killed := make(chan struct{})
	proc := &pluginProcess{stdin: stdin, abortFn: func() { close(killed) }}
	writeDone := make(chan error, 1)
	go func() {
		_, err := stdin.Write([]byte("blocked"))
		writeDone <- err
	}()
	<-stdin.started
	proc.abort()
	select {
	case err := <-writeDone:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("关闭管道后写错误=%v，希望 os.ErrClosed", err)
		}
	case <-time.After(time.Second):
		_ = stdin.Close()
		t.Fatal("abort 未关闭 stdin，写 goroutine 仍阻塞")
	}
	select {
	case <-killed:
	default:
		t.Fatal("abort 未调用进程树绞杀")
	}
}

// TestExecute_NonShellEarlyResultCannotBlockShutdown — layer: integration, lane: routine。
// 插件在大 execute 帧尚未写完时提前回 result 并停读；Execute 不得进入无期限同步 shutdown。
func TestExecute_NonShellEarlyResultCannotBlockShutdown(t *testing.T) {
	type outcome struct {
		res *ExecResult
		err error
	}
	done := make(chan outcome, 1)
	start := time.Now()
	go func() {
		res, err := Execute(ExecConfig{
			BinaryPath: os.Args[0],
			Args:       []string{"-test.run=^TestExecutorContractHelperProcess$", "--", "non-shell-early-result-stall"},
			WorkDir:    t.TempDir(),
			TmpDir:     t.TempDir(),
			Timeout:    1500 * time.Millisecond,
		}, ActionRequest{ActionID: "act-early-result-stall", ActionType: "web.search", Target: strings.Repeat("X", 4<<20)})
		done <- outcome{res: res, err: err}
	}()
	select {
	case got := <-done:
		if got.err == nil || !strings.Contains(got.err.Error(), "before execute request was fully written") {
			t.Fatalf("提前 result 必须按未完成请求帧拒绝，res=%+v err=%v", got.res, got.err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("提前 result 后的 shutdown/收尾返回过慢: %v", elapsed)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("提前 result 后同步 shutdown 永久阻塞，outer timeout 已失效")
	}
}

// TestClosePluginInputBoundedUnblocksStalledShutdown — layer: unit, lane: routine。
// 即使调用方已拿到结果，shutdown 写遇停读对端也必须在一秒预算内 abort 并解阻写 goroutine。
func TestClosePluginInputBoundedUnblocksStalledShutdown(t *testing.T) {
	stdin := newBlockingExecutorWriteCloser()
	killed := make(chan struct{})
	proc := &pluginProcess{stdin: stdin, abortFn: func() { close(killed) }}
	writeDone := make(chan error, 1)
	go func() {
		_, err := stdin.Write([]byte("held-open"))
		writeDone <- err
	}()
	<-stdin.started
	start := time.Now()
	if closePluginInputBounded(proc, "token", false) {
		t.Fatal("阻塞 shutdown 不得报告完整写入")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown 有界写超过预算: %v", elapsed)
	}
	select {
	case <-killed:
	default:
		t.Fatal("shutdown 超时未触发进程树绞杀")
	}
	select {
	case err := <-writeDone:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("shutdown abort 后写错误=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown abort 后原写 goroutine 仍未解阻")
	}
}

// TestPluginProcessFinishAfterDoneDoesNotAbort — layer: unit, lane: routine。
// reaper 已完成时，defer finish 只能释放资源，不得再按旧进程标识发送终止信号。
func TestPluginProcessFinishAfterDoneDoesNotAbort(t *testing.T) {
	done := make(chan struct{})
	close(done)
	aborted := false
	closed := false
	proc := &pluginProcess{
		done:    done,
		abortFn: func() { aborted = true },
		closeFn: func() { closed = true },
	}
	proc.finish()
	if aborted {
		t.Fatal("进程已回收后 finish 仍调用 abortFn，存在 PID/PGID 复用误杀窗口")
	}
	if !closed {
		t.Fatal("finish 跳过 abort 后仍必须调用 closeFn 释放资源")
	}
}

// TestPluginProcessWaitDone_ZeroDurationObservesClosedChannel — layer: unit, lane: routine。
// 已关闭的 done 是无条件事实；零预算轮询不能与立即就绪的 timer 随机竞争。
func TestPluginProcessWaitDone_ZeroDurationObservesClosedChannel(t *testing.T) {
	done := make(chan struct{})
	close(done)
	proc := &pluginProcess{done: done}
	for i := 0; i < 1000; i++ {
		if !proc.waitDone(0) {
			t.Fatalf("第 %d 次零预算轮询漏掉已关闭的回收通道", i+1)
		}
	}
}

// TestFinalizePluginProcess_CloseFailureCannotReturnSuccess — layer: unit, lane: routine。
// 平台 closeFn 投递的资源清理错误必须在成功结果返回前被读取，不能留给 deferred finish 静默处理。
func TestFinalizePluginProcess_CloseFailureCannotReturnSuccess(t *testing.T) {
	done := make(chan struct{})
	close(done)
	cleanupErr := make(chan error, 1)
	injected := errors.New("injected platform close failure")
	proc := &pluginProcess{
		done:       done,
		cleanupErr: cleanupErr,
		closeFn:    func() { cleanupErr <- injected },
	}
	if err := finalizePluginProcess(proc, time.Millisecond, time.Millisecond); !errors.Is(err, injected) {
		t.Fatalf("平台清理失败不得返回成功: err=%v", err)
	}
}

// TestFinalizePluginProcess_UnconfirmedReapingFails — layer: unit, lane: routine。
// abort 后第二个等待窗口仍完成时，不得把“没有 cleanupErr 消息”误当成回收成功。
func TestFinalizePluginProcess_UnconfirmedReapingFails(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	proc := &pluginProcess{done: done, abortFn: func() {}}
	if err := finalizePluginProcess(proc, time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("进程回收未确认时不得返回成功")
	}
}

// TestCompleteExecuteWriteBeforeResult_AllowsNotificationDelay — layer: unit, lane: routine。
// 写系统调用已经完成、但写 goroutine 尚未调度发送通知时，合法快速 result 不得被误拒。
func TestCompleteExecuteWriteBeforeResult_AllowsNotificationDelay(t *testing.T) {
	proc := &pluginProcess{}
	writeDone := make(chan error, 1)
	outerTimer := time.NewTimer(time.Second)
	defer outerTimer.Stop()
	returned := make(chan error, 1)
	go func() {
		returned <- completeExecuteWriteBeforeResult(proc, writeDone, outerTimer)
	}()

	select {
	case err := <-returned:
		t.Fatalf("写完成通知的合法调度延迟被当作提前 result: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	writeDone <- nil
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("完整写通知到达后仍拒绝 result: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("完整写通知到达后仍未放行 result")
	}
}

// TestCompleteExecuteWriteBeforeResult_BoundsTrulyEarlyResult — layer: unit, lane: routine。
// 真正提前的 result 配合停读写端必须受原 outer deadline 约束并触发 abort。
func TestCompleteExecuteWriteBeforeResult_BoundsTrulyEarlyResult(t *testing.T) {
	aborted := make(chan struct{})
	proc := &pluginProcess{abortFn: func() { close(aborted) }}
	writeDone := make(chan error, 1)
	outerTimer := time.NewTimer(25 * time.Millisecond)
	defer outerTimer.Stop()
	start := time.Now()
	err := completeExecuteWriteBeforeResult(proc, writeDone, outerTimer)
	if err == nil || !strings.Contains(err.Error(), "before execute request was fully written") {
		t.Fatalf("真正提前 result 必须拒绝: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 90*time.Millisecond {
		t.Fatalf("提前 result 未受原 25ms outer deadline 约束: %v", elapsed)
	}
	select {
	case <-aborted:
	default:
		t.Fatal("提前 result 到期后未 abort")
	}
}

// TestDeliverProcessReapOutcome_OperationalWaitFailureBlocksSuccess — layer: unit, lane: routine。
// 非 ExitError 是 reaper 自身的操作性失败，不能像普通非零退出一样只写日志；成功 result 必须被 cleanup error 阻断。
func TestDeliverProcessReapOutcome_OperationalWaitFailureBlocksSuccess(t *testing.T) {
	cleanupErr := make(chan error, 1)
	injected := errors.New("injected wait4 operational failure")
	deliverProcessReapOutcome("test-platform", cleanupErr, injected, nil)
	select {
	case err := <-cleanupErr:
		if !errors.Is(err, injected) {
			t.Fatalf("等待失败未保留原始错误链: %v", err)
		}
	default:
		t.Fatal("操作性 Wait 失败被吞掉，成功 result 可掩盖回收失败")
	}
}

// TestDeliverProcessReapOutcome_TreeCleanupFailureControl — layer: unit, lane: routine。
// 正向控制：既有树清理错误仍必须投递，修复 Wait 分类时不得吞掉另一路错误。
func TestDeliverProcessReapOutcome_TreeCleanupFailureControl(t *testing.T) {
	cleanupErr := make(chan error, 1)
	injected := errors.New("injected tree cleanup failure")
	deliverProcessReapOutcome("test-platform", cleanupErr, nil, injected)
	select {
	case err := <-cleanupErr:
		if !errors.Is(err, injected) {
			t.Fatalf("树清理失败未保留原始错误链: %v", err)
		}
	default:
		t.Fatal("树清理错误未投递")
	}
}

// TestFinalizePluginProcess_DirectReaperFailureCannotReturnSuccess — layer: unit, lane: routine。
// Windows reaper 直接发布错误时，即使 Done 已证明物理退出，退出码等操作性错误也不能被成功 result 吞掉。
func TestFinalizePluginProcess_DirectReaperFailureCannotReturnSuccess(t *testing.T) {
	done := make(chan struct{})
	close(done)
	injected := errors.New("injected reaper exit-status failure")
	proc := &pluginProcess{done: done, reapErrFn: func() error { return injected }}
	if err := finalizePluginProcess(proc, time.Millisecond, time.Millisecond); !errors.Is(err, injected) {
		t.Fatalf("直接 reaper 错误未阻断成功结果: %v", err)
	}
}
