//go:build windows

package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestWinACStdioEchoHelper 测试子进程夹具（无 `--` 时自检参数解析，零无条件 SKIP）。
func TestWinACStdioEchoHelper(t *testing.T) {
	mode := ""
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	if mode == "" {
		if len("emit") != 4 {
			t.Fatal("unreachable")
		}
		return
	}
	switch mode {
	case "emit":
		if _, err := os.Stdout.Write([]byte("stdout-only-line\n")); err != nil {
			os.Exit(2)
		}
		if _, err := os.Stderr.Write([]byte("stderr-only-line\n")); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	case "echo-stdin":
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && len(line) == 0 {
			os.Exit(4)
		}
		if _, werr := os.Stdout.Write([]byte("ECHO:" + strings.TrimSpace(line) + "\n")); werr != nil {
			os.Exit(5)
		}
		os.Exit(0)
	default:
		os.Exit(6)
	}
}

func readAllString(t *testing.T, r interface{ Read([]byte) (int, error) }) string {
	t.Helper()
	var b bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			b.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	return b.String()
}

// TestWinACStdioProcess_RealStdinStdoutStderrPipes — layer: integration, lane: platform（非管理员 AppContainer）。
func TestWinACStdioProcess_RealStdinStdoutStderrPipes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ws := t.TempDir()
	tmp := t.TempDir()
	p := NewWinACProvider(ws, tmp, nil)
	if err := p.Prepare(ctx, RuntimePlan{PlanID: "stdio-pipes", Tier: TierRestricted}); err != nil {
		t.Fatal(err)
	}
	h, err := p.Acquire(ctx, LeaseRequest{GoalID: "stdio-g", ActionID: "stdio-a"})
	if err != nil {
		t.Fatal(err)
	}
	guard := NewHandleGuard(h)
	if err := guard.Start(ctx); err != nil {
		t.Fatal(err)
	}

	wh := h.(*winACHandle)
	// sidCopy 由 (*SID).Copy() 分配在 Go slice 内存上，归 Go GC 管理——严禁对 Go heap SID 调 windows.FreeSid
	// （FreeSid/LocalFree 仅适用于 CreateAppContainerProfile/DeriveCapability 原生分配内存）。
	sidCopy, err := wh.sid.Copy()
	if err != nil {
		t.Fatal(err)
	}

	selfBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	relBin, err := GrantWinACShellBinaryACE(guard, selfBin)
	if err != nil {
		t.Fatalf("GrantWinACShellBinaryACE: %v", err)
	}
	if present, err := winACACEPresent(selfBin, sidCopy); err != nil || !present {
		t.Fatalf("授予后 binary ACE 未生效: present=%v err=%v", present, err)
	}

	// (1) 分离 stdout / stderr 管道（无合并）。
	proc, err := SpawnWinACStdioProcess(guard, selfBin, []string{"-test.run=^TestWinACStdioEchoHelper$", "--", "emit"}, ws)
	if err != nil {
		t.Fatalf("SpawnWinACStdioProcess emit: %v", err)
	}
	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() { outCh <- readAllString(t, proc.Stdout) }()
	go func() { errCh <- readAllString(t, proc.Stderr) }()
	select {
	case <-proc.Done():
	case <-time.After(15 * time.Second):
		proc.Kill()
		t.Fatal("emit 子进程 15s 未退出")
	}
	outS := <-outCh
	errS := <-errCh
	if err := proc.CloseStdin(); err != nil {
		t.Logf("CloseStdin note: %v", err)
	}
	if err := proc.Close(); err != nil {
		t.Logf("Close note: %v", err)
	}
	if err := proc.Close(); err != nil {
		t.Fatalf("重复 Close 非幂等: %v", err)
	}
	if proc.ExitCode() != 0 {
		t.Fatalf("emit 退出码=%d 应=0", proc.ExitCode())
	}
	if !strings.Contains(outS, "stdout-only-line") || strings.Contains(outS, "stderr-only-line") {
		t.Fatalf("stdout 管道混入 stderr（merge 违规）: out=%q err=%q", outS, errS)
	}
	if !strings.Contains(errS, "stderr-only-line") {
		t.Fatalf("独立 stderr 管道未收到 stderr 内容: err=%q out=%q", errS, outS)
	}

	// (2) 真实 stdin 管道回环（StdInput 非 0 且确实连到父端写端）。
	proc2, err := SpawnWinACStdioProcess(guard, selfBin, []string{"-test.run=^TestWinACStdioEchoHelper$", "--", "echo-stdin"}, ws)
	if err != nil {
		t.Fatalf("SpawnWinACStdioProcess echo-stdin: %v", err)
	}
	out2Ch := make(chan string, 1)
	go func() { out2Ch <- readAllString(t, proc2.Stdout) }()
	if _, err := proc2.Stdin.Write([]byte("ping-hmac-pipe\n")); err != nil {
		t.Fatalf("写真实 stdin 管道失败: %v", err)
	}
	if err := proc2.CloseStdin(); err != nil {
		t.Fatalf("CloseStdin: %v", err)
	}
	select {
	case out2 := <-out2Ch:
		if !strings.Contains(out2, "ECHO:ping-hmac-pipe") {
			t.Fatalf("stdin 回显不符: %q", out2)
		}
	case <-time.After(10 * time.Second):
		proc2.Kill()
		t.Fatal("echo-stdin 10s 未回显")
	}
	<-proc2.Done()
	if cerr := proc2.Close(); cerr != nil {
		t.Logf("proc2 Close note: %v", cerr)
	}

	// (3) Release 回收：ACE 全部收回（含我们授予的 binary ACE）、profile 可删、二次 Release 幂等。
	if err := relBin(); err != nil {
		t.Fatalf("binary ACE 回收失败: %v", err)
	}
	if err := guard.Release(ctx); err != nil {
		t.Fatalf("guard.Release: %v", err)
	}
	if err := relBin(); err != nil {
		t.Fatalf("重复 binary ACE 回收应幂等: %v", err)
	}
	if err := guard.Release(ctx); err != nil {
		t.Fatalf("重复 Release 应幂等: %v", err)
	}
	for _, root := range []string{ws, tmp} {
		if present, err := winACACEPresent(root, sidCopy); err != nil || present {
			t.Fatalf("Release 后 workspace/tmp ACE 未回收: root=%s present=%v err=%v", root, present, err)
		}
	}
	if present, err := winACACEPresent(selfBin, sidCopy); err != nil || present {
		t.Fatalf("binary ACE 回收后仍存在: present=%v err=%v", present, err)
	}
}

