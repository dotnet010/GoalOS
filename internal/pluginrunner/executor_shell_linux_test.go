//go:build linux

// executor_shell_linux_test.go — Linux 普通用户 bwrap + seccomp shell 沙箱实证测试（round41）。
//
// layer: contract / integration, lane: platform/routine（普通 uid 非 root、无需 sudo/建账户）
// 环境边界：Ubuntu 24.04 授权测试机（bwrap 0.9.0, goalos-bwrap AppArmor profile）。
// 诚实性：bwrap/AppArmor 不可用时测试 FAIL（绝不 SKIP 冒充 PASS，绝不裸跑回退）。
package pluginrunner

import (
	"crypto/rand"
	"encoding/hex"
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
	out := filepath.Join(t.TempDir(), "plugin-shell")
	cmd := exec.Command(goBin, "build", "-trimpath", "-buildvcs=false", "-o", out, "./cmd/plugin-shell")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build plugin-shell failed: %v\n%s", err, output)
	}
	return out
}

func testNonceHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func setupIsolatedHomeWithSecrets(t *testing.T) (home, defaultSecret, customSecret string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	goalosDir := filepath.Join(home, ".goalos")
	if err := os.MkdirAll(filepath.Join(goalosDir, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	defaultSecret = filepath.Join(goalosDir, "secrets.key")
	if err := os.WriteFile(defaultSecret, []byte("goalos-canary-default-key-not-real-a1"), 0600); err != nil {
		t.Fatal(err)
	}
	customDir := filepath.Join(home, "custom-keystore")
	if err := os.MkdirAll(customDir, 0700); err != nil {
		t.Fatal(err)
	}
	customSecret = filepath.Join(customDir, "primary.key")
	if err := os.WriteFile(customSecret, []byte("goalos-canary-custom-key-not-real-b2"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("secrets:\n  key_path: %q\n", customSecret)
	if err := os.WriteFile(filepath.Join(goalosDir, "config", "daemon.yaml"), []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{defaultSecret, customSecret} {
		fi, err := os.Stat(p)
		if err != nil || fi.Size() == 0 {
			t.Fatalf("secret canary must exist non-empty on host before probe: %s err=%v", p, err)
		}
	}
	return home, defaultSecret, customSecret
}

func TestLinuxSanitizeChildProcess_NoOuterNewNet(t *testing.T) {
	// layer: contract, lane: routine
	cmd := exec.Command("/bin/true")
	sanitizeChildProcess(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr nil")
	}
	if cmd.SysProcAttr.Unshareflags != 0 {
		t.Errorf("外层不得再 CLONE_NEW*（普通用户 CLONE_NEWNET 必 EPERM；命名空间由 bwrap userns 内创建）: Unshareflags=0x%x", cmd.SysProcAttr.Unshareflags)
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Errorf("Pdeathsig=%v want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}
	if !cmd.SysProcAttr.Setpgid {
		t.Errorf("Setpgid 必须为 true（超时/取消进程组绞杀前提）")
	}
}

func TestShellRuntime_LinuxBwrapShellPersistAndBoundary(t *testing.T) {
	// layer: integration, lane: platform (ordinary user bwrap + seccomp, no admin)
	bin := buildPluginShellForTest(t)
	home, defaultSecret, customSecret := setupIsolatedHomeWithSecrets(t)

	if bwrapPath, err := exec.LookPath("bwrap"); err != nil || bwrapPath == "" {
		t.Fatalf("bwrap 前置不可用（Ubuntu 需 bubblewrap + goalos-bwrap AppArmor profile）: err=%v——按纪律 FAIL/BLOCKED 不裸跑", err)
	}

	runAction := func(t *testing.T, target string, timeout time.Duration) (*ExecResult, error) {
		t.Helper()
		cfg := ExecConfig{
			BinaryPath: bin,
			WorkDir:    filepath.Join(home, "Goals", "goal-ws"),
			TmpDir:     filepath.Join(home, "scratch", "tmp-"+testNonceHex(t)),
			Timeout:    timeout,
			RiskLevel:  "L2",
		}
		if cfg.Timeout <= 0 {
			cfg.Timeout = 20 * time.Second
		}
		return Execute(cfg, ActionRequest{
			ActionID:   "act-" + testNonceHex(t),
			ActionType: "shell.execute",
			Target:     target,
			Params:     map[string]interface{}{},
		})
	}

	t.Run("positive_shell_and_persist_ordinary_owner", func(t *testing.T) {
		target := "printf 'hello-%s\\n' world && printf '%s\\n' 'a  b' > spaced.txt && cat spaced.txt"
		res, err := runAction(t, target, 20*time.Second)
		if err != nil {
			t.Fatalf("普通用户沙箱 shell 执行失败: %v", err)
		}
		if res.Status != "success" {
			t.Fatalf("status=%q want success, output=%q err=%q", res.Status, res.Output, res.Error)
		}
		if !strings.Contains(res.Output, "hello-world") || !strings.Contains(res.Output, "a  b") {
			t.Fatalf("输出异常（空格/引号被裂词？）: %q", res.Output)
		}
		hostFile := filepath.Join(home, "Goals", "goal-ws", "spaced.txt")
		data, rerr := os.ReadFile(hostFile)
		if rerr != nil || string(data) != "a  b\n" {
			t.Fatalf("宿主机工作区持久化文件异常: data=%q err=%v", string(data), rerr)
		}
		fi, _ := os.Stat(hostFile)
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Getuid() {
			t.Fatalf("持久化文件属主非普通当前用户: st=%+v uid=%d", fi.Sys(), os.Getuid())
		}
	})

	t.Run("network_netns_isolation_in_shell", func(t *testing.T) {
		hostDev, err := os.ReadFile("/proc/net/dev")
		if err != nil {
			t.Fatal(err)
		}
		var hostNonLo []string
		for _, line := range strings.Split(string(hostDev), "\n") {
			name, _, ok := strings.Cut(line, ":")
			name = strings.TrimSpace(name)
			if ok && name != "" && name != "lo" {
				hostNonLo = append(hostNonLo, name)
			}
		}
		if len(hostNonLo) == 0 {
			t.Fatal("宿主机无非 lo 网卡——网络命名空间隔离测试无判别力")
		}
		res, err := runAction(t, "cat /proc/net/dev", 20*time.Second)
		if err != nil || res.Status != "success" {
			t.Fatalf("沙箱内 cat /proc/net/dev 失败: res=%+v err=%v", res, err)
		}
		if !strings.Contains(res.Output, "lo:") {
			t.Fatalf("沙箱 netns 未见 lo: %q", res.Output)
		}
		for _, iface := range hostNonLo {
			if strings.Contains(res.Output, iface+":") {
				t.Fatalf("CRITICAL: 沙箱内可见宿主外部网卡 %q（网络命名空间未隔离）: %q", iface, res.Output)
			}
		}
	})

	t.Run("secret_read_negative_default_and_configured", func(t *testing.T) {
		// 探针载体使用沙箱内保证挂载且已被 bwrap 主进程证明可执行的绑定插件二进制（binaryDest），
		// 绝不使用未挂载的宿主测试二进制 os.Args[0]（旧写法在 bwrap tmpfs 根下必 exit 127）。
		wsMain := filepath.Join(home, "Goals", "goal-ws")
		tmpMain := filepath.Join(home, "scratch")
		probeBinInSandbox, _ := linuxBwrapBinaryPlacement(bin, wsMain, tmpMain)

		// 正控：先在可写 ws 内放一个真实文件并 probe-read 成功（errno=0）——证明探针在沙箱内真实执行而非 127。
		if err := os.MkdirAll(wsMain, 0o755); err != nil {
			t.Fatal(err)
		}
		wsReadable := filepath.Join(wsMain, "probe-readable-canary.txt")
		if err := os.WriteFile(wsReadable, []byte("goalos-probe-positive-canary"), 0o644); err != nil {
			t.Fatal(err)
		}
		posProbeCmd := "'" + probeBinInSandbox + "' __goalos-probe read '" + wsReadable + "'"
		posRes, posErr := runAction(t, posProbeCmd, 20*time.Second)
		if posErr != nil {
			t.Fatalf("沙箱内探针正控执行协议失败: %v", posErr)
		}
		if posRes.Status != "success" || !strings.Contains(posRes.Output, "PROBE-ERRNO=0") {
			t.Fatalf("探针正控未成功（若 exit 127/126 说明探针路径未挂载或不可执行）: status=%s out=%q err=%q", posRes.Status, posRes.Output, posRes.Error)
		}

		for _, pair := range []struct{ path, canary string }{
			{defaultSecret, "goalos-canary-default-key-not-real-a1"},
			{customSecret, "goalos-canary-custom-key-not-real-b2"},
		} {
			res, err := runAction(t, "cat '"+pair.path+"'", 20*time.Second)
			if err != nil {
				t.Fatalf("secret 读取负例协议失败（应返回 HMAC result failure 而非崩溃）: %v", err)
			}
			combined := res.Output + "\n" + res.Error
			if res.Status == "success" {
				t.Fatalf("CRITICAL: 沙箱 shell 竟读出 secret: path=%s", pair.path)
			}
			if strings.Contains(combined, pair.canary) {
				t.Fatalf("CRITICAL: secret 内容泄漏到输出: path=%s", pair.path)
			}
			if strings.Contains(combined, "No such file") {
				t.Fatalf("拒绝证据为文件不存在（ENOENT/file-missing）而非真实边界遮蔽: path=%s combined=%q", pair.path, combined)
			}

			// 数字 errno 级负证：沙箱内用已挂载的插件二进制 __goalos-probe read，必须 code!=0 且 errno>0 且非 ENOENT(2)/ENOTDIR(20)/127。
			probeTarget := "'" + probeBinInSandbox + "' __goalos-probe read '" + pair.path + "'"
			pres, perr := runAction(t, probeTarget, 20*time.Second)
			if perr != nil {
				t.Fatalf("shell 内数字 read 探针协议失败: %v", perr)
			}
			en, ok := probeErrnoFromOutput(pres.Output)
			t.Logf("shell probe-read %s -> status=%s errno=%d (parsed=%v) out=%q err=%q", pair.path, pres.Status, en, ok, pres.Output, pres.Error)
			if strings.Contains(pres.Error, "exit status 127") || strings.Contains(pres.Error, "exit status 126") || en == 127 {
				t.Fatalf("探针未真实执行（exit 127/126 非沙箱拒绝证据）: status=%s err=%q out=%q", pres.Status, pres.Error, pres.Output)
			}
			if pres.Status != "failure" || !ok || en <= 0 || en == 2 || en == int(syscall.ENOTDIR) {
				t.Fatalf("数字负证不合格（必须 code!=0 且 errno>0 非 ENOENT/ENOTDIR）: status=%s errno=%d parsed=%v out=%q", pres.Status, en, ok, pres.Output)
			}
		}
	})

	t.Run("outside_write_denied_EROFS_not_missing", func(t *testing.T) {
		targetPath := "/usr/r41-deny-" + testNonceHex(t) + ".txt"
		res, err := runAction(t, "echo leak > "+targetPath, 20*time.Second)
		if err != nil {
			t.Fatalf("越界写负例协议失败: %v", err)
		}
		combined := res.Output + "\n" + res.Error
		if res.Status == "success" {
			t.Fatalf("CRITICAL: 沙箱 shell 写入 /usr 成功")
		}
		if strings.Contains(combined, "No such file") {
			t.Fatalf("越界写拒绝为目录不存在而非只读/权限边界: %q", combined)
		}
		if !strings.Contains(combined, "Read-only file system") && !strings.Contains(combined, "Permission denied") {
			t.Fatalf("期望只读/权限拒绝信息，实际: %q", combined)
		}
		if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
			t.Fatalf("宿主 /usr 不应出现探针文件: stat err=%v", err)
		}
	})

	t.Run("large_output_bounded_below_64kib_scanner_cap", func(t *testing.T) {
		// 纯 sh 内建循环输出 128,000 字节——旧 CombinedOutput 单行 >64KiB 击穿 bufio.Scanner 上限。
		target := `i=0; while [ "$i" -lt 8000 ]; do printf 'abcdefgh01234567'; i=$((i+1)); done`
		res, err := runAction(t, target, 25*time.Second)
		if err != nil {
			t.Fatalf("大输出经 64KiB scanner 传输失败（疑似未截断到上限以下）: %v", err)
		}
		if res.Status != "success" {
			t.Fatalf("大输出命令本身成功应报 success（截断标注而非失败）: status=%s err=%s", res.Status, res.Error)
		}
		if len(res.Output) == 0 || len(res.Output) >= 128000 || len(res.Output) > 60000 {
			t.Fatalf("大输出未截断到安全上限: len=%d", len(res.Output))
		}
	})
}

func TestShellRuntime_LinuxWorkerAndFrontendSeccompTopology(t *testing.T) {
	// layer: integration, lane: platform
	bin := buildPluginShellForTest(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	script := `wp=$PPID; fp=$(cut -d' ' -f4 /proc/$wp/stat); echo "FE_SEC=$(sed -n 's/^Seccomp:[[:space:]]*//p' /proc/$fp/status)"; echo "WK_SEC=$(sed -n 's/^Seccomp:[[:space:]]*//p' /proc/$wp/status)"; echo "WK_CMD=$(tr '\0' ' ' < /proc/$wp/cmdline)"`
	cfg := ExecConfig{
		BinaryPath: bin,
		WorkDir:    filepath.Join(home, "ws"),
		TmpDir:     filepath.Join(home, "tmp"),
		Timeout:    20 * time.Second,
		RiskLevel:  "L2",
	}
	res, err := Execute(cfg, ActionRequest{ActionID: "act-topo-1", ActionType: "shell.execute", Target: script})
	if err != nil || res.Status != "success" {
		t.Fatalf("拓扑探针执行失败: res=%+v err=%v", res, err)
	}
	lines := strings.Split(res.Output, "\n")
	kv := map[string]string{}
	for _, l := range lines {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			kv[k] = v
		}
	}
	t.Logf("topology: FE_SEC=%q WK_SEC=%q WK_CMD=%q", kv["FE_SEC"], kv["WK_SEC"], kv["WK_CMD"])
	if kv["FE_SEC"] != "2" {
		t.Errorf("前端主线程必须已加载 seccomp filter（Seccomp: 2），实际 %q", kv["FE_SEC"])
	}
	if kv["WK_SEC"] != "0" {
		t.Errorf("worker 必须在 seccomp Apply 之前创建（Seccomp: 0），实际 %q", kv["WK_SEC"])
	}
	if !strings.Contains(kv["WK_CMD"], "__goalos-shell-worker") {
		t.Errorf("worker cmdline 应带专用 worker 标记且不含 shell 参数: %q", kv["WK_CMD"])
	}
}

func TestShellRuntime_LinuxShellTimeoutKillsWholeTree(t *testing.T) {
	// layer: integration, lane: platform
	bin := buildPluginShellForTest(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := filepath.Join(home, "Goals", "ws-t")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	// 将测试二进制 staging 到已绑定可写的 ws 内——保证 bwrap 沙箱内挂载可见，不会 exit 127。
	helperBin := filepath.Join(ws, "tree-helper")
	if err := copyExecutableFile(os.Args[0], helperBin); err != nil {
		t.Fatalf("stage 测试 helper 到可写 ws 失败: %v", err)
	}
	// lateFile 必须放在绑定可写的 ws 内——放在 ws 外会因未挂载/只读导致孙进程即使存活也写不进，冒充树杀证据。
	lateFile := filepath.Join(ws, "late-after-timeout.txt")

	shellCmd := "'" + helperBin + "' -test.run=^TestExecutorContractHelperProcess$ -- tree-parent '" + lateFile + "'"
	cfg := ExecConfig{
		BinaryPath: bin,
		WorkDir:    ws,
		TmpDir:     filepath.Join(home, "tmp-t"),
		Timeout:    1500 * time.Millisecond,
		RiskLevel:  "L2",
	}
	start := time.Now()
	res, err := Execute(cfg, ActionRequest{ActionID: "act-timeout-tree", ActionType: "shell.execute", Target: shellCmd})
	elapsed := time.Since(start)
	t.Logf("timeout Execute returned after %v: res=%+v err=%v", elapsed, res, err)
	if elapsed > 8*time.Second {
		t.Fatalf("超时绞杀过慢（%v > 8s，疑似未杀孙进程或等满 sleep）", elapsed)
	}
	if err != nil {
		t.Fatalf("期望 worker 结构化超时 result（err=nil）而非外层 Execute error（如 executor: timeout / start EPERM）: err=%v", err)
	}
	if res == nil || res.Status != "failure" {
		t.Fatalf("超时动作必须 status=failure: %+v", res)
	}
	if !strings.Contains(res.Error, "command timeout after 1500ms") || strings.Contains(res.Error, "executor: timeout") {
		t.Fatalf("失败原因必须为 worker 精确 command timeout after 1500ms 而非外层超时: %q", res.Error)
	}
	if strings.Contains(res.Error, "exit status 127") || strings.Contains(res.Error, "exit status 126") {
		t.Fatalf("命令退出 127/126（未挂载/不可执行）属即时失败，不得冒充超时: %q", res.Error)
	}
	if elapsed < cfg.Timeout {
		t.Fatalf("Execute 耗时 %v 小于超时阈值 %v——即时失败（如 127）不得冒充超时", elapsed, cfg.Timeout)
	}

	// 孙进程若未被整树绞杀，会在 t≈3s 向可写 ws 内写出 lateFile。
	time.Sleep(4 * time.Second)
	if _, statErr := os.Stat(lateFile); !os.IsNotExist(statErr) {
		t.Fatalf("CRITICAL: 超时后孙进程仍存活并写入了 lateFile（进程组/树未杀净）: %s stat=%v", lateFile, statErr)
	}
}
