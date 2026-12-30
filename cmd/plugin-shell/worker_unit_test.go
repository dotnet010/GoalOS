package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/execsafe"
)

// TestWorkerUnitHelperProcess 子进程夹具（无 `--` 时做真实断言自检，不产生无条件 SKIP）。
func TestWorkerUnitHelperProcess(t *testing.T) {
	var mode string
	var rest []string
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			rest = os.Args[i+2:]
			break
		}
	}
	if mode == "" {
		if quoteShellArg("a b") == "" || len(quoteShellArg("x")) < 3 {
			t.Fatal("quoteShellArg 自检失败")
		}
		return
	}
	switch mode {
	case "print-env":
		for _, kv := range os.Environ() {
			if _, err := os.Stdout.Write([]byte(kv + "\n")); err != nil {
				os.Exit(2)
			}
		}
		os.Exit(0)
	case "emit-big":
		chunk := bytes.Repeat([]byte{0x01, 0x02, 0x03, 'x'}, 100000) // 400KB 含控制字节
		for len(chunk) > 0 {
			n, err := os.Stdout.Write(chunk)
			if err != nil {
				os.Exit(3)
			}
			chunk = chunk[n:]
		}
		os.Exit(0)
	case "late-write-exit":
		if len(rest) < 1 {
			os.Exit(4)
		}
		time.Sleep(3 * time.Second)
		if err := os.WriteFile(rest[0], []byte("leaked"), 0o600); err != nil {
			os.Exit(5)
		}
		os.Exit(0)
	case "late-write":
		if len(rest) < 1 {
			os.Exit(4)
		}
		time.Sleep(3 * time.Second)
		if err := os.WriteFile(rest[0], []byte("leaked"), 0o600); err != nil {
			os.Exit(5)
		}
		time.Sleep(20 * time.Second)
		os.Exit(0)
	case "spawn-tree-short":
		if len(rest) < 1 {
			os.Exit(6)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestWorkerUnitHelperProcess$", "--", "late-write-exit", rest[0])
		child.Env = []string{"PATH=" + os.Getenv("PATH")}
		if err := child.Start(); err != nil {
			os.Exit(7)
		}
		if err := child.Wait(); err != nil {
			os.Exit(9)
		}
		if err := os.WriteFile(rest[0]+".parent-exited", []byte("done"), 0o600); err != nil {
			os.Exit(10)
		}
		os.Exit(0)
	case "spawn-tree":
		if len(rest) < 1 {
			os.Exit(6)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestWorkerUnitHelperProcess$", "--", "late-write", rest[0])
		child.Env = []string{"PATH=" + os.Getenv("PATH")}
		if err := child.Start(); err != nil {
			os.Exit(7)
		}
		time.Sleep(20 * time.Second)
		os.Exit(0)
	default:
		os.Exit(8)
	}
}

func quoteShellArg(s string) string {
	if runtime.GOOS == "windows" {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return "'" + strings.ReplaceAll(s, `'`, `'\''`) + "'"
}

func helperShellCmd(args ...string) string {
	self := os.Args[0]
	parts := []string{quoteShellArg(self), "-test.run=^TestWorkerUnitHelperProcess$", "--"}
	for _, a := range args {
		parts = append(parts, quoteShellArg(a))
	}
	return strings.Join(parts, " ")
}

// TestFitResultFields_ExactJSONBudget — layer: unit, lane: routine。
func TestFitResultFields_ExactJSONBudget(t *testing.T) {
	cases := []struct {
		name   string
		out    string
		errStr string
	}{
		{"ascii_200k", strings.Repeat("a", 200000), ""},
		{"control_bytes_6x_escape", strings.Repeat("\x01\x02\x00", 30000), ""},
		{"invalid_utf8", strings.Repeat("\xff\xfe", 30000), ""},
		{"big_error_and_out", strings.Repeat("x", 50000), strings.Repeat("\x07", 50000)},
	}
	for _, limit := range []int{60000, 20000} {
		for _, tc := range cases {
			o, e := fitResultFields("act-fit-1", "success", tc.out, tc.errStr, 12, limit)
			b, err := json.Marshal(resultMessage{Type: "result", ActionID: "act-fit-1", Status: "success", Output: o, Error: e, CostMs: 12})
			if err != nil || !json.Valid(b) {
				t.Fatalf("%s limit=%d 序列化非法: err=%v", tc.name, limit, err)
			}
			if len(b) > limit || len(b) >= 65536 {
				t.Fatalf("%s limit=%d 序列化超限: len=%d", tc.name, limit, len(b))
			}
		}
	}
	// 小载荷原样保留（不截断误伤）。
	smallO, smallE := fitResultFields("a1", "success", "hello world", "", 1, 60000)
	if smallO != "hello world" || smallE != "" {
		t.Fatalf("小载荷被误改: %q %q", smallO, smallE)
	}
}

// TestReadStreamLine_EOFHalfLineAndCap — layer: unit, lane: routine。
func TestReadStreamLine_EOFHalfLineAndCap(t *testing.T) {
	br := bufio.NewReaderSize(strings.NewReader("first\r\nhalf"), 16)
	l1, err := readStreamLine(br, 100)
	if err != nil || string(l1) != "first" {
		t.Fatalf("CRLF 行读取错误: %q err=%v", l1, err)
	}
	_, err = readStreamLine(br, 100)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("半行后 EOF 必须返回 ErrUnexpectedEOF（绝不返回可执行半行）: %v", err)
	}
	if _, err := readStreamLine(bufio.NewReader(strings.NewReader("")), 100); !errors.Is(err, io.EOF) {
		t.Fatalf("空 EOF 应返回 io.EOF: %v", err)
	}
	if _, err := readStreamLine(bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", 5000)+"\n"), 64), 100); !errors.Is(err, errLineTooLong) {
		t.Fatalf("超限行未报 errLineTooLong: %v", err)
	}
}

// TestShellEnvNonSecret_NoSecrets — layer: contract, lane: routine。
func TestShellEnvNonSecret_NoSecrets(t *testing.T) {
	t.Setenv("GOALOS_SECRET_KEY", "canary-secret-value-123456")
	t.Setenv("DAEMON_SECRET", "canary-daemon-value-7890")
	ws := t.TempDir()
	tmp := t.TempDir()
	for _, env := range [][]string{shellEnvNonSecret(ws, tmp), workerBaseEnv()} {
		joined := strings.Join(env, "\n")
		if strings.Contains(joined, "canary-secret-value-123456") || strings.Contains(joined, "canary-daemon-value-7890") ||
			strings.Contains(joined, "GOALOS_SECRET_KEY=") || strings.Contains(joined, "DAEMON_SECRET=") {
			t.Fatalf("非 secret 白名单混入密钥材料: %v", env)
		}
	}
	shEnv := shellEnvNonSecret(ws, tmp)
	foundWS := false
	for _, kv := range shEnv {
		if kv == "GOALOS_WORKSPACE="+ws {
			foundWS = true
		}
		if strings.HasPrefix(kv, "TMPDIR=") && kv != "TMPDIR="+tmp {
			t.Errorf("TMPDIR 未指向 tmpDir: %s", kv)
		}
	}
	if !foundWS {
		t.Fatalf("shell env 缺 GOALOS_WORKSPACE: %v", shEnv)
	}
}

// TestShellCmdExactShellFlags — layer: contract, lane: routine。
func TestShellCmdExactShellFlags(t *testing.T) {
	cmdStr := "echo 'a  b' > out.txt"
	cmd := buildShellCommand(cmdStr)
	if runtime.GOOS == "windows" {
		cl := fmt.Sprint(cmd.SysProcAttr)
		if len(cmd.Args) != 1 || !strings.Contains(cl, " /D /S /C ") || !strings.Contains(cl, cmdStr) {
			t.Fatalf("Windows 必须使用 cmd.exe /D /S /C 且命令原样: cl=%q args=%v", cl, cmd.Args)
		}
	} else {
		if len(cmd.Args) != 3 || cmd.Args[0] != "/bin/sh" || cmd.Args[1] != "-c" || cmd.Args[2] != cmdStr {
			t.Fatalf("Unix shell argv 必须精确为 [/bin/sh -c <cmdStr>]，不得依赖宿主 PATH: %v", cmd.Args)
		}
	}
}

func assertStartPreparedNullFreeStdio(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.Stdin == nil {
		t.Fatal("Start 前准备后 Stdin 仍为 nil，会触发 os.Open(os.DevNull)")
	}
	if _, ok := cmd.Stdin.(*os.File); ok {
		t.Fatalf("Stdin 不得是 *os.File（包括 NUL//dev/null）: %T", cmd.Stdin)
	}
	raw, err := io.ReadAll(cmd.Stdin)
	if err != nil || len(raw) != 0 {
		t.Fatalf("Stdin 必须是立即 EOF 的空输入: raw=%q err=%v", raw, err)
	}
	for name, w := range map[string]io.Writer{"stdout": cmd.Stdout, "stderr": cmd.Stderr} {
		if w == nil {
			t.Fatalf("Start 前准备后 %s 仍为 nil，会打开 null 设备", name)
		}
		if _, ok := w.(*os.File); ok {
			t.Fatalf("%s 不得是 *os.File（包括 NUL//dev/null）: %T", name, w)
		}
		probe := name + "-discard-probe"
		if n, err := io.WriteString(w, probe); err != nil || n != len(probe) {
			t.Fatalf("%s 丢弃 writer 不可用: n=%d err=%v", name, n, err)
		}
	}
}

// TestShellCmdStartAvoidsNullDevice — layer: contract, lane: routine。
// 用必定失败的 Path 避免执行 shell；断言真正的 Start 边界已准备完整 nil stdio。
func TestShellCmdStartAvoidsNullDevice(t *testing.T) {
	cmd := buildShellCommand("echo must-not-execute")
	cmd.Path = filepath.Join(t.TempDir(), "missing-shell")
	if err := execsafe.Start(cmd); err == nil {
		t.Fatal("缺失 shell 不应启动成功")
	}
	assertStartPreparedNullFreeStdio(t, cmd)
	if cmd.Process != nil {
		t.Fatal("失败启动不得暴露 shell 进程")
	}
}

// TestWorkerProcessStartAvoidsNullDevice — layer: contract, lane: routine。
// 缺失 worker 让 Start 必然失败；不会像递归启动真实 worker 那样遗留协议进程。
func TestWorkerProcessStartAvoidsNullDevice(t *testing.T) {
	cmd := newWorkerProcessCommand(filepath.Join(t.TempDir(), "missing-worker"))
	if err := execsafe.Start(cmd); err == nil {
		t.Fatal("缺失 worker 不应启动成功")
	}
	assertStartPreparedNullFreeStdio(t, cmd)
	if cmd.Process != nil {
		t.Fatal("失败启动不得暴露 worker 进程")
	}
}

// TestWorker_InProcessProtocolEnvAndPersist — layer: integration, lane: routine。
func TestWorker_InProcessProtocolEnvAndPersist(t *testing.T) {
	oldTok := sessionToken
	canary := "unit-worker-session-canary-DO-NOT-LEAK-999"
	sessionToken = canary
	defer func() { sessionToken = oldTok }()

	ws := t.TempDir()
	tmp := t.TempDir()
	reqs := []workerRequest{
		{Type: "run", ActionID: "w-env", Command: helperShellCmd("print-env"), Workspace: ws, Tmp: tmp, TimeoutMs: 10000},
		{Type: "run", ActionID: "w-write", Command: "echo worker-file-ok > w.txt", Workspace: ws, Tmp: tmp, TimeoutMs: 10000},
		{Type: "stop"},
	}
	var inBuf bytes.Buffer
	for _, r := range reqs {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		inBuf.Write(b)
		inBuf.WriteByte('\n')
	}
	var outBuf bytes.Buffer
	code := runShellWorker(&inBuf, &outBuf)
	if code != 0 {
		t.Fatalf("worker 正常 stop 应返回 exit code 0，实际 %d", code)
	}
	sc := bufio.NewScanner(&outBuf)
	sc.Buffer(make([]byte, 65536), 65536)
	var resps []workerResponse
	for sc.Scan() {
		var r workerResponse
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("worker 响应非单行 JSON: %v (%s)", err, sc.Text())
		}
		resps = append(resps, r)
	}
	if sc.Err() != nil || len(resps) != 2 {
		t.Fatalf("期望 2 条 worker 响应，实际 %d err=%v out=%q", len(resps), sc.Err(), outBuf.String())
	}
	if resps[0].ActionID != "w-env" || resps[0].Status != "success" {
		t.Fatalf("print-env worker 响应异常: %+v", resps[0])
	}
	if strings.Contains(resps[0].Output, canary) {
		t.Fatalf("CRITICAL: worker shell env 泄漏了 sessionToken")
	}
	if resps[1].ActionID != "w-write" || resps[1].Status != "success" {
		t.Fatalf("w-write 执行失败: %+v", resps[1])
	}
	data, err := os.ReadFile(filepath.Join(ws, "w.txt"))
	if err != nil || !strings.Contains(string(data), "worker-file-ok") {
		t.Fatalf("工作区文件未持久化: %q err=%v", data, err)
	}
}

