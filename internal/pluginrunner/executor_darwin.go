//go:build darwin

// Package pluginrunner — macOS 非 shell 插件的 Seatbelt 沙箱路径。
// round41 复审确认：PPID 快照无法覆盖脱管后代，数值 PID/PGID 还存在复用竞态。
// 在具备可靠内核级进程树 containment 前，Darwin shell 明确 fail-closed；不交付晚写保证假象。
package pluginrunner

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/goalos/goalos/internal/sandbox"
)

// normalizePluginTmpDir darwin 临时目录归一（空则使用系统临时目录下独立子目录）。
func normalizePluginTmpDir(tmpDir string) string {
	if tmpDir != "" {
		return tmpDir
	}
	return filepath.Join(os.TempDir(), "goalos", fmt.Sprint(time.Now().UnixNano()))
}

// startSandboxedPlugin 通过 sandbox-exec 拉起非 shell 插件；shell 在当前 Darwin 承载上明确不支持。
func startSandboxedPlugin(cfg ExecConfig, _ string, shellPlugin bool) (*pluginProcess, error) {
	if shellPlugin {
		return nil, fmt.Errorf("executor: Darwin shell execution is not supported: kernel-verified process-tree containment is unavailable")
	}
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		return nil, fmt.Errorf("sandbox-exec 不可用——fail-closed 禁止裸跑: %w", err)
	}
	ws := cfg.WorkDir
	tmp := cfg.TmpDir
	if ws == "" {
		return nil, fmt.Errorf("workspace 为空")
	}
	homeDir, homeErr := os.UserHomeDir()
	launch, err := canonicalizeDarwinSeatbeltLaunch(ws, tmp, homeDir, cfg.BinaryPath, homeErr)
	if err != nil {
		return nil, fmt.Errorf("executor: Darwin Seatbelt 路径规范化失败（fail-closed）: %w", err)
	}
	ws, tmp, cfg.BinaryPath = launch.workspace, launch.tmpDir, launch.binary

	profile := sandbox.RestrictedSeatbeltProfile()
	profilePath := filepath.Join(tmp, "goalos-seatbelt-"+fmt.Sprint(time.Now().UnixNano())+".sb")
	if err := os.WriteFile(profilePath, []byte(profile), 0o600); err != nil {
		return nil, fmt.Errorf("写 Seatbelt profile 失败: %w", err)
	}
	removeProfile := func() error {
		if err := os.Remove(profilePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("darwin seatbelt profile cleanup: %w", err)
		}
		return nil
	}
	removeProfileOnError := func() {
		if err := removeProfile(); err != nil {
			log.Printf("[executor] %v", err)
		}
	}

	args := launch.args(profilePath, cfg.Args)

	cmd := newPluginCommand("/usr/bin/sandbox-exec", args...)
	cmd.Dir = ws
	cmd.Env = append(childEnv(ExecConfig{WorkDir: ws, TmpDir: tmp}), "GOALOS_PLUGIN_SANDBOX=seatbelt")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		removeProfileOnError()
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		if cerr := stdinPipe.Close(); cerr != nil {
			log.Printf("[executor] darwin stdin close: %v", cerr)
		}
		removeProfileOnError()
		return nil, err
	}
	stderrBuf := newSafeBuffer(maxStderrTailBytes)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		if cerr := stdinPipe.Close(); cerr != nil {
			log.Printf("[executor] darwin stdin close: %v", cerr)
		}
		if cerr := stdoutPipe.Close(); cerr != nil {
			log.Printf("[executor] darwin stdout close: %v", cerr)
		}
		removeProfileOnError()
		return nil, fmt.Errorf("sandbox-exec 启动失败: %w", err)
	}
	done := make(chan struct{})
	cleanupErrCh := make(chan error, 2) // reaper 与 closeFn 各最多一条
	go func() {
		werr := cmd.Wait()
		deliverProcessReapOutcome("Darwin", cleanupErrCh, werr, nil)
		close(done)
	}()

	// 非 shell 基线 deny process-fork，不存在需要按快照追踪的插件后代。
	// done 后绝不按旧数值 PID/PGID 再发信号；os.Process 同步 Wait 状态，避免 PID 复用误杀。
	killRoot := func() {
		select {
		case <-done:
			return
		default:
		}
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			log.Printf("[executor] darwin kill root warning: %v", err)
		}
	}
	closeFn := func() {
		var cleanupErrors []error
		if err := stdinPipe.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("darwin close stdin: %w", err))
		}
		killRoot()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			cleanupErrors = append(cleanupErrors, fmt.Errorf("darwin sandbox-exec reaping was not confirmed within 3s"))
		}
		if err := stdoutPipe.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("darwin close stdout: %w", err))
		}
		if err := removeProfile(); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if err := errors.Join(cleanupErrors...); err != nil {
			cleanupErrCh <- fmt.Errorf("executor: Darwin plugin resource cleanup failed: %w", err)
		}
	}
	return &pluginProcess{stdin: stdinPipe, stdout: stdoutPipe, done: done, cleanupErr: cleanupErrCh, abortFn: killRoot, closeFn: closeFn}, nil
}
