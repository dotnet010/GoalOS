//go:build windows

package main

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestBuildShellCommandSuspendedForInnerJob — layer: contract, lane: routine。
// 根 cmd 必须挂起创建，afterStart 先入 inner Job 再恢复，消除先运行后绑定竞态。
func TestBuildShellCommandSuspendedForInnerJob(t *testing.T) {
	cmd := buildShellCommand("exit 0")
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&windows.CREATE_SUSPENDED == 0 {
		t.Fatalf("cmd.exe 未以 CREATE_SUSPENDED 创建，inner Job 存在启动竞态: %+v", cmd.SysProcAttr)
	}
}

// TestShellTreeGuardKillBeforeJobAssignmentReapsSuspendedRoot — layer: integration, lane: routine。
// OpenProcess/AssignProcessToJobObject 失败时根仍在空 Job 外；TerminateJobObject 成功不能代替杀根。
func TestShellTreeGuardKillBeforeJobAssignmentReapsSuspendedRoot(t *testing.T) {
	cmd := buildShellCommand("exit 0")
	guard := &shellTreeGuard{}
	if err := guard.setup(cmd); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.close() }()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if err := guard.kill(cmd); err != nil {
		t.Fatalf("未入 Job 的挂起根进程回退终止失败: %v", err)
	}
	select {
	case <-done:
		// 退出码非零是预期；本断言要求根已被终止并回收。
	case <-time.After(500 * time.Millisecond):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("空 Job 终止成功但挂起根进程仍存活；入 Job 前失败路径缺少根回退")
	}
}
