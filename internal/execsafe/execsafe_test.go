package execsafe

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	helperEnv     = "GOALOS_EXECSAFE_TEST_HELPER"
	helperEnvMode = "stdio"
)

// TestExecSafeHelperProcess — layer: integration 的进程夹具，lane: routine。
// 只有父测试精确选择本测试且设置环境时才进入子进程行为；常规包运行直接 PASS。
func TestExecSafeHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != helperEnvMode {
		return
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(11)
	}
	if len(raw) != 0 {
		os.Exit(12)
	}
	if _, err := fmt.Fprint(os.Stdout, "stdout-marker"); err != nil {
		os.Exit(13)
	}
	if _, err := fmt.Fprint(os.Stderr, "stderr-marker"); err != nil {
		os.Exit(14)
	}
	os.Exit(0)
}

func helperCommand() *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestExecSafeHelperProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"="+helperEnvMode)
	return cmd
}

// TestStartNilStreamsEOFAndDiscard — layer: integration, lane: routine。
// 真实子进程读到立即 EOF，两路输出真实写入且被丢弃； hosted NUL 拒绝时旧 Start 会在进程创建前失败。
func TestStartNilStreamsEOFAndDiscard(t *testing.T) {
	cmd := helperCommand()
	if err := Start(cmd); err != nil {
		t.Fatalf("null-free Start failed before helper could run: %v", err)
	}
	if cmd.Process == nil {
		t.Fatal("successful Start must expose the child process")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper did not observe immediate EOF and writable outputs: %v", err)
	}
}

// TestStartPreservesExplicitPipes — layer: integration, lane: routine。
// 防线若错误前移到构造器，StdinPipe/StdoutPipe 会以 already set 失败；本测试钉住正确顺序。
func TestStartPreservesExplicitPipes(t *testing.T) {
	cmd := helperCommand()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		t.Fatal(err)
	}
	if err := Start(cmd); err != nil {
		t.Fatalf("Start replaced or rejected explicit pipes: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatalf("close explicit stdin: %v", err)
	}
	raw, readErr := io.ReadAll(stdout)
	if readErr != nil {
		t.Fatalf("read explicit stdout: %v", readErr)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper with explicit pipes failed: %v", err)
	}
	if string(raw) != "stdout-marker" {
		t.Fatalf("explicit stdout identity/content lost: %q", raw)
	}
}

// TestStartPreservesExplicitSharedWriterAndAttributes — layer: integration, lane: routine。
// 同一 writer 的 stdout/stderr 别名、WaitDelay 与 SysProcAttr 必须原样保留。
func TestStartPreservesExplicitSharedWriterAndAttributes(t *testing.T) {
	cmd := helperCommand()
	var shared bytes.Buffer
	cmd.Stdout = &shared
	cmd.Stderr = &shared
	attr := &syscall.SysProcAttr{}
	cmd.SysProcAttr = attr
	cmd.WaitDelay = 17 * time.Second
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Stdout != &shared || cmd.Stderr != &shared {
		t.Fatal("explicit shared writer was replaced")
	}
	if cmd.SysProcAttr != attr || cmd.WaitDelay != 17*time.Second {
		t.Fatal("Start changed process attributes or WaitDelay")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	out := shared.String()
	if !strings.Contains(out, "stdout-marker") || !strings.Contains(out, "stderr-marker") {
		t.Fatalf("shared writer did not receive both streams: %q", out)
	}
}

// TestStartPreparesBeforeReturningOriginalStartError — layer: unit, lane: routine。
// 必然失败的命令不依赖平台 shell；准备幂等且显式 reader 身份不被第二次调用覆盖。
func TestStartPreparesBeforeReturningOriginalStartError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "definitely-missing-executable")
	cmd := exec.Command(missing)
	sentinel := errors.New("execsafe test start error")
	cmd.Err = sentinel
	if err := Start(cmd); err != sentinel {
		t.Fatalf("Start error identity changed: got=%v want=%v", err, sentinel)
	}
	if cmd.Process != nil {
		t.Fatal("failed Start exposed a process")
	}
	stdin, ok := cmd.Stdin.(*strings.Reader)
	if !ok {
		t.Fatalf("nil Stdin was not prepared with an in-memory EOF reader: %T", cmd.Stdin)
	}
	if raw, err := io.ReadAll(stdin); err != nil || len(raw) != 0 {
		t.Fatalf("prepared Stdin is not immediate EOF: raw=%q err=%v", raw, err)
	}
	if cmd.Stdout != io.Discard || cmd.Stderr != io.Discard {
		t.Fatalf("nil outputs were not prepared with io.Discard: stdout=%T stderr=%T", cmd.Stdout, cmd.Stderr)
	}
	if err := Start(cmd); err != sentinel {
		t.Fatalf("second Start error identity changed: got=%v want=%v", err, sentinel)
	}
	if cmd.Stdin != stdin {
		t.Fatal("second Start replaced the already prepared stdin")
	}
}

// TestStartPreservesExplicitEmptyFiles — layer: integration, lane: routine。
// *os.File 是 exec.Cmd 的直接传递路径；三个文件身份与最终字节都必须原样保留。
func TestStartPreservesExplicitEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	files := make([]*os.File, 3)
	for i, name := range []string{"stdin", "stdout", "stderr"} {
		file, err := os.CreateTemp(dir, name+"-*")
		if err != nil {
			t.Fatal(err)
		}
		files[i] = file
		defer file.Close()
	}
	cmd := helperCommand()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = files[0], files[1], files[2]
	if err := Start(cmd); err != nil {
		t.Fatalf("Start with explicit files failed: %v", err)
	}
	if cmd.Stdin != files[0] || cmd.Stdout != files[1] || cmd.Stderr != files[2] {
		t.Fatal("Start replaced an explicit *os.File")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper with explicit files failed: %v", err)
	}
	for i, want := range []string{"", "stdout-marker", "stderr-marker"} {
		if _, err := files[i].Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(files[i])
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != want {
			t.Fatalf("explicit file %d content=%q want=%q", i, raw, want)
		}
	}
}

// TestStartNeverReplacesExplicitConfigurationOnFailure — layer: unit, lane: routine。
// 启动失败也不能把调用方配置的 reader/writer 改成统一默认值。
func TestStartNeverReplacesExplicitConfigurationOnFailure(t *testing.T) {
	stdin := strings.NewReader("explicit-input")
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd := exec.Command(filepath.Join(t.TempDir(), "missing"))
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := Start(cmd); err == nil {
		t.Fatal("missing executable unexpectedly started")
	}
	if cmd.Stdin != stdin || cmd.Stdout != stdout || cmd.Stderr != stderr {
		t.Fatal("explicit stdio identities changed")
	}
	if raw, err := io.ReadAll(stdin); err != nil || string(raw) != "explicit-input" {
		t.Fatalf("explicit stdin was consumed before process start: raw=%q err=%v", raw, err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatal("failed Start wrote into explicit outputs")
	}
}

func TestStartRejectsNilCommand(t *testing.T) {
	if err := Start(nil); err == nil {
		t.Fatal("nil command must fail rather than panic")
	}
}
