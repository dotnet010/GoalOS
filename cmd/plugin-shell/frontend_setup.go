package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/goalos/goalos/internal/execsafe"
)

func defaultTmpDir(workspace string) string {
	return filepath.Join(workspace, ".goalos-tmp")
}

// newWorkerProcessCommand 只构造命令，不创建管道或进程，也不提前占用 stdio。
// 环境为显式非 secret 白名单（workerBaseEnv）——不含 sessionToken。
func newWorkerProcessCommand(selfExe string) *exec.Cmd {
	cmd := exec.Command(selfExe, workerMarker)
	cmd.Env = workerBaseEnv()
	cmd.SysProcAttr = workerSpawnSysProcAttr()
	return cmd
}

// spawnWorkerProcess 拉起 shell worker 子进程（必须在 seccomp Apply 之前调用）。
func spawnWorkerProcess() (cmd *exec.Cmd, stdin io.WriteCloser, stdout io.ReadCloser, err error) {
	selfExe, err := os.Executable()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve plugin self executable: %w", err)
	}
	if resolved, rerr := filepath.EvalSymlinks(selfExe); rerr == nil {
		selfExe = resolved
	}
	cmd = newWorkerProcessCommand(selfExe)

	stdin, err = cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("worker stdin pipe: %w", err)
	}
	stdout, err = cmd.StdoutPipe()
	if err != nil {
		if cerr := stdin.Close(); cerr != nil {
			return nil, nil, nil, fmt.Errorf("worker stdout pipe: %w (stdin close also failed: %v)", err, cerr)
		}
		return nil, nil, nil, fmt.Errorf("worker stdout pipe: %w", err)
	}
	if err := execsafe.Start(cmd); err != nil {
		// os/exec 在 Start 失败时会自行关闭 StdinPipe/StdoutPipe——重复 Close 只产生 os.ErrClosed 噪声。
		if cerr := stdin.Close(); cerr != nil && !errors.Is(cerr, os.ErrClosed) {
			return nil, nil, nil, fmt.Errorf("worker start: %w (stdin close failed: %v)", err, cerr)
		}
		if cerr := stdout.Close(); cerr != nil && !errors.Is(cerr, os.ErrClosed) {
			return nil, nil, nil, fmt.Errorf("worker start: %w (stdout close failed: %v)", err, cerr)
		}
		return nil, nil, nil, fmt.Errorf("worker start: %w", err)
	}
	// 不在前端调用 cmd.Wait()（Linux 前端 Apply seccomp 后 wait4 不在白名单——调用即被 kill；
	// worker 生命周期由关闭 stdin 管道 EOF + Pdeathsig + 外层 bwrap pidns/WinAC Job 共同保证回收）。
	return cmd, stdin, stdout, nil
}
