//go:build !windows

package pluginrunner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDarwinSeatbeltArgs_RejectsUnresolvedPath — layer: contract, lane: routine。
// 任一 Seatbelt 路径 canonicalization 失败都必须拒绝启动，不能退回原始敏感路径。
func TestDarwinSeatbeltArgs_RejectsUnresolvedPath(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-plugin")
	launch, err := canonicalizeDarwinSeatbeltLaunch(dir, dir, dir, missing, nil)
	if err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("不存在的二进制必须使 canonicalization fail-closed: launch=%+v err=%v", launch, err)
	}
}

// TestDarwinSeatbeltArgs_RejectsHomeLookupFailure — layer: contract, lane: routine。
func TestDarwinSeatbeltArgs_RejectsHomeLookupFailure(t *testing.T) {
	dir := t.TempDir()
	homeErr := errors.New("injected home lookup failure")
	launch, err := canonicalizeDarwinSeatbeltLaunch(dir, dir, dir, dir, homeErr)
	if !errors.Is(err, homeErr) {
		t.Fatalf("home 查询错误不得被忽略: launch=%+v err=%v", launch, err)
	}
}

// TestDarwinSeatbeltArgs_UseCanonicalTargetBinary — layer: contract, lane: routine。
// TARGET_BINARY 与实际 `--` 后二进制必须同为 EvalSymlinks 后的真实路径。
func TestDarwinSeatbeltArgs_UseCanonicalTargetBinary(t *testing.T) {
	dir := t.TempDir()
	realBin := filepath.Join(dir, "real-plugin")
	if err := os.WriteFile(realBin, []byte("fixture"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkBin := filepath.Join(dir, "plugin-link")
	if err := os.Symlink(realBin, linkBin); err != nil {
		t.Fatal(err)
	}
	resolvedBin, err := filepath.EvalSymlinks(realBin)
	if err != nil {
		t.Fatal(err)
	}
	launch, err := canonicalizeDarwinSeatbeltLaunch(dir, dir, dir, linkBin, nil)
	if err != nil {
		t.Fatalf("存在的路径 canonicalization 不应失败: %v", err)
	}
	if launch.binary != resolvedBin {
		t.Fatalf("binary=%q，希望规范化路径 %q", launch.binary, resolvedBin)
	}
	args := launch.args(filepath.Join(dir, "profile.sb"), []string{"arg1"})
	if args[len(args)-2] != resolvedBin || args[len(args)-1] != "arg1" {
		t.Fatalf("实际执行路径/参数不符: %v", args)
	}
	foundTarget := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-D" && args[i+1] == "TARGET_BINARY="+resolvedBin {
			foundTarget = true
		}
		if args[i] == "-D" && args[i+1] == "TARGET_BINARY="+linkBin {
			t.Fatalf("TARGET_BINARY 仍使用符号链接而非实际执行路径: %v", args)
		}
	}
	if !foundTarget {
		t.Fatalf("缺少规范化 TARGET_BINARY: %v", args)
	}
}

// TestDarwinSeatbeltArgs_RelativeBinaryBecomesAbsolute — layer: contract, lane: routine。
// EvalSymlinks 可保留相对路径；cmd.Dir=workspace 后该路径会改变含义，因此必须先 Abs。
func TestDarwinSeatbeltArgs_RelativeBinaryBecomesAbsolute(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "relative-plugin"), []byte("fixture"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldWD); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	}()
	launch, err := canonicalizeDarwinSeatbeltLaunch(dir, dir, dir, "relative-plugin", nil)
	if err != nil {
		t.Fatalf("存在的相对 binary 不应 canonicalization 失败: %v", err)
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantBinary := filepath.Join(resolvedDir, "relative-plugin")
	if !filepath.IsAbs(launch.binary) || launch.binary != wantBinary {
		t.Fatalf("相对 binary 未固定为启动前绝对路径: got=%q want=%q", launch.binary, wantBinary)
	}
}
