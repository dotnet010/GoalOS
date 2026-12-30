// executor_shell_test.go — pluginrunner 执行器沙箱/HMAC/EOF/action_id 契约测试（round41）。
//
// 测试设计六问（goalos-tester-skills）：
//
//	layer: contract / integration（readStdout=contract；Execute 子进程链路=integration）
//	lane: routine（零管理员、零建账户、零真实模型/外部服务；helper 为本测试二进制自身）
//	可观察行为：EOF 无 result 立即报错、拒绝错误 action_id 的 result、拒绝坏 HMAC、
//	            发往插件的 execute 必须带 session_token HMAC 签名且 target 原样不裂词、
//	            生产代码禁用 CombinedOutput/strings.Fields/fmt.Println。
//	RED：旧实现 readStdout EOF 静默返回、Execute 不校验 action_id 且发裸 JSON execute、
//	     plugin-shell 用 CombinedOutput；Linux 旧 Execute 外层 CLONE_NEWNET 普通用户 EPERM。
//	环境边界：普通用户可跑；本机只跑纯单测，集成测试仅在授权测试机执行。
//	证据：tmp/round41-release-plugins-20261229/shell_runtime/logs/ 下保存真实命令/退出码/输出。
package pluginrunner

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/execsafe"
	"github.com/goalos/goalos/internal/runtime/probe"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "__goalos-probe" {
		os.Exit(probe.Main(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func afterDashDash(argv []string) ([]string, bool) {
	for i, a := range argv {
		if a == "--" {
			return argv[i+1:], true
		}
	}
	return nil, false
}

// runNonShellLegacyFixture 扮演通用非 shell 插件（与 plugin-websearch 同形态）：
//   - 完全忽略 argv（因此若 daemon 以 __goalos-probe 拉起它做 shell precheck，它只会读 stdin 遇 EOF 退出 0 且无输出）；
//   - 只接受逐行纯 JSON（legacy writeJSON），收到裸 64hex HMAC 行时按 plugin-websearch 方式回 invalid_message error；
//   - 每次进程启动都向 GOALOS_WORKSPACE/non-shell-invocations.log 追加一行（用于精确统计启动次数=无预检额外进程）；
//   - 收到纯 JSON shutdown 时落盘 shutdown 标记并 exit 0。
func runNonShellLegacyFixture(mode string) int {
	ws := os.Getenv("GOALOS_WORKSPACE")
	tracePath := filepath.Join(ws, "non-shell-invocations.log")
	appendTrace := func(line string) {
		f, err := os.OpenFile(tracePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		_, werr := f.WriteString(line + "\n")
		cerr := f.Close()
		if werr != nil || cerr != nil {
			return
		}
	}
	appendTrace(fmt.Sprintf("start pid=%d argv=%s", os.Getpid(), strings.Join(os.Args, " ")))

	token := ""
	writeFrame := func(v interface{}) {
		b, err := json.Marshal(v)
		if err != nil {
			os.Exit(11)
		}
		out := string(b) + "\n"
		if token != "" {
			out = SignMessage(token, b) + "\n" + string(b) + "\n"
		}
		if _, werr := os.Stdout.Write([]byte(out)); werr != nil {
			os.Exit(12)
		}
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 65536), 65536)
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		var raw map[string]interface{}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			writeFrame(map[string]interface{}{
				"type": "error", "code": "invalid_message", "message": "non-shell expects single-line JSON",
			})
			continue
		}
		typ, _ := raw["type"].(string)
		switch typ {
		case "init":
			workspace, _ := raw["workspace"].(string)
			if workspace == "" {
				writeFrame(map[string]interface{}{"type": "error", "code": "init_failed", "message": "missing workspace"})
				os.Exit(1)
			}
			token, _ = raw["session_token"].(string)
			if sp, hasSP := raw["seccomp_profile"]; hasSP && sp != nil {
				appendTrace("init-seccomp-profile:present")
			} else {
				appendTrace("init-seccomp-profile:absent")
			}
			if mode == "non-shell-stall" {
				time.Sleep(60 * time.Second)
			}
			if mode == "non-shell-early-result-stall" {
				writeFrame(map[string]interface{}{"type": "result", "action_id": "act-early-result-stall", "status": "success"})
				time.Sleep(60 * time.Second)
			}
		case "execute":
			aid, _ := raw["action_id"].(string)
			appendTrace("execute:" + aid)
			if aid == "act-non-shell-outside-write" {
				target, _ := raw["target"].(string)
				status, errText := "success", ""
				if err := os.WriteFile(target, []byte("must-not-escape"), 0o600); err != nil {
					status, errText = "failure", err.Error()
				}
				writeFrame(map[string]interface{}{"type": "result", "action_id": aid, "status": status, "error": errText})
				continue
			}
			if err := os.WriteFile(filepath.Join(ws, "non-shell-executed.txt"), []byte("ran"), 0o600); err != nil {
				return 6
			}
			writeFrame(map[string]interface{}{
				"type": "result", "action_id": aid, "status": "success", "output": "non-shell-exec-ok",
			})
		case "shutdown":
			appendTrace("shutdown")
			if err := os.WriteFile(filepath.Join(ws, "non-shell-shutdown.txt"), []byte("clean"), 0o600); err != nil {
				return 8
			}
			return 0
		}
	}
	appendTrace("eof-before-shutdown")
	return 0
}

// helperPayload 夹具协议载荷（不含 hmac 字段——HMAC 走独立行）。
type helperPayload struct {
	Type     string `json:"type"`
	ActionID string `json:"action_id,omitempty"`
	Status   string `json:"status,omitempty"`
	Output   string `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
	Target   string `json:"target,omitempty"`
	CostMs   int    `json:"cost_ms,omitempty"`
}

func writeHelperTwoLine(v interface{}, token string, forceBadHMAC bool) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	sig := SignMessage(token, data)
	if forceBadHMAC {
		sig = strings.Repeat("0", 64)
	}
	_, err = os.Stdout.Write([]byte(sig + "\n" + string(data) + "\n"))
	return err
}

// newTreeHelperChildCommand 只构造孙进程命令；nil stdio 由真实启动边界统一处理。
func newTreeHelperChildCommand(self, lateFile string) *exec.Cmd {
	child := exec.Command(self, "-test.run=^TestExecutorContractHelperProcess$", "--", "late-writer", lateFile)
	child.Env = []string{"PATH=" + os.Getenv("PATH")}
	return child
}

// TestExecutorTreeHelperStartAvoidsNullDevice — layer: unit, lane: routine。
// 必定失败的启动证明 nil stdio 已在真正 Start 前准备，而不是只在构造函数里表面配置。
func TestExecutorTreeHelperStartAvoidsNullDevice(t *testing.T) {
	cmd := newTreeHelperChildCommand(filepath.Join(t.TempDir(), "missing-tree-helper"), "late-file")
	if err := execsafe.Start(cmd); err == nil {
		t.Fatal("缺失 tree helper 不应启动成功")
	}
	if cmd.Stdin == nil {
		t.Fatal("tree helper Stdin=nil 会打开 NUL")
	}
	if _, ok := cmd.Stdin.(*os.File); ok {
		t.Fatal("tree helper Stdin 不得为 *os.File")
	}
	if raw, err := io.ReadAll(cmd.Stdin); err != nil || len(raw) != 0 {
		t.Fatalf("tree helper Stdin 必须为 EOF: raw=%q err=%v", raw, err)
	}
	for name, w := range map[string]io.Writer{"stdout": cmd.Stdout, "stderr": cmd.Stderr} {
		if w == nil {
			t.Fatalf("tree helper %s=nil 会打开 NUL", name)
		}
		if _, ok := w.(*os.File); ok {
			t.Fatalf("tree helper %s 不得为 *os.File", name)
		}
		if n, err := io.WriteString(w, "discard-probe"); err != nil || n != len("discard-probe") {
			t.Fatalf("tree helper %s 丢弃 writer 不可用: n=%d err=%v", name, n, err)
		}
	}
	if cmd.Process != nil {
		t.Fatal("失败启动不得暴露孙进程")
	}
}

// runExecutorContractHelper 在子测试二进制进程内扮演协议夹具/进程树夹具。
func runExecutorContractHelper(args []string) int {
	mode := args[0]
	switch mode {
	case "probe-read":
		if len(args) < 2 {
			return 2
		}
		return probe.Main([]string{"read", args[1]})
	case "probe-write":
		if len(args) < 2 {
			return 2
		}
		return probe.Main([]string{"write", args[1]})
	case "late-writer":
		if len(args) < 2 {
			return 2
		}
		time.Sleep(3 * time.Second)
		if err := os.WriteFile(args[1], []byte("leaked-after-timeout"), 0600); err != nil {
			return 3
		}
		time.Sleep(30 * time.Second)
		return 0
	case "tree-parent":
		if len(args) < 2 {
			return 2
		}
		child := newTreeHelperChildCommand(os.Args[0], args[1])
		if err := execsafe.Start(child); err != nil {
			return 4
		}
		// 孙进程句柄故意不等待：超时测试必须依靠进程组/Job/命名空间绞杀清理它。
		time.Sleep(30 * time.Second)
		return 0
	case "non-shell-ipc", "non-shell-stall", "non-shell-early-result-stall":
		return runNonShellLegacyFixture(mode)
	}

	// 以下为插件 IPC 夹具模式：fake-<submode>。
	const prefix = "fake-"
	if !strings.HasPrefix(mode, prefix) {
		return 2
	}
	sub := strings.TrimPrefix(mode, prefix)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 65536), 65536)
	token := ""
	pendingHMAC := ""
	sawHMAC := false
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if len(line) == 64 {
			if _, err := hex.DecodeString(line); err == nil {
				pendingHMAC = line
				continue
			}
		}
		payloadBytes := []byte(line)
		sawHMAC = pendingHMAC != ""
		hmacOK := sawHMAC && pendingHMAC == SignMessage(token, payloadBytes)
		pendingHMAC = ""

		var msg helperPayload
		if err := json.Unmarshal(payloadBytes, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "init":
			var initRaw struct {
				SessionToken string `json:"session_token"`
			}
			if err := json.Unmarshal(payloadBytes, &initRaw); err != nil {
				return 5
			}
			token = initRaw.SessionToken
			if sub == "exit-after-init" {
				return 0
			}
		case "execute":
			switch sub {
			case "hang":
				time.Sleep(60 * time.Second)
				return 0
			case "exit-after-init":
				return 0
			case "signed-echo":
				if !sawHMAC {
					_ = writeHelperTwoLine(helperPayload{Type: "result", ActionID: msg.ActionID, Status: "failure", Error: "unsigned_execute"}, token, false)
					continue
				}
				if !hmacOK {
					_ = writeHelperTwoLine(helperPayload{Type: "result", ActionID: msg.ActionID, Status: "failure", Error: "bad_daemon_hmac"}, token, false)
					continue
				}
				sum := sha256.Sum256([]byte(msg.Target))
				_ = writeHelperTwoLine(helperPayload{
					Type: "result", ActionID: msg.ActionID, Status: "success",
					Output: fmt.Sprintf("len=%d sha256=%s", len(msg.Target), hex.EncodeToString(sum[:])),
				}, token, false)
			case "wrong-action-id":
				_ = writeHelperTwoLine(helperPayload{Type: "result", ActionID: "stale-other-action", Status: "success", Output: "wrong"}, token, false)
			case "bad-hmac":
				_ = writeHelperTwoLine(helperPayload{Type: "result", ActionID: msg.ActionID, Status: "success", Output: "untrusted"}, token, true)
			default:
				return 2
			}
		case "shutdown":
			return 0
		}
	}
	return 0
}

// TestExecutorContractHelperProcess 默认路径执行解析器自检（非 SKIP）；带 `--` 时为子进程夹具。
func TestExecutorContractHelperProcess(t *testing.T) {
	args, ok := afterDashDash(os.Args)
	if !ok || len(args) == 0 {
		if _, ok := afterDashDash([]string{"prog", "-test.v"}); ok {
			t.Fatal("afterDashDash 在无分隔符时不应返回 ok")
		}
		got, ok := afterDashDash([]string{"prog", "--", "m", "p"})
		if !ok || len(got) != 2 || got[0] != "m" || got[1] != "p" {
			t.Fatalf("afterDashDash 解析错误: %v %v", got, ok)
		}
		return
	}
	os.Exit(runExecutorContractHelper(args))
}

func helperExecConfig(t *testing.T, subMode string) ExecConfig {
	t.Helper()
	dir := t.TempDir()
	return ExecConfig{
		BinaryPath: os.Args[0],
		Args:       []string{"-test.run=^TestExecutorContractHelperProcess$", "--", "fake-" + subMode},
		WorkDir:    filepath.Join(dir, "ws"),
		TmpDir:     filepath.Join(dir, "tmp"),
		Timeout:    6 * time.Second,
	}
}

// layer: contract, lane: routine
func TestReadStdout_EOFWithoutResultPromptError(t *testing.T) {
	token := "eof-test-token"
	cases := map[string]string{
		"empty_stdout":     "",
		"garbage_then_eof": "this is not json\n",
	}
	signedProgress, err := json.Marshal(map[string]interface{}{"type": "progress", "action_id": "a1"})
	if err != nil {
		t.Fatal(err)
	}
	cases["signed_nonresult_then_eof"] = SignMessage(token, signedProgress) + "\n" + string(signedProgress) + "\n"

	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			resultCh := make(chan *ExecResult, 1)
			errCh := make(chan error, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				readStdout(strings.NewReader(input), resultCh, errCh, token)
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("readStdout 在 EOF 后未返回（挂起）")
			}
			select {
			case err := <-errCh:
				if err == nil {
					t.Fatal("readStdout EOF 送来了 nil error")
				}
			case <-resultCh:
				t.Fatal("EOF 无结果时不应送来 result")
			default:
				t.Fatal("readStdout EOF 无 result 时未投递任何 error——调用方将等满超时")
			}
		})
	}
}

// layer: integration, lane: routine
func TestExecute_ExitBeforeResultFailsPromptly(t *testing.T) {
	cfg := helperExecConfig(t, "exit-after-init")
	// 预算判别几何：旧实现超时路径至少等满 cfg.Timeout+5s grace；新实现 EOF 在毫秒级返回。
	// 阈值设为 cfg.Timeout+2s——旧实现即使零启动开销也绝不可能低于 cfg.Timeout+5s（保持先红判别力），
	// 新实现（含 WinAC Precheck 进程拉起）在 -race 仪器化开销下（实测 ~2.7s）也远低于阈值。
	cfg.Timeout = 3 * time.Second
	start := time.Now()
	res, err := Execute(cfg, ActionRequest{ActionID: "act-eof", ActionType: "shell.execute", Target: "echo hi"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("子进程未回 result 即退出应报错，实际 res=%+v（耗时 %v）", res, elapsed)
	}
	if elapsed >= cfg.Timeout+2*time.Second {
		t.Fatalf("子进程 EOF 无 result 未及时失败（耗时 %v，应 < cfg.Timeout+2s=%v，而非旧实现 cfg.Timeout+5s）: err=%v", elapsed, cfg.Timeout+2*time.Second, err)
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "eof") && !strings.Contains(msg, "closed") && !strings.Contains(msg, "before result") {
		t.Fatalf("错误应明确 EOF/提前关闭语义而非其他失败: %v", err)
	}
}

// layer: integration, lane: routine
func TestExecute_RejectsMismatchedActionID(t *testing.T) {
	cfg := helperExecConfig(t, "wrong-action-id")
	res, err := Execute(cfg, ActionRequest{ActionID: "act-expected-1", ActionType: "shell.execute", Target: "echo hi"})
	if err == nil {
		t.Fatalf("Execute 接受了其他 action_id 的 result: %+v", res)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "action_id") {
		t.Fatalf("期望 action_id 不匹配错误，实际: %v", err)
	}
}

// layer: integration, lane: routine
func TestExecute_RejectsBadHMAC(t *testing.T) {
	cfg := helperExecConfig(t, "bad-hmac")
	res, err := Execute(cfg, ActionRequest{ActionID: "act-hmac-1", ActionType: "shell.execute", Target: "echo hi"})
	if err == nil {
		t.Fatalf("Execute 接受了错误 HMAC 的 result: %+v", res)
	}
	low := strings.ToLower(err.Error())
	if !strings.Contains(low, "hmac") && !strings.Contains(err.Error(), "ipc_security_violation") {
		t.Fatalf("期望 HMAC/ipc_security_violation 错误，实际: %v", err)
	}
}

// layer: contract, lane: routine
func TestExecute_SendsSignedExecuteWithExactTarget(t *testing.T) {
	cfg := helperExecConfig(t, "signed-echo")
	target := "printf '%s\\n' 'hello  world' \"q\"  &&  echo tail"
	res, err := Execute(cfg, ActionRequest{ActionID: "act-signed-1", ActionType: "shell.execute", Target: target})
	if err != nil {
		t.Fatalf("Execute 发送签名 execute 失败: %v", err)
	}
	if res == nil || res.Status != "success" {
		t.Fatalf("期望签名 execute 成功响应，实际: %+v", res)
	}
	sum := sha256.Sum256([]byte(target))
	want := fmt.Sprintf("len=%d sha256=%s", len(target), hex.EncodeToString(sum[:]))
	if res.Output != want {
		t.Fatalf("target 未原样送达或 execute 未带 HMAC: got %q want %q", res.Output, want)
	}
}

// layer: integration, lane: routine
func TestExecute_TimeoutKillsHungPluginPromptly(t *testing.T) {
	cfg := helperExecConfig(t, "hang")
	cfg.Timeout = 1500 * time.Millisecond
	start := time.Now()
	res, err := Execute(cfg, ActionRequest{ActionID: "act-hang-1", ActionType: "shell.execute", Target: "sleep 60"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("挂死插件超时应返回 error，实际 res=%+v", res)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "timeout") {
		t.Fatalf("挂死插件错误应标记 timeout，实际: %v", err)
	}
	if elapsed > 6*time.Second {
		t.Fatalf("挂死插件超时未即时绞杀（耗时 %v，应 <6s；旧实现最少等待 timeout+5s grace ≥6.5s）", elapsed)
	}
}

// layer: contract, lane: routine
func TestExecutorProduction_NoForbiddenPrimitives(t *testing.T) {
	fset := token.NewFileSet()
	var files []string
	for _, pattern := range []string{"executor*.go", filepath.Join("..", "..", "cmd", "plugin-shell", "*.go")} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range matches {
			if !strings.HasSuffix(m, "_test.go") {
				files = append(files, m)
			}
		}
	}
	if len(files) == 0 {
		t.Fatal("未找到任何生产源文件——AST 检查前置失败")
	}
	for _, f := range files {
		tree, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, _ := sel.X.(*ast.Ident)
			pos := fset.Position(call.Pos())
			switch {
			case sel.Sel.Name == "CombinedOutput":
				t.Errorf("%s: 禁止 CombinedOutput（stderr 合流污染/大缓冲）", pos)
			case sel.Sel.Name == "Fields" && ident != nil && ident.Name == "strings":
				t.Errorf("%s: 禁止 strings.Fields 裂词 shell 命令", pos)
			case ident != nil && ident.Name == "fmt" && (sel.Sel.Name == "Println" || sel.Sel.Name == "Printf"):
				t.Errorf("%s: 禁止 fmt.Println/Printf 写 IPC 通道（seccomp 下 netpoll/非原子写风险）", pos)
			}
			return true
		})
	}
}

// layer: contract, lane: routine
func TestSeccompAllowlist_ByteIdenticalAndNoExecve(t *testing.T) {
	p := SeccompForRiskLevel("L0")
	want := []string{
		"read", "write", "close", "exit", "exit_group", "getpid", "gettid",
		"mmap", "munmap", "mprotect", "brk", "madvise",
		"openat", "lseek", "fstat", "stat", "access", "getdents64",
		"clock_gettime", "gettimeofday", "nanosleep",
		"futex", "clone", "rt_sigprocmask", "sigaltstack",
		"tgkill", "rt_sigreturn", "sched_yield",
	}
	if p.DefaultAction != "kill" {
		t.Fatalf("DefaultAction=%q want kill", p.DefaultAction)
	}
	if len(p.AllowedSyscalls) != len(want) {
		t.Fatalf("seccomp 白名单长度被改动: got %d want %d", len(p.AllowedSyscalls), len(want))
	}
	for i := range want {
		if p.AllowedSyscalls[i] != want[i] {
			t.Fatalf("seccomp 白名单第 %d 项被改动: got %q want %q", i, p.AllowedSyscalls[i], want[i])
		}
		if p.AllowedSyscalls[i] == "execve" || p.AllowedSyscalls[i] == "execveat" {
			t.Fatalf("禁止把 execve/execveat 加入白名单: %v", p.AllowedSyscalls)
		}
	}
}
