//go:build !linux && !windows

package main

import (
	"fmt"
	"os/exec"
)

// shellTreeGuard 在非 Linux/Windows 上没有可靠的进程树 containment。
// Darwin executor 已在插件入口拒绝 shell；这里继续纵深 fail-closed，绝不以回收后的数值 PGID 清理伪装可用。
type shellTreeGuard struct{}

func (g *shellTreeGuard) setup(cmd *exec.Cmd) error {
	return fmt.Errorf("shell process-tree containment is unsupported on this platform")
}

func (g *shellTreeGuard) afterStart(cmd *exec.Cmd) error {
	return fmt.Errorf("shell process-tree containment is unsupported on this platform")
}

func (g *shellTreeGuard) kill(cmd *exec.Cmd) error {
	return fmt.Errorf("shell process-tree containment is unsupported on this platform")
}

func (g *shellTreeGuard) reap(cmd *exec.Cmd) (rootErr, cleanupErr error) {
	return fmt.Errorf("shell process-tree containment is unsupported on this platform"), nil
}

func (g *shellTreeGuard) close() error { return nil }
