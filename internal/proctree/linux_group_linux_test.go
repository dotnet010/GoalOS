//go:build linux

package proctree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestLinuxGroupReapCleansBackgroundBeforeWait — layer: integration, lane: routine。
// 根进程自然退出后，后台后代必须在 Wait 回收根 PID/PGID 前被清理。
func TestLinuxGroupReapCleansBackgroundBeforeWait(t *testing.T) {
	lateFile := filepath.Join(t.TempDir(), "late-write")
	cmd := exec.Command("sh", "-c", "(sleep 1; printf leaked > "+strconv.Quote(lateFile)+") &")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	group := NewLinuxGroup(cmd)
	rootErr, cleanupErr := group.Reap()
	if rootErr != nil || cleanupErr != nil {
		t.Fatalf("Reap rootErr=%v cleanupErr=%v", rootErr, cleanupErr)
	}
	// A short-lived negative-control descendant needs no unsafe post-Wait kill:
	// in the broken ordering it writes and exits; in the fixed ordering it never writes.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(lateFile); err == nil {
			t.Fatalf("根进程回收前未清理后台后代，late file 已写入: %s", lateFile)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestLinuxGroup_ReapOrderingAndPostReapKill — layer: unit, lane: routine。
// 精确核验 kill 位于 zombie 等待之后、Wait 之前，并拒绝回收后的数值 PGID 信号。
func TestLinuxGroup_ReapOrderingAndPostReapKill(t *testing.T) {
	cmd := exec.Command("unused")
	cmd.Process = &os.Process{Pid: 4242}
	group := NewLinuxGroup(cmd)
	rootZombie, waited := false, false
	killCalls := 0
	group.waitForExit = func(int) error {
		rootZombie = true
		return nil
	}
	group.killGroup = func(int) error {
		killCalls++
		if !rootZombie {
			t.Error("进程组清理发生在根进程成为 zombie 之前")
		}
		if waited {
			t.Error("CRITICAL: Wait 回收根进程后仍发送数值 PGID 信号")
		}
		return nil
	}
	group.wait = func() error {
		waited = true
		if killCalls != 1 {
			t.Errorf("Wait 前进程组清理次数=%d，希望恰好 1", killCalls)
		}
		return errors.New("root exit fixture")
	}
	rootErr, cleanupErr := group.Reap()
	if rootErr == nil || rootErr.Error() != "root exit fixture" || cleanupErr != nil {
		t.Fatalf("Reap rootErr=%v cleanupErr=%v", rootErr, cleanupErr)
	}
	if !waited || killCalls != 1 {
		t.Fatalf("回收顺序不完整: waited=%v killCalls=%d", waited, killCalls)
	}
	if err := group.Kill(); err != nil {
		t.Fatalf("回收后的幂等 Kill 不应报错: %v", err)
	}
	if killCalls != 1 {
		t.Fatalf("回收后 Kill 再次发送组信号: killCalls=%d", killCalls)
	}
}

// TestLinuxGroup_WaitidFailureForbidsNumericGroupKill — layer: unit, lane: routine。
// 无法证明根 PID 仍被占用时必须保留错误并禁止按数值 PGID 清理。
func TestLinuxGroup_WaitidFailureForbidsNumericGroupKill(t *testing.T) {
	cmd := exec.Command("unused")
	cmd.Process = &os.Process{Pid: 4242}
	group := NewLinuxGroup(cmd)
	group.waitForExit = func(int) error { return syscall.ECHILD }
	group.killGroup = func(int) error {
		t.Error("waitid 失败后不得冒险发送数值 PGID 信号")
		return nil
	}
	group.wait = func() error { return nil }
	_, cleanupErr := group.Reap()
	if !errors.Is(cleanupErr, syscall.ECHILD) {
		t.Fatalf("waitid 错误必须进入 cleanupErr: %v", cleanupErr)
	}
	if err := group.Kill(); err != nil {
		t.Fatalf("封存的组 Kill 应幂等: %v", err)
	}
}