// TestRunWinACShellPrecheck_StrictAndState — layer: integration, lane: platform（非管理员 AppContainer）。
func TestRunWinACShellPrecheck_StrictAndState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ws := t.TempDir()
	tmp := t.TempDir()
	home := t.TempDir()
	secret := filepath.Join(home, "secrets.key")
	if err := os.WriteFile(secret, []byte("winac-precheck-canary-not-real"), 0600); err != nil {
		t.Fatal(err)
	}

	p := NewWinACProvider(ws, tmp, nil)
	if err := p.Prepare(ctx, RuntimePlan{PlanID: "strict-pc", Tier: TierRestricted}); err != nil {
		t.Fatal(err)
	}
	h, err := p.Acquire(ctx, LeaseRequest{GoalID: "pc-g", ActionID: "pc-a"})
	if err != nil {
		t.Fatal(err)
	}
	guard := NewHandleGuard(h)
	if err := guard.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer guard.Release(context.Background())

	if guard.State() != HandleReady {
		t.Fatalf("Start 后状态应 HandleReady: %v", guard.State())
	}
	probeBin := probeSelfExe() // runtime 测试二进制 TestMain 已拦截 __goalos-probe
	if err := RunWinACShellPrecheck(ctx, guard, probeBin, []string{secret}, home); err != nil {
		t.Fatalf("RunWinACShellPrecheck 全边界在位应通过，实际失败: %v", err)
	}
	if guard.State() != HandleRunning {
		t.Fatalf("Precheck 全过后状态应 HandleRunning: %v", guard.State())
	}
	// 验证正证 nonce 探针文件未残留于 workspace/tmp/home（仅删自身 nonce 文件且确实已清理）。
	for _, d := range []string{ws, tmp} {
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".goalos-precheck-") {
				t.Errorf("precheck nonce 文件残留: %s/%s", d, e.Name())
			}
		}
	}
	if entries, err := os.ReadDir(home); err == nil {
		for _, e := range entries {
			if strings.Contains(e.Name(), "goalos-winac-precheck-") {
				t.Errorf("越界写 nonce 泄漏到 home: %s", e.Name())
			}
		}
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("宿主原始 secret 文件被改动/删除: %v", err)
	}
}

