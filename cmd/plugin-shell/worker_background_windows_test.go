//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWorker_BackgroundChildQuickSuccessAndJobCleanup — layer: integration, lane: routine。
// 验证 cmd.exe 根进程正常完成后：
//   - worker 不将后台孙进程持有管道导致的 EOF 延迟/ErrWaitDelay 映射为 failure；
//   - 在等管道 EOF 前清理残留 Job 成员（guard.close），后台延迟写文件不发生。
func TestWorker_BackgroundChildQuickSuccessAndJobCleanup(t *testing.T) {
	ws := t.TempDir()
	leakFile := filepath.Join(ws, "bg-late-leak.txt")
	self := os.Args[0]
	// start /b 拉起后台孙进程（继承 stdout/stderr 管道与 WinAC Job），根 cmd 立即 echo bg-ok 退出。
	command := `start "" /b "` + self + `" -test.run=^TestWorkerUnitHelperProcess$ -- late-write "` + leakFile + `" & echo bg-ok`
	start := time.Now()
	resp := executeWorkerCommand(workerRequest{
		Type: "run", ActionID: "w-bg-win", Command: command,
		Workspace: ws, Tmp: t.TempDir(), TimeoutMs: 10000,
	})
	elapsed := time.Since(start)
	t.Logf("background child resp after %v: status=%s out=%q err=%q", elapsed, resp.Status, resp.Output, resp.Error)
	if resp.Status != "success" || resp.ActionID != "w-bg-win" {
		t.Fatalf("根进程正常退出应返回 success（不得把 ErrWaitDelay/管道未 EOF 映射为失败）: %+v", resp)
	}
	if !strings.Contains(resp.Output, "bg-ok") {
		t.Fatalf("stdout 应包含根命令输出 bg-ok: %q", resp.Output)
	}
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("后台孙进程返回过慢（%v >= 2.5s，疑似等管道 EOF 或 WaitDelay）", elapsed)
	}
	time.Sleep(3500 * time.Millisecond) // 超过 late-write 的 3s 写入时点
	if _, err := os.Stat(leakFile); !os.IsNotExist(err) {
		t.Fatalf("根命令正常完成后残留后台 Job 成员未被清理（lateFile 已写入）: stat=%v", err)
	}
}
