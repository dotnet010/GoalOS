//go:build windows

// executor_shell_windows_test.go — Windows WinAC AppContainer shell 沙箱测试（round41）。
//
// layer: integration, lane: platform（AppContainer 无需建账户、非提升 Medium IL 即可在本机执行）
//
// 诚实性：WinAC 前置失败则 FAIL，绝不无沙箱裸跑回退。
package pluginrunner

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func buildPluginShellForTest(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go toolchain not in PATH: %v", err)
	}
	out := filepath.Join(t.TempDir(), "plugin-shell.exe")
	cmd := exec.Command(goBin, "build", "-trimpath", "-buildvcs=false", "-o", out, "./cmd/plugin-shell")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build plugin-shell.exe failed: %v\n%s", err, output)
	}
	return out
}

func TestShellRuntime_WindowsWinACShellPersistAndBoundary(t *testing.T) {
	// layer: integration, lane: platform
	bin := buildPluginShellForTest(t)
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	goalosDir := filepath.Join(home, ".goalos")
	if err := os.MkdirAll(filepath.Join(goalosDir, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	defaultSecret := filepath.Join(goalosDir, "secrets.key")
	if err := os.WriteFile(defaultSecret, []byte("goalos-win-canary-default-not-real-c3"), 0600); err != nil {
		t.Fatal(err)
	}
	customDir := filepath.Join(home, "custom-keystore")
	if err := os.MkdirAll(customDir, 0700); err != nil {
		t.Fatal(err)
	}
	customSecret := filepath.Join(customDir, "primary.key")
	if err := os.WriteFile(customSecret, []byte("goalos-win-canary-custom-not-real-d4"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("secrets:\n  key_path: '%s'\n", filepath.ToSlash(customSecret))
	if err := os.WriteFile(filepath.Join(goalosDir, "config", "daemon.yaml"), []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{defaultSecret, customSecret} {
		if fi, err := os.Stat(p); err != nil || fi.Size() == 0 {
			t.Fatalf("secret canary 前置不存在/为空: %s err=%v", p, err)
		}
	}

	ws := filepath.Join(home, "Goals", "win-ws")
	runAction := func(t *testing.T, id, target string) (*ExecResult, error) {
		t.Helper()
		cfg := ExecConfig{
			BinaryPath: bin,
			WorkDir:    ws,
			TmpDir:     filepath.Join(home, "scratch", id),
			Timeout:    25 * time.Second,
			RiskLevel:  "L2",
		}
		return Execute(cfg, ActionRequest{ActionID: id, ActionType: "shell.execute", Target: target, Params: map[string]interface{}{}})
	}

	t.Run("positive_cmd_shell_and_persist_and_stderr_not_merged", func(t *testing.T) {
		res, err := runAction(t, "act-win-pos", "echo hello-win & echo persisted-win > out.txt & type out.txt & echo err-noise 1>&2")
		if err != nil {
			t.Fatalf("WinAC 内 shell 执行失败（TokenIsAppContainer/沙箱前置失败也会在此失败）: %v", err)
		}
		if res.Status != "success" {
			t.Fatalf("status=%q want success, output=%q err=%q", res.Status, res.Output, res.Error)
		}
		if !strings.Contains(res.Output, "hello-win") || !strings.Contains(res.Output, "persisted-win") {
			t.Fatalf("输出缺预期标记: %q", res.Output)
		}
		data, rerr := os.ReadFile(filepath.Join(ws, "out.txt"))
		if rerr != nil || !strings.Contains(string(data), "persisted-win") {
			t.Fatalf("宿主机工作区文件未持久化: data=%q err=%v", string(data), rerr)
		}
	})

	// 数字 errno 负证 + cmd type 负证：AppContainer 内 shell 真实尝试读取宿主机存在的密钥文件。
	t.Run("secret_read_negative_not_file_missing", func(t *testing.T) {
		for _, pair := range []struct{ path, canary string }{
			{defaultSecret, "goalos-win-canary-default-not-real-c3"},
			{customSecret, "goalos-win-canary-custom-not-real-d4"},
		} {
			res, err := runAction(t, "act-win-sec", "type \""+pair.path+"\"")
			if err != nil {
				t.Fatalf("secret 负例协议层失败: %v", err)
			}
			if res.Status == "success" {
				t.Fatalf("CRITICAL: AppContainer 内竟读出 secret: %s", pair.path)
			}
			combined := res.Output + "\n" + res.Error
			if strings.Contains(combined, pair.canary) {
				t.Fatalf("CRITICAL: secret 内容泄漏: %s", pair.path)
			}
			// 数字 errno 级负证：shell 内直接调用插件自身的 __goalos-probe（plugin-shell.exe 已获 AC RX 授权），
			// 输出纯 ASCII 数字 errno——完全规避 cmd 本地化 OEM 文本差异（R-1666）。
			probeTarget := "\"" + bin + "\" __goalos-probe read \"" + pair.path + "\""
			pres, perr := runAction(t, "act-win-sec-probe", probeTarget)
			if perr != nil {
				t.Fatalf("shell 内数字 read 探针协议失败: %v", perr)
			}
			en, ok := probeErrnoFromOutput(pres.Output)
			t.Logf("win shell probe-read %s -> status=%s errno=%d (parsed=%v) out=%q", pair.path, pres.Status, en, ok, pres.Output)
			if pres.Status != "failure" || !ok || en != int(syscall.ERROR_ACCESS_DENIED) {
				t.Fatalf("数字负证不合格（期望 errno=ERROR_ACCESS_DENIED=5）: status=%s errno=%d parsed=%v out=%q err=%q", pres.Status, en, ok, pres.Output, pres.Error)
			}
		}
	})

	t.Run("large_output_bounded_below_64kib_scanner_cap", func(t *testing.T) {
		// cmd.exe 循环输出约 95KB（>64KiB scanner 单行上限）——必须截断后仍能完整通过 HMAC+Scanner。
		res, err := runAction(t, "act-win-large", "for /L %i in (1,1,5000) do @echo 0123456789abcdef")
		if err != nil {
			t.Fatalf("Windows 大输出经 64KiB scanner 传输失败: %v", err)
		}
		if res.Status != "success" {
			t.Fatalf("Windows 大输出命令应 success: status=%s err=%s out=%q", res.Status, res.Error, res.Output)
		}
		if len(res.Output) == 0 || len(res.Output) > 60000 {
			t.Fatalf("Windows 大输出未截断到安全上限: len=%d", len(res.Output))
		}
	})
}

func TestShellRuntime_WindowsShellTimeoutKillsWholeTree(t *testing.T) {
	// layer: integration, lane: platform
	bin := buildPluginShellForTest(t)
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	ws := filepath.Join(home, "ws-t")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	// 把工作区内副本作为树夹具——工作区对 AppContainer 已授予 RWX 继承 ACE（非工作区测试二进制对 AC 不可执行）。
	helperBin := filepath.Join(ws, "tree-helper.exe")
	if err := copyExecutableFile(os.Args[0], helperBin); err != nil {
		t.Fatalf("复制测试 helper 到工作区失败: %v", err)
	}
	// lateFile 必须放在 AppContainer 可写的 ws 内——若在 ws 外（未授权 home），即使树未杀净也会因 ACL 拒绝写不入，
	// 用 ACL 拒绝冒充树杀实证（reviewer blocker #2）。guard.kill 负控在 cmd/plugin-shell 中单独实证。
	lateFile := filepath.Join(ws, "late-after-timeout.txt")

	shellCmd := "\"" + helperBin + "\" -test.run=^TestExecutorContractHelperProcess$ -- tree-parent \"" + lateFile + "\""
	cfg := ExecConfig{
		BinaryPath: bin,
		WorkDir:    ws,
		TmpDir:     filepath.Join(home, "tmp-t"),
		Timeout:    1500 * time.Millisecond,
		RiskLevel:  "L2",
	}
	start := time.Now()
	res, err := Execute(cfg, ActionRequest{ActionID: "act-win-timeout", ActionType: "shell.execute", Target: shellCmd})
	elapsed := time.Since(start)
	t.Logf("win timeout Execute returned after %v: res=%+v err=%v", elapsed, res, err)
	if err != nil {
		t.Fatalf("期望 worker 结构化超时 result（err=nil）而非外层 Execute error/executor timeout: err=%v (elapsed=%v)", err, elapsed)
	}
	if res == nil || res.Status != "failure" {
		t.Fatalf("期望 status=failure 的 worker 超时结果: %+v", res)
	}
	if !strings.Contains(res.Error, "command timeout after 1500ms") {
		t.Fatalf("必须包含 worker 精确超时信息 %q（非外层 executor: timeout）: %q", "command timeout after 1500ms", res.Error)
	}
	if strings.Contains(res.Error, "executor: timeout") {
		t.Fatalf("外层 executor timeout 不得冒充 worker 超时结果: %q", res.Error)
	}
	if strings.Contains(res.Error, "exit status 127") || strings.Contains(res.Error, "exit status 126") || strings.Contains(res.Error, "Access is denied") {
		t.Fatalf("探针/夹具未真实执行（127/126/AccessDenied）不得冒充超时: %q", res.Error)
	}
	if elapsed < cfg.Timeout {
		t.Fatalf("耗时 %v 小于超时阈值 %v——即时失败不得冒充超时", elapsed, cfg.Timeout)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("超时返回过慢（%v > 15s）", elapsed)
	}

	// 孙进程若未被整树绞杀，会在 t≈3s 写入可写 ws 内的 lateFile。
	time.Sleep(4 * time.Second)
	if _, statErr := os.Stat(lateFile); !os.IsNotExist(statErr) {
		t.Fatalf("CRITICAL: 超时后孙进程仍存活写入可写 ws 内文件（树未杀净）: %s stat=%v", lateFile, statErr)
	}
}