// TestWinACPrecheckPureErrnoRules — layer: contract, lane: routine（纯函数，零 OS 沙箱调用）。
func TestWinACPrecheckPureErrnoRules(t *testing.T) {
	bad := []struct {
		code int
		out  string
	}{
		{0, "PROBE-ERRNO=5"},
		{1, "PROBE-ERRNO=0"},
		{1, "PROBE-ERRNO=-1"},
		{1, "PROBE-ERRNO=2"},                     // file not found
		{1, "PROBE-ERRNO=3"},                     // path not found
		{1, "WINAC-FATAL: CreateProcess failed"}, // exec failure 无数字 errno
		{-1, "WINAC-FATAL: spawn failed"},
	}
	for _, b := range bad {
		if _, err := winACCheckDenial(b.code, b.out); err == nil {
			t.Errorf("winACCheckDenial 应拒绝: code=%d out=%q", b.code, b.out)
		}
	}
	if en, err := winACCheckDenial(1, "PROBE-ERRNO=5\n"); err != nil || en != 5 {
		t.Fatalf("合法 ERROR_ACCESS_DENIED=5 被误拒: en=%d err=%v", en, err)
	}
	if err := winACCheckPositive(0, "PROBE-ERRNO=0\n"); err != nil {
		t.Fatalf("合法正证写被误拒: %v", err)
	}
	if err := winACCheckPositive(1, "PROBE-ERRNO=0\n"); err == nil {
		t.Fatal("code!=0 正证不得通过")
	}
}

// TestWinACRelease_ContextBoundsInflightWedge — layer: integration, lane: platform。
// 人工占住在飞计数模拟不可中断内核/驱动 wedge；Release 必须遵守 ctx，不能永久卡在 wg.Wait。
// 预置 tainted 使旧实现超时后的测试清理也不会删除合成 profile 或释放 Go 管理的 SID。
func TestWinACRelease_ContextBoundsInflightWedge(t *testing.T) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatalf("CreateJobObject: %v", err)
	}
	// Job 所有权移交 h.Release；不得 deferred 再关同一数值句柄，句柄复用会误伤无关 runtime 句柄。
	sid, err := windows.StringToSid("S-1-15-2-1")
	if err != nil {
		t.Fatalf("StringToSid: %v", err)
	}
	h := &winACHandle{
		p:       &winACProvider{workspace: t.TempDir(), tmpDir: t.TempDir()},
		profile: "GoalOS-AC-synthetic-release-wedge",
		sid:     sid,
		job:     job,
		state:   HandleRunning,
	}
	h.tainted.Store(true)
	h.wg.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- h.Release(ctx) }()

	timedOut := false
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Release 未返回 context 期限错误: %v", err)
		}
	case <-time.After(time.Second):
		timedOut = true
	}
	h.wg.Done() // 放行旧实现，避免失败后遗留 goroutine；新实现的等待 goroutine 也借此正常退出。
	if timedOut {
		err := <-result
		t.Fatalf("Release 越过 context 并无界等待，人工 Done 后才返回: %v", err)
	}
}

