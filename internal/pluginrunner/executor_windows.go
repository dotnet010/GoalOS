//go:build windows

// Package pluginrunner — Windows 子进程安全加固（WinAC AppContainer 承载，零裸跑回退）。
//
// 旧实现问题（round41 清除）：
//   - sanitizeChildProcess 把「当前进程（daemon/测试进程自身）」塞进 KILL_ON_JOB_CLOSE Job 并泄漏句柄——
//     既可能误杀父进程本身，又根本没有隔离新插件子进程；错误分支还写 `fallback: no isolation`。
//   - 插件直接以普通用户身份裸跑在宿主机上（无 AppContainer、无 fs ACL 边界、无网络 capability 禁闭）。
//
// 现实现：Execute 的插件子进程一律在 internal/runtime WinAC Provider + HandleGuard 内以真实 stdin/stdout
// 管道 + 独立 stderr 管道（HANDLE_LIST 白名单）拉起；Precheck 数字 errno 边界实证不过即 fail-closed。
package pluginrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	goalosruntime "github.com/goalos/goalos/internal/runtime"
)

// sanitizeChildProcess 仅设置 headless 子进程窗口属性（沙箱隔离由外层 WinAC 句柄/Job 保证）。
// 绝不把当前进程加入 Job Object，也不存在 fallback: no isolation 分支。
func sanitizeChildProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
}

// normalizePluginTmpDir Windows 下把 pluginrunner 默认传入的 `/tmp/goalos/<action>`（无盘符非绝对路径）
// 归一到真实 %TEMP%/goalos/<base>——绝不写盘符根 C:\tmp。
func normalizePluginTmpDir(tmpDir string) string {
	base := ""
	if strings.TrimSpace(tmpDir) != "" {
		// 统一斜杠后取末段（兼容 `/tmp/goalos/<id>` 与 `C:\...\tmp` 两种输入）。
		norm := filepath.ToSlash(tmpDir)
		norm = strings.TrimSuffix(norm, "/")
		if idx := strings.LastIndexByte(norm, '/'); idx >= 0 {
			base = norm[idx+1:]
		} else {
			base = norm
		}
	}
	if base == "" || base == "." || base == ".." {
		nonce, err := randomNonceHex()
		if err != nil {
			nonce = fmt.Sprint(time.Now().UnixNano())
		}
		base = "action-" + nonce
	}
	return filepath.Join(os.TempDir(), "goalos", base)
}

