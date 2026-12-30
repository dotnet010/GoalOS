//go:build linux

// sandbox_linux_test.go — plugin-shell 在 bwrap 内的前端 seccomp + worker + HMAC 契约测试（round41）。
//
// layer: integration / contract, lane: platform（普通用户 bwrap，零 sudo/账户创建）
// 目标环境：Ubuntu 24.04 授权测试机（bwrap 0.9.0）。bwrap 不可用时 FAIL 不 SKIP 不裸跑。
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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/proctree"
	"github.com/goalos/goalos/pkg/seccomp"
)

type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type bwrapPluginSession struct {
	t        *testing.T
	token    string
	ws       string
	tmpDir   string
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    chan string
	errBuf   *lockedBuf
	exitDone chan struct{}
	exitErr  error
}

func startBwrapPluginSession(t *testing.T, token string) *bwrapPluginSession {
	t.Helper()
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Fatalf("bwrap 前置缺失: %v（FAIL/BLOCKED，绝不裸跑）", err)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(t.TempDir(), "plugin-shell")
	build := exec.Command(goBin, "build", "-o", binPath, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build plugin-shell: %v\n%s", err, out)
	}
	// 构建元数据防回归：移除 //go:debug decoratemappings=0 会恢复 Apply 后的 prctl 堆增长路径。
	metadata := exec.Command(goBin, "version", "-m", binPath)
	if out, err := metadata.CombinedOutput(); err != nil {
		t.Fatalf("inspect plugin-shell build metadata: %v\n%s", err, out)
	} else if !bytes.Contains(out, []byte("DefaultGODEBUG=decoratemappings=0")) {
		t.Fatalf("plugin-shell 缺少 DefaultGODEBUG=decoratemappings=0（Apply 后可能 prctl/SIGSYS）:\n%s", out)
	}

	ws := t.TempDir()
	tmpDir := filepath.Join(t.TempDir(), "tmp")
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		t.Fatal(err)
	}
	// 插件二进制单独 ro-bind 到沙箱独立路径——验证挂载布局不隐藏二进制、不依赖 --ro-bind / /。
	sandboxBin := "/goalos-test-bin/plugin-shell"
	bwrapArgs := []string{
		"--unshare-all", "--unshare-net", "--die-with-parent",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/bin", "/bin", "--symlink", "usr/sbin", "/sbin",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--proc", "/proc", "--dev", "/dev",
		"--dir", "/etc", "--ro-bind", "/etc/ld.so.cache", "/etc/ld.so.cache",
		"--dir", "/goalos-test-bin", "--ro-bind", binPath, sandboxBin,
		"--bind", ws, ws, "--bind", tmpDir, tmpDir,
		"--setenv", "GOALOS_PLUGIN_SANDBOX", "bwrap",
		"--setenv", "HOME", ws,
		"--chdir", ws, "--", sandboxBin,
	}
	cmd := exec.Command("bwrap", bwrapArgs...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + ws}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	errBuf := &lockedBuf{}
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("bwrap start: %v", err)
	}

	s := &bwrapPluginSession{
		t: t, token: token, ws: ws, tmpDir: tmpDir, cmd: cmd, stdin: stdin,
		lines: make(chan string, 64), errBuf: errBuf, exitDone: make(chan struct{}),
	}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 65536), 65536)
		for sc.Scan() {
			s.lines <- strings.TrimSuffix(sc.Text(), "\r")
		}
		close(s.lines)
	}()
	group := proctree.NewLinuxGroup(cmd)
	go func() {
		rootErr, cleanupErr := group.Reap()
		s.exitErr = errors.Join(rootErr, cleanupErr)
		close(s.exitDone)
	}()

	t.Cleanup(func() {
		_ = s.stdin.Close()
		_ = group.Kill() // 已回收时由 proctree 封印，绝不再按旧数值 PGID 发信号。
		s.waitExit(3 * time.Second)
	})

	s.sendPlain(map[string]interface{}{
		"type": "init", "protocol_version": "v2.0-two-line-hmac",
		"session_token": token, "seccomp_profile": seccomp.Default(),
		"workspace": ws, "tmp": tmpDir, "capabilities": []string{"shell.execute"},
	})
	return s
}

func (s *bwrapPluginSession) waitExit(timeout time.Duration) error {
	select {
	case <-s.exitDone:
		return s.exitErr
	case <-time.After(timeout):
		return fmt.Errorf("process did not exit within %v", timeout)
	}
}

func (s *bwrapPluginSession) sendPlain(v interface{}) {
	s.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.stdin.Write(append(data, '\n')); err != nil {
		s.t.Fatalf("write stdin failed: %v (stderr=%s)", err, s.errBuf.String())
	}
}

