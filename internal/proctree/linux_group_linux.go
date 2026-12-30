//go:build linux

// Package proctree owns the lifetime boundary of a Linux child process group.
// A numeric PGID may be reused after the group leader is reaped, so no caller
// may signal the group after Wait has released that leader.
package proctree

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

const linuxWaitidPID = 1 // P_PID

// linuxSiginfo 只提供内核要求的 128 字节存储；退出状态由随后的 cmd.Wait 读取。
// 不解析 sigchld union，避免不同 Linux 架构的对齐差异。
type linuxSiginfo struct {
	Raw [128]byte
}

func waitForLinuxRootExit(pid int) error {
	for {
		var info linuxSiginfo
		_, _, errno := syscall.Syscall6(
			syscall.SYS_WAITID,
			linuxWaitidPID,
			uintptr(pid),
			uintptr(unsafe.Pointer(&info)),
			uintptr(syscall.WEXITED|syscall.WNOWAIT),
			0,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return fmt.Errorf("waitid(P_PID, %d, WEXITED|WNOWAIT): %w", pid, errno)
		}
		return nil
	}
}

// LinuxGroup coordinates termination and reaping for one Setpgid child.
// The function fields are deterministic test seams; production uses OS calls.
type LinuxGroup struct {
	cmd *exec.Cmd

	mu     sync.Mutex
	sealed bool

	waitForExit func(int) error
	wait        func() error
	killGroup   func(int) error
}

func NewLinuxGroup(cmd *exec.Cmd) *LinuxGroup {
	g := &LinuxGroup{cmd: cmd}
	g.waitForExit = waitForLinuxRootExit
	g.wait = cmd.Wait
	g.killGroup = func(pgid int) error {
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("kill process group %d: %w", pgid, err)
		}
		return nil
	}
	return g
}

// Kill terminates the group only while its leader remains unreaped. Once the
// reaper has sealed the lifecycle, a numeric PGID signal is forbidden.
func (g *LinuxGroup) Kill() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sealed {
		return nil
	}
	if g.cmd == nil || g.cmd.Process == nil || g.cmd.Process.Pid <= 1 {
		return fmt.Errorf("invalid Linux process-group leader")
	}
	return g.killGroup(g.cmd.Process.Pid)
}

// Reap first waits for the root to become an unreaped zombie. Its PID and PGID
// therefore remain allocated while the group is killed; only then does Wait
// release the leader. Any waitid uncertainty seals the group without a numeric
// PGID signal and is returned to the caller.
func (g *LinuxGroup) Reap() (rootErr, cleanupErr error) {
	if g.cmd == nil || g.cmd.Process == nil || g.cmd.Process.Pid <= 1 {
		g.mu.Lock()
		g.sealed = true
		g.mu.Unlock()
		return fmt.Errorf("invalid Linux process-group leader"), nil
	}
	pid := g.cmd.Process.Pid
	if err := g.waitForExit(pid); err != nil {
		g.mu.Lock()
		g.sealed = true
		g.mu.Unlock()
		rootErr = g.wait()
		return rootErr, err
	}

	g.mu.Lock()
	if !g.sealed {
		cleanupErr = g.killGroup(pid)
	}
	g.sealed = true
	g.mu.Unlock()
	rootErr = g.wait()
	return rootErr, cleanupErr
}