// startSandboxedPlugin 在 WinAC AppContainer 内拉起插件进程（Provider/HandleGuard 生命周期 + 真实 HMAC 管道）。
func startSandboxedPlugin(cfg ExecConfig, actionID string, shellPlugin bool) (*pluginProcess, error) {
	binAbs, err := filepath.Abs(cfg.BinaryPath)
	if err != nil {
		return nil, fmt.Errorf("winac: BinaryPath 绝对化失败: %w", err)
	}
	binHost, err := filepath.EvalSymlinks(binAbs)
	if err != nil {
		return nil, fmt.Errorf("winac: 插件二进制不存在: %w", err)
	}
	if fi, err := os.Stat(binHost); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("winac: 插件二进制非普通文件: %s err=%v", binHost, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	p := goalosruntime.NewWinACProvider(cfg.WorkDir, cfg.TmpDir, nil)
	if err := p.Prepare(ctx, goalosruntime.RuntimePlan{PlanID: "plugin-shell", Tier: goalosruntime.TierRestricted}); err != nil {
		return nil, fmt.Errorf("winac Prepare 失败（fail-closed 禁止裸跑）: %w", err)
	}
	leaseID := actionID
	if leaseID == "" {
		leaseID = "action"
	}
	h, err := p.Acquire(ctx, goalosruntime.LeaseRequest{GoalID: leaseID, ActionID: leaseID})
	if err != nil {
		return nil, fmt.Errorf("winac Acquire 失败（fail-closed 禁止裸跑）: %w", err)
	}
	guard := goalosruntime.NewHandleGuard(h)

	var binOnce sync.Once
	var binRelease func() error
	binCleanup := func() error {
		var out error
		binOnce.Do(func() {
			if binRelease != nil {
				out = binRelease()
			}
		})
		return out
	}
	releaseGuard := func() error {
		// 先回收我们授予的 binary RX ACE（必须在 FreeSid 之前），再 Release guard（关 Job/收 ws&tmp ACE/删 profile/FreeSid）。
		var rerr error
		if berr := binCleanup(); berr != nil {
			rerr = berr
		}
		rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rcancel()
		if err := guard.Release(rctx); err != nil {
			if rerr != nil {
				return fmt.Errorf("%v; %w", rerr, err)
			}
			return err
		}
		return rerr
	}
	cleanupOnErr := func(cause error) (*pluginProcess, error) {
		if rerr := releaseGuard(); rerr != nil {
			return nil, fmt.Errorf("%w（另 Release 部分失败: %v）", cause, rerr)
		}
		return nil, cause
	}

	if err := guard.Start(ctx); err != nil {
		return cleanupOnErr(fmt.Errorf("winac Start 失败（fail-closed）: %w", err))
	}
	// 插件前端在 AC 内用自身 AppContainer token 拉起 worker（os.Executable()）——必须授予二进制 RX 权限，
	// 否则 worker CreateProcess 报 Access is denied（R-1653 启动/运行 token 分离边界实测约束）。
	relBin, gerr := goalosruntime.GrantWinACShellBinaryACE(guard, binHost)
	if gerr != nil {
		return cleanupOnErr(fmt.Errorf("授予插件二进制 AppContainer RX 权限失败（fail-closed）: %w", gerr))
	}
	binRelease = relBin

	home, herr := os.UserHomeDir()
	if herr != nil || home == "" {
		return cleanupOnErr(fmt.Errorf("winac: 解析用户 home 失败: %w", herr))
	}
	homeCanon := home
	if resolved, rerr := filepath.EvalSymlinks(home); rerr == nil {
		homeCanon = resolved
	}
	outsideDir := home
	// 确保越界写负证目标目录确实在工作区之外（父目录存在但 AppContainer 未授权）。
	if strings.EqualFold(filepath.Clean(outsideDir), filepath.Clean(cfg.WorkDir)) ||
		strings.HasPrefix(strings.ToLower(filepath.Clean(outsideDir)), strings.ToLower(filepath.Clean(cfg.WorkDir))+string(filepath.Separator)) {
		outsideDir = filepath.Dir(cfg.WorkDir)
	}
	if shellPlugin {
		secrets := collectSecretCandidates(homeCanon)
		if err := goalosruntime.RunWinACShellPrecheck(ctx, guard, binHost, secrets, outsideDir); err != nil {
			return cleanupOnErr(fmt.Errorf("winac Precheck 未通过（fail-closed 禁止裸跑）: %w", err))
		}
	}

	// 经模块唯一 exec.Command 构造入口规范化 Path 与 Args（R-1086-3 单源构造，WinAC CreateProcess 侧落参）。
	pluginCmd := newPluginCommand(binHost, cfg.Args...)
	proc, err := goalosruntime.SpawnWinACStdioProcess(guard, pluginCmd.Path, pluginCmd.Args[1:], cfg.WorkDir)
	if err != nil {
		return cleanupOnErr(fmt.Errorf("winac 拉起插件交互进程失败（fail-closed）: %w", err))
	}

	// stderr 独立实时排空到有界缓冲——绝不并入 HMAC stdout，也绝不因 stderr 管道写满而卡死插件。
	stderrBuf := newSafeBuffer(maxStderrTailBytes)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		if _, cerr := io.Copy(stderrBuf, proc.Stderr); cerr != nil {
			log.Printf("[executor] winac stderr drain finished: %v", cerr)
		}
	}()

	abortFn := func() {
		if err := proc.Kill(); err != nil {
			select {
			case <-proc.Done():
			default:
				log.Printf("[executor] winac Kill warning: %v", err)
			}
		}
	}

	cleanupErrCh := make(chan error, 1)
	closeFn := func() {
		// releaseGuard 先收 binary RX ACE（在 FreeSid 前），再关 Job（KILL_ON_JOB_CLOSE 内核级绞杀全部子孙）、
		// 等在飞计数、收 workspace/tmp ACE、删一次性 profile、FreeSid。
		var cleanupErrors []error
		t0 := time.Now()
		if rerr := releaseGuard(); rerr != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("winac Release: %w", rerr))
		}
		t1 := time.Now()
		select {
		case <-proc.Done():
		case <-time.After(5 * time.Second):
			cleanupErrors = append(cleanupErrors, fmt.Errorf("winac process reaper did not finish within 5s"))
		}
		t2 := time.Now()
		select {
		case <-stderrDone:
		case <-time.After(3 * time.Second):
			cleanupErrors = append(cleanupErrors, fmt.Errorf("winac stderr drain did not finish within 3s"))
		}
		t3 := time.Now()
		if t3.Sub(t0) > 500*time.Millisecond {
			log.Printf("[executor] winac close phase timings: release=%v waitDone=%v stderrDrain=%v", t1.Sub(t0), t2.Sub(t1), t3.Sub(t2))
		}
		if cerr := proc.Close(); cerr != nil && !errors.Is(cerr, os.ErrClosed) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("winac proc Close: %w", cerr))
		}
		if s := stderrBuf.String(); s != "" {
			log.Printf("[executor] winac plugin stderr tail: %s", s)
		}
		if err := errors.Join(cleanupErrors...); err != nil {
			log.Printf("[executor] winac resource cleanup failed: %v", err)
			cleanupErrCh <- fmt.Errorf("executor: Windows sandbox resource cleanup failed: %w", err)
		}
	}

	return &pluginProcess{
		stdin:      proc.Stdin,
		stdout:     proc.Stdout,
		done:       proc.Done(),
		cleanupErr: cleanupErrCh,
		reapErrFn:  proc.ReapError,
		abortFn:    abortFn,
		closeFn:    closeFn,
	}, nil
}