// TestWorker_TimeoutKillsTreeInProcess — layer: integration, lane: routine。
func TestWorker_TimeoutKillsTreeInProcess(t *testing.T) {
	ws := t.TempDir()
	// lateFile 放在可写工作区内——绝不依赖目录不可写/ACL 拒绝来解释 lateFile 缺席。
	lateFile := filepath.Join(ws, "late-unit.txt")
	resp := executeWorkerCommand(workerRequest{
		Type: "run", ActionID: "w-timeout", Command: helperShellCmd("spawn-tree", lateFile),
		Workspace: ws, Tmp: t.TempDir(), TimeoutMs: 800,
	})
	if resp.Status != "failure" || !strings.Contains(resp.Error, "command timeout after 800ms") {
		t.Fatalf("worker 超时应返回 status=failure 且含 command timeout after 800ms 的结构化结果: %+v", resp)
	}
	time.Sleep(3 * time.Second) // 覆盖孙进程原本 3s 后写文件的时点
	if _, err := os.Stat(lateFile); !os.IsNotExist(err) {
		t.Fatalf("worker 超时未杀净孙进程（可写 ws 内 lateFile 已写入，guard.kill 无效）: err=%v", err)
	}
}

// TestWorkerResponse_LineBelow64KiB — layer: contract, lane: routine。
func TestWorkerResponse_LineBelow64KiB(t *testing.T) {
	resp := executeWorkerCommand(workerRequest{
		Type: "run", ActionID: "w-big", Command: helperShellCmd("emit-big"),
		Workspace: t.TempDir(), Tmp: t.TempDir(), TimeoutMs: 15000,
	})
	if resp.Status != "success" {
		t.Fatalf("大输出夹具命令应成功: %+v", resp)
	}
	var buf bytes.Buffer
	if err := writeWorkerResponse(&buf, resp); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(&buf)
	sc.Buffer(make([]byte, 65536), 65536)
	if !sc.Scan() {
		t.Fatalf("响应未产生单行: %v", sc.Err())
	}
	line := append([]byte(nil), sc.Bytes()...)
	if len(line) >= 65536 {
		t.Fatalf("worker 响应行 >= 65536: %d", len(line))
	}
	if sc.Scan() || sc.Err() != nil {
		t.Fatalf("worker 响应出现第二行或 scanner 错误: %v", sc.Err())
	}
	var decoded workerResponse
	if err := json.Unmarshal(line, &decoded); err != nil || decoded.ActionID != "w-big" || decoded.Status != "success" {
		t.Fatalf("worker 大行解码失败: %+v err=%v", decoded, err)
	}
}
