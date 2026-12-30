//go:build linux

package main

import (
	"fmt"
	"os/exec"
	"syscall"

	"github.com/goalos/goalos/internal/proctree"
)

// shellTreeGuard Linux shell 进程组绞杀器（Setpgid 独立进程组 + Pdeathsig 父死子亡）。
// 数值 PGID 只能由 proctree.LinuxGroup 在根进程回收前使用。
type shellTreeGuard struct {
	group  *proctree.LinuxGroup
	closed bool
}

func (g *shellTreeGuard) setup(cmd *exec.Cmd) error {
	if cmd == nil {
		return fmt.Errorf("nil shell cmd")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	return nil
}

func (g *shellTreeGuard) afterStart(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 {
		return fmt.Errorf("shell process not started")
	}
	g.group = proctree.NewLinuxGroup(cmd)
	return nil
}

func (g *shellTreeGuard) kill(cmd *exec.Cmd) error {
	if g.group == nil {
		return fmt.Errorf("shell process group is unavailable")
	}
	return g.group.Kill()
}

func (g *shellTreeGuard) reap(cmd *exec.Cmd) (rootErr, cleanupErr error) {
	if g.group == nil {
		return fmt.Errorf("shell process group is unavailable"), nil
	}
	return g.group.Reap()
}

// close 不再按数值 PGID 发信号；正常退出和超时的树清理由 reap/kill 在回收前完成。
func (g *shellTreeGuard) close() error {
	g.closed = true
	return nil
}