func (s *bwrapPluginSession) sendRaw(raw string) {
	s.t.Helper()
	if _, err := s.stdin.Write([]byte(raw + "\n")); err != nil {
		s.t.Fatalf("write raw stdin failed: %v", err)
	}
}

func (s *bwrapPluginSession) sendSigned(v interface{}) {
	s.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		s.t.Fatal(err)
	}
	frame := computeHMAC(data, s.token) + "\n" + string(data) + "\n"
	if _, err := s.stdin.Write([]byte(frame)); err != nil {
		s.t.Fatalf("write signed stdin failed: %v (stderr=%s)", err, s.errBuf.String())
	}
}

func (s *bwrapPluginSession) nextLine(timeout time.Duration) (string, bool) {
	select {
	case l, ok := <-s.lines:
		return l, ok
	case <-time.After(timeout):
		return "", false
	}
}

// readSignedFrame 读两行 HMAC 帧并严格验签（HMAC 错误即测试失败）。
func (s *bwrapPluginSession) readSignedFrame(timeout time.Duration) (map[string]interface{}, int, error) {
	s.t.Helper()
	// 协议行已不可读时，只在失败诊断路径给 cmd.Wait 最多 1s 收尾窗口，
	// 记录 SIGSYS/exit code；成功路径与产品超时时长均不放宽。
	line1, ok := s.nextLine(timeout)
	if !ok {
		return nil, 0, fmt.Errorf("plugin stdout EOF or timeout before HMAC line; exit=%v; stderr=%s", s.waitExit(time.Second), s.errBuf.String())
	}
	if len(line1) != 64 {
		s.t.Fatalf("第一行非 64 hex HMAC（协议被污染）: %q", line1)
	}
	line2, ok := s.nextLine(5 * time.Second)
	if !ok {
		return nil, 0, fmt.Errorf("plugin stdout EOF or timeout after HMAC line; exit=%v; stderr=%s", s.waitExit(time.Second), s.errBuf.String())
	}
	if len(line2) >= 65536 {
		return nil, len(line2), fmt.Errorf("JSON payload 行达到/超过 65536 scanner 上限: len=%d", len(line2))
	}
	if computeHMAC([]byte(line2), s.token) != line1 {
		s.t.Fatalf("HMAC 验签失败: hmacLine=%s payload=%s", line1, line2)
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(line2), &m); err != nil {
		s.t.Fatalf("payload 非合法 JSON: %v (%q)", err, line2)
	}
	return m, len(line2), nil
}

