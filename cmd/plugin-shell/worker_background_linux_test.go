//go:build linux

package main

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func linuxLivePIDsInPGID(pgid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if rerr != nil {
			continue // 进程已退出（竞态消失）
		}
		s := string(data)
		// /proc/<pid>/stat: pid (comm) state ppid pgrp ...
		rparen := strings.LastIndexByte(s, ')')
		if rparen < 0 || rparen+2 >= len(s) {
			continue
		}
		fields := strings.Fields(s[rparen+2:])
		// fields[0]=state, fields[1]=ppid, fields[2]=pgrp
		if len(fields) < 3 {
			continue
		}
		pgrp, perr := strconv.Atoi(fields[2])
		if perr != nil || pgrp != pgid {
			continue
		}
		if fields[0] == "Z" || fields[0] == "X" {
			continue // zombie 已被内核终止，仅待 init 回收，不是存活残留进程
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

// TestWorker_BackgroundShellSleep5EchoOk — layer: integration, lane: routine。
// 验证 sh -c 'sleep 5 & echo ok' 快速返回 success，且同 pgid 无存活残留后台进程。
func TestWorker_BackgroundShellSleep5EchoOk(t *testing.T) {
	ws := t.TempDir()
	tmp := t.TempDir()

	// (1) 精确形态 sh -c 'sleep 5 & echo ok'（worker 内部固定 sh -c <command>）。
	start := time.Now()
	resp := executeWorkerCommand(workerRequest{
		Type: "run", ActionID: "w-bg-sh", Command: "sh -c 'sleep 5 & echo ok'",
		Workspace: ws, Tmp: tmp, TimeoutMs: 10000,
	})
	elapsed := time.Since(start)
	t.Logf("sh -c 'sleep 5 & echo ok' -> elapsed=%v status=%s out=%q err=%q", elapsed, resp.Status, resp.Output, resp.Error)
	if resp.Status != "success" || !strings.Contains(resp.Output, "ok") {
		t.Fatalf("sh -c 'sleep 5 & echo ok' 必须 success 且输出 ok（不得映射 ErrWaitDelay 为 failure）: %+v", resp)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("后台子进程场景返回过慢（%v >= 2s，疑似等待 sleep 5 EOF 或 WaitDelay）", elapsed)
	}

	// (2) 同 pgid 残留核验：通过 $$（Setpgid 后 sh 根 pid=pgid）定位进程组。
	resp2 := executeWorkerCommand(workerRequest{
		Type: "run", ActionID: "w-bg-pgid", Command: "echo PGID=$$; sleep 5 & echo ok",
		Workspace: ws, Tmp: tmp, TimeoutMs: 10000,
	})
	if resp2.Status != "success" {
		t.Fatalf("PGID 探针命令应 success: %+v", resp2)
	}
	pgid := 0
	for _, line := range strings.Split(resp2.Output, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "PGID="); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err == nil {
				pgid = n
			}
		}
	}
	if pgid <= 1 {
		t.Fatalf("未能从输出解析有效 PGID: out=%q", resp2.Output)
	}
	// worker 在返回前已清理 pgid——立即与短轮询核对均无存活同 pgid 进程。
	deadline := time.Now().Add(1500 * time.Millisecond)
	for {
		live, err := linuxLivePIDsInPGID(pgid)
		if err != nil {
			t.Fatalf("扫描 /proc 同 pgid 进程失败: %v", err)
		}
		if len(live) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("CRITICAL: 后台命令成功后同 pgid=%d 仍有存活进程: pids=%v", pgid, live)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestWorker_DetachedPipeHolderBoundedDrain — layer: integration, lane: routine。
// setsid 脱离进程组但继承两路管道时，根命令成功仍须在 daemon outer grace 内返回结构化结果。
func TestWorker_DetachedPipeHolderBoundedDrain(t *testing.T) {
	ws := t.TempDir()
	ready := filepath.Join(ws, "detached-ready")
	command := "setsid " + quoteShellArg(os.Args[0]) + " __goalos-detached-pipe-holder " + quoteShellArg(ready) + " & DPID=$!; " +
		"while [ ! -f " + quoteShellArg(ready) + " ]; do sleep 0.01; done; echo DPID=$DPID; echo detached-ok"
	resp := executeWorkerCommand(workerRequest{
		Type: "run", ActionID: "w-detached-drain", Command: command,
		Workspace: ws, Tmp: t.TempDir(), TimeoutMs: 10000,
	})
	t.Logf("detached response: cost=%dms status=%s output=%q error=%q", resp.CostMs, resp.Status, resp.Output, resp.Error)
	var detachedPID int
	for _, line := range strings.Split(resp.Output, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "DPID="); ok {
			detachedPID, _ = strconv.Atoi(v)
		}
	}
	if detachedPID <= 1 {
		t.Fatalf("未能取得脱管子进程 PID，测试未形成预定形态: %+v", resp)
	}
	defer func() { _ = syscall.Kill(detachedPID, syscall.SIGKILL) }()
	readyBody, err := os.ReadFile(ready)
	if err != nil || !strings.Contains(string(readyBody), "fd1=pipe:") {
		t.Fatalf("脱管夹具未确认自身 stdout 为管道: ready=%q err=%v", readyBody, err)
	}
	if resp.Status != "success" || !strings.Contains(resp.Output, "detached-ok") {
		t.Fatalf("根命令成功必须保留结构化 success/output: %+v", resp)
	}
	if resp.CostMs >= 2000 {
		t.Fatalf("脱管管道持有者导致顺序 drain 超过 outer grace: cost=%dms resp=%+v", resp.CostMs, resp)
	}
}

// TestMain 提供清除 Pdeathsig 的脱管管道持有夹具；普通测试仍执行 m.Run。
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "__goalos-detached-pipe-holder" {
		// PR_SET_PDEATHSIG=1，清除从 shell 继承的父死信号，确保脱管进程真实存活并持有 stdout/stderr。
		_, _, _ = syscall.Syscall(syscall.SYS_PRCTL, 1, 0, 0)
		signal.Ignore(syscall.SIGHUP)
		if len(os.Args) > 2 {
			selfFD, _ := os.Readlink("/proc/self/fd/1")
			readyData := fmt.Sprintf("pid=%d fd1=%s", os.Getpid(), selfFD)
			if err := os.WriteFile(os.Args[2], []byte(readyData), 0o600); err != nil {
				os.Exit(2)
			}
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