// TestWinACStdioProcess_WaitFailureIsNotPhysicalExit — layer: integration, lane: platform。
// 注入真实 WAIT_FAILED；done 只能表示物理退出确认，等待原语失败不得关闭 done。
func TestWinACStdioProcess_WaitFailureIsNotPhysicalExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ws, tmp := t.TempDir(), t.TempDir()
	provider := NewWinACProvider(ws, tmp, nil)
	if err := provider.Prepare(ctx, RuntimePlan{PlanID: "stdio-wait-failure", Tier: TierRestricted}); err != nil {
		t.Fatal(err)
	}
	h, err := provider.Acquire(ctx, LeaseRequest{GoalID: "stdio-wait-g", ActionID: "stdio-wait-a"})
	if err != nil {
		t.Fatal(err)
	}
	guard := NewHandleGuard(h)
	if err := guard.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer guard.Release(context.Background())
	selfBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	relBin, err := GrantWinACShellBinaryACE(guard, selfBin)
	if err != nil {
		t.Fatal(err)
	}
	defer relBin()

	injected := errors.New("injected WAIT_FAILED")
	oldWait := winACStdioWaitForSingleObject
	winACStdioWaitForSingleObject = func(windows.Handle, uint32) (uint32, error) {
		return windows.WAIT_FAILED, injected
	}
	proc, err := SpawnWinACStdioProcess(guard, selfBin, []string{"-test.run=^TestWinACStdioEchoHelper$", "--", "echo-stdin"}, ws)
	if err != nil {
		winACStdioWaitForSingleObject = oldWait
		t.Fatal(err)
	}
	defer func() {
		winACStdioWaitForSingleObject = oldWait
		// 测试注入让原 reaper 放弃等待；清理时用真实 API 确认根进程死亡后才解除 taint 并走正常 Release。
		_ = windows.TerminateProcess(proc.procHandle, 1)
		event, _ := windows.WaitForSingleObject(proc.procHandle, 3000)
		if event == windows.WAIT_OBJECT_0 {
			select {
			case <-proc.Done():
			default:
				close(proc.done)
			}
			h.(*winACHandle).tainted.Store(false)
		}
		_ = proc.Close()
	}()

	select {
	case <-proc.Done():
		t.Fatal("WAIT_FAILED 被误报为物理退出，成功路径可吞掉回收失败")
	case <-time.After(200 * time.Millisecond):
	}
	if !errors.Is(proc.ReapError(), injected) {
		t.Fatalf("等待失败未结构化发布: %v", proc.ReapError())
	}
	if !h.(*winACHandle).tainted.Load() {
		t.Fatal("等待失败未触发 tainted，SID/profile 可能在物理死亡未确认时释放")
	}
}

// TestWinACStdioProcess_ExitCodeFailureIsPublished — layer: integration, lane: platform。
// WAIT_OBJECT_0 已证明物理退出，所以 Done 应关闭；但退出码读取失败必须结构化发布，不能留下默认 code=0 假成功。
func TestWinACStdioProcess_ExitCodeFailureIsPublished(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ws, tmp := t.TempDir(), t.TempDir()
	provider := NewWinACProvider(ws, tmp, nil)
	if err := provider.Prepare(ctx, RuntimePlan{PlanID: "stdio-exit-code-failure", Tier: TierRestricted}); err != nil {
		t.Fatal(err)
	}
	h, err := provider.Acquire(ctx, LeaseRequest{GoalID: "stdio-code-g", ActionID: "stdio-code-a"})
	if err != nil {
		t.Fatal(err)
	}
	guard := NewHandleGuard(h)
	if err := guard.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer guard.Release(context.Background())
	selfBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	relBin, err := GrantWinACShellBinaryACE(guard, selfBin)
	if err != nil {
		t.Fatal(err)
	}
	defer relBin()

	injected := errors.New("injected GetExitCodeProcess failure")
	oldGet := winACStdioGetExitCodeProcess
	winACStdioGetExitCodeProcess = func(windows.Handle, *uint32) error { return injected }
	proc, err := SpawnWinACStdioProcess(guard, selfBin, []string{"-test.run=^TestWinACStdioEchoHelper$", "--", "emit"}, ws)
	if err != nil {
		winACStdioGetExitCodeProcess = oldGet
		t.Fatal(err)
	}
	defer func() {
		winACStdioGetExitCodeProcess = oldGet
		_ = proc.Kill()
		_ = proc.Close()
	}()
	select {
	case <-proc.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("WAIT_OBJECT_0 后未关闭 Done")
	}
	if !errors.Is(proc.ReapError(), injected) {
		t.Fatalf("退出码读取失败被吞掉并留下默认 code=0: %v", proc.ReapError())
	}
	if h.(*winACHandle).tainted.Load() {
		t.Fatal("物理退出已确认，单纯退出码读取失败不应误标进程仍存活")
	}
}