func TestPluginShell_LinuxSandboxedFrontendWorkerAndHMAC(t *testing.T) {
	// layer: integration, lane: platform
	token := "known-session-token-canary-r41-0123456789abcdef"
	s := startBwrapPluginSession(t, token)

	// (1) 未签名 execute 在沙箱模式必须拒绝，且 shell 副作用为零。
	s.sendPlain(map[string]interface{}{
		"type": "execute", "action_id": "act-unsigned", "action_type": "shell.execute",
		"target": "echo forged > unsigned.txt", "params": map[string]interface{}{}, "timeout_ms": 3000,
	})
	m, _, err := s.readSignedFrame(10 * time.Second)
	if err != nil {
		t.Fatalf("(1) 未签名 execute 后未收到签名拒绝帧（旧实现可能已崩溃/执行）: %v", err)
	}
	if m["type"] != "error" || m["code"] != "ipc_security_violation" {
		t.Fatalf("(1) 期望签名 error code=ipc_security_violation，实际: %v", m)
	}
	if _, err := os.Stat(filepath.Join(s.ws, "unsigned.txt")); !os.IsNotExist(err) {
		t.Fatalf("(1) 未签名 execute 竟产生副作用文件: err=%v", err)
	}

	// (2) 篡改 HMAC 的 execute 必须拒绝为 ipc_security_violation，副作用为零。
	badData := []byte(`{"type":"execute","action_id":"act-tamper","action_type":"shell.execute","target":"echo forged > tamper.txt","timeout_ms":3000}`)
	s.sendRaw(computeHMAC(badData, "wrong-token-for-hmac") + "\n" + string(badData))
	mt, _, err := s.readSignedFrame(10 * time.Second)
	if err != nil {
		t.Fatalf("(2) 篡改 HMAC execute 后未收到签名拒绝: %v", err)
	}
	if mt["type"] != "error" || mt["code"] != "ipc_security_violation" {
		t.Fatalf("(2) 期望 ipc_security_violation，实际: %v", mt)
	}
	if _, err := os.Stat(filepath.Join(s.ws, "tamper.txt")); !os.IsNotExist(err) {
		t.Fatalf("(2) 篡改 execute 竟产生副作用文件: err=%v", err)
	}

	// (3) 合法签名 execute：shell 真执行 + 文件持久化 + 精确 action_id。
	s.sendSigned(map[string]interface{}{
		"type": "execute", "action_id": "act-pos-1", "action_type": "shell.execute",
		"target": "echo shell-real-ok > persisted.txt && cat persisted.txt && pwd", "timeout_ms": 8000,
	})
	mp, _, err := s.readSignedFrame(12 * time.Second)
	if err != nil {
		t.Fatalf("(3) 合法签名 shell execute 失败: %v", err)
	}
	if mp["type"] != "result" || mp["action_id"] != "act-pos-1" || mp["status"] != "success" {
		t.Fatalf("(3) result 字段不符: %v", mp)
	}
	outStr, _ := mp["output"].(string)
	if !strings.Contains(outStr, "shell-real-ok") || !strings.Contains(outStr, s.ws) {
		t.Fatalf("(3) shell 输出异常: %q", outStr)
	}
	if data, err := os.ReadFile(filepath.Join(s.ws, "persisted.txt")); err != nil || string(data) != "shell-real-ok\n" {
		t.Fatalf("(3) 宿主机持久化文件异常: %q err=%v", string(data), err)
	}

	// (4) 拓扑：前端 Seccomp=2、worker Seccomp=0（Apply 前拉起）、worker 环境/cmdline 不含 sessionToken。
	probeScript := `wp=$PPID; fp=$(cut -d' ' -f4 /proc/$wp/stat); echo "FE_SEC=$(sed -n 's/^Seccomp:[[:space:]]*//p' /proc/$fp/status)"; echo "WK_SEC=$(sed -n 's/^Seccomp:[[:space:]]*//p' /proc/$wp/status)"; echo "WK_ENV_BEGIN"; tr '\0' '\n' < /proc/$wp/environ; echo "WK_CMD_BEGIN"; tr '\0' ' ' < /proc/$wp/cmdline; echo; echo "SELF_ENV_BEGIN"; env`
	s.sendSigned(map[string]interface{}{
		"type": "execute", "action_id": "act-topo-1", "action_type": "shell.execute",
		"target": probeScript, "timeout_ms": 8000,
	})
	mt2, _, err := s.readSignedFrame(12 * time.Second)
	if err != nil || mt2["status"] != "success" {
		t.Fatalf("(4) 拓扑探针失败: %v m=%v", err, mt2)
	}
	out := mt2["output"].(string)
	vals := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			vals[k] = v
		}
	}
	if vals["FE_SEC"] != "2" || vals["WK_SEC"] != "0" {
		t.Errorf("(4) seccomp 拓扑错误: FE_SEC=%q WK_SEC=%q want 2/0", vals["FE_SEC"], vals["WK_SEC"])
	}
	if !strings.Contains(out, "__goalos-shell-worker") {
		t.Errorf("(4) worker cmdline 未见专用 worker 标记: %s", out)
	}
	if strings.Contains(out, token) {
		t.Errorf("(4) CRITICAL: sessionToken 泄漏到 worker 环境/cmdline 或 shell env")
	}

	// (5) shutdown 干净退出 0。
	s.sendSigned(map[string]interface{}{"type": "shutdown", "reason": "completed"})
	if err := s.waitExit(3 * time.Second); err != nil {
		t.Fatalf("(5) shutdown 后未在 3s 内 exit 0: %v", err)
	}
}

func TestPluginShell_LinuxLargeOutputControlBytesBelow64KiB(t *testing.T) {
	// layer: integration, lane: platform
	s := startBwrapPluginSession(t, "large-out-token-0123456789abcdef")
	// 6000 次输出 '\001\002abc'（30KB 原始字节，JSON 转义后约 200KB 单行）——考验 JSON 膨胀后的字节预算。
	target := `i=0; while [ "$i" -lt 6000 ]; do printf '\001\002abc'; i=$((i+1)); done`
	s.sendSigned(map[string]interface{}{
		"type": "execute", "action_id": "act-large-1", "action_type": "shell.execute",
		"target": target, "timeout_ms": 10000,
	})
	m, jsonLen, err := s.readSignedFrame(15 * time.Second)
	if err != nil {
		t.Fatalf("大输出控制字节 JSON 传输击穿 64KiB scanner 或未返回完整帧: %v", err)
	}
	if m["status"] != "success" || m["action_id"] != "act-large-1" {
		t.Fatalf("大输出命令应成功且 action_id 匹配: %v", m)
	}
	outStr, _ := m["output"].(string)
	if len(outStr) == 0 || len(outStr) >= 30000 {
		t.Fatalf("output 应被截断保留前缀而非原样 30KB 或空: len=%d", len(outStr))
	}
	t.Logf("large control-byte output bounded: outputLen=%d jsonLineLen=%d", len(outStr), jsonLen)
}
