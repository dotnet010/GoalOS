package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// disabledKillGuard 负控守卫：委托真实 guard 的 setup/afterStart，但关闭 guard.kill 与 close 清理，
// 模拟进程树绞杀器失效——用于证明超时测试的 lateFile 断言真正由 guard.kill 守护而非路径/ACL 侥幸。
type disabledKillGuard struct {
	inner shellTreeGuardAPI
}

func (g *disabledKillGuard) setup(cmd *exec.Cmd) error      { return g.inner.setup(cmd) }
func (g *disabledKillGuard) afterStart(cmd *exec.Cmd) error { return g.inner.afterStart(cmd) }
func (g *disabledKillGuard) kill(cmd *exec.Cmd) error       { return nil }
func (g *disabledKillGuard) close() error                   { return nil }
func (g *disabledKillGuard) reap(cmd *exec.Cmd) (error, error) {
	// 负控刻意保留旧的“Wait 前不清树”语义；短寿命后代写文件后自行退出，避免测试后再按数值 PGID 清理。
	return cmd.Wait(), nil
}

// TestWorker_TimeoutDisabledGuardKillNegativeControl — layer: integration, lane: routine。
// 负控流程（可重复自证，不在常规套件留下假失败）：
//  1. 关闭 guard.kill 与回收前清理：短寿命孙进程在超时后写入 lateFile（若改回正向断言必 FAIL）；
//  2. 负控后代写完自行退出，绝不在根回收后按数值 PGID 清理；
//  3. 恢复真实 guard.kill：同一正向超时断言通过且 lateFile 不再产生。
func TestWorker_TimeoutDisabledGuardKillNegativeControl(t *testing.T) {
	ws := t.TempDir()
	negLate := filepath.Join(ws, "late-negative-control.txt")

	inner := &shellTreeGuard{}
	defer func() { _ = inner.close() }() // Windows 释放 Job handle；Linux close 不再按数值 PGID 发信号。
	negResp := executeWorkerCommandWithGuard(workerRequest{
		Type: "run", ActionID: "w-neg-kill", Command: helperShellCmd("spawn-tree-short", negLate),
		Workspace: ws, Tmp: t.TempDir(), TimeoutMs: 700,
	}, &disabledKillGuard{inner: inner})

	// 负控期间 Worker 报告 timeout，但孙进程未被 guard.kill 杀掉，随后写文件并自行退出。
	fi, statErr := os.Stat(negLate)
	if statErr != nil || fi.Size() == 0 {
		t.Fatalf("负控失效：关闭 guard.kill 后 lateFile 未被写入（测试夹具无判别力）: statErr=%v resp=%+v", statErr, negResp)
	}
	// 负控的 helper parent 必须等待短寿命 child 并走到自身退出边界，不得在测试后继续睡眠泄漏。
	if _, err := os.Stat(negLate + ".parent-exited"); err != nil {
		t.Fatalf("负控 helper parent 未确认退出，测试留下后台进程: %v", err)
	}

	// 恢复真实 guard.kill 后，正向超时断言必须成立。
	posLate := filepath.Join(ws, "late-restored-positive.txt")
	posResp := executeWorkerCommand(workerRequest{
		Type: "run", ActionID: "w-pos-kill", Command: helperShellCmd("spawn-tree", posLate),
		Workspace: ws, Tmp: t.TempDir(), TimeoutMs: 700,
	})
	if posResp.Status != "failure" || !strings.Contains(posResp.Error, "command timeout after 700ms") {
		t.Fatalf("恢复 guard.kill 后应返回精确 worker 超时结果: %+v", posResp)
	}
	time.Sleep(3500 * time.Millisecond)
	if _, err := os.Stat(posLate); !os.IsNotExist(err) {
		t.Fatalf("恢复 guard.kill 后孙进程仍写入 lateFile: stat=%v", err)
	}
}

// injectedFailureGuard 在真实 OS 清理之后注入错误，核验错误报告而不遗留进程。
type injectedFailureGuard struct {
	inner     shellTreeGuardAPI
	failKill  bool
	failClose bool
}

func (g *injectedFailureGuard) setup(cmd *exec.Cmd) error      { return g.inner.setup(cmd) }
func (g *injectedFailureGuard) afterStart(cmd *exec.Cmd) error { return g.inner.afterStart(cmd) }
func (g *injectedFailureGuard) reap(cmd *exec.Cmd) (error, error) {
	return g.inner.reap(cmd)
}
func (g *injectedFailureGuard) kill(cmd *exec.Cmd) error {
	err := g.inner.kill(cmd)
	if g.failKill {
		err = errors.Join(err, errors.New("injected kill failure"))
	}
	return err
}
func (g *injectedFailureGuard) close() error {
	err := g.inner.close()
	if g.failClose {
		err = errors.Join(err, errors.New("injected close failure"))
	}
	return err
}

// TestWorker_TimeoutTerminationFailureIsNotReportedKilled — layer: integration, lane: routine。
func TestWorker_TimeoutTerminationFailureIsNotReportedKilled(t *testing.T) {
	resp := executeWorkerCommandWithGuard(workerRequest{
		Type: "run", ActionID: "w-kill-error", Command: helperShellCmd("spawn-tree", filepath.Join(t.TempDir(), "late")),
		Workspace: t.TempDir(), Tmp: t.TempDir(), TimeoutMs: 700,
	}, &injectedFailureGuard{inner: &shellTreeGuard{}, failKill: true})
	if resp.Status != "failure" || !strings.Contains(resp.Error, "process tree termination failed") || !strings.Contains(resp.Error, "injected kill failure") {
		t.Fatalf("kill 错误未进入结构化超时结果: %+v", resp)
	}
	if strings.Contains(resp.Error, "(process tree killed)") {
		t.Fatalf("终止已报错却声称整树已杀: %+v", resp)
	}
}

// TestWorker_NormalExitCleanupFailureCannotReturnSuccess — layer: integration, lane: routine。
func TestWorker_NormalExitCleanupFailureCannotReturnSuccess(t *testing.T) {
	resp := executeWorkerCommandWithGuard(workerRequest{
		Type: "run", ActionID: "w-close-error", Command: "echo should-not-be-success",
		Workspace: t.TempDir(), Tmp: t.TempDir(), TimeoutMs: 5000,
	}, &injectedFailureGuard{inner: &shellTreeGuard{}, failClose: true})
	if resp.Status != "failure" || !strings.Contains(resp.Error, "process tree cleanup failed") || !strings.Contains(resp.Error, "injected close failure") {
		t.Fatalf("正常根退出后的清理失败不得保留 success: %+v", resp)
	}
}
