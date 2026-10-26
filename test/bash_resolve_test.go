package test

// bash_resolve_test.go —— `resolveVerifiedBash` 的**两侧实机验证**（AT-7，2026-09-14）。
//
// ── 为什么需要两侧证据（缺一不可）────────────────────────────────────────
//
// 「能区分」是**推测**；「跑出来确实一个通过、一个拒绝」才是**证据**。
// 本文件把 resolver 逼进两种真实环境各跑一次，而不是断言"理论上能区分"：
//
//	侧 A   真 Git Bash（`C:\Program Files\Git\usr\bin\bash.exe`） → **必须通过**
//	侧 A2  真 bash 但非 MSYS（`C:\tools\w64devkit\bin\bash.exe`）→ **必须拒绝**（路径语义不同）
//	侧 B   WSL 桩（`C:\WINDOWS\system32\bash.exe`）                → **必须明确拒绝**
//
// 测法是**操控 PATH**（`exec.LookPath` 读 `os.Getenv("PATH")`），
// 把 `LookPath` 逼到只能命中目标二进制——复现 AT-7 的真实触发条件。
//
// 该文件**不叫** `*_contract_test.go`：它是 resolver 的行为验证，
// 不是架构契约断言，不参与 `check-contract-test-assertion.sh` 的计数。

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

const (
	wslStubDir  = `C:\WINDOWS\system32`          // 内含 WSL 桩 bash.exe（Microsoft Bash Launcher）
	gitBashDir  = `C:\Program Files\Git\usr\bin` // 内含真实 Git Bash（MSYS）
	w64devkitDi = `C:\tools\w64devkit\bin`       // 内含真实但**非 MSYS** 的 bash
)

// requireBashIn 把 PATH 收窄到只含 dir，复现「LookPath 只能命中该二进制」。
func requireBashIn(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows 存在多个同名 bash 实现共存")
	}
	if _, err := os.Stat(filepath.Join(dir, "bash.exe")); err != nil {
		t.Skipf("本机无 %s\\bash.exe —— 跳过该侧（探针缺席，不作为通过）", dir)
	}
	t.Setenv("PATH", dir)
}

// TestResolveVerifiedBash_AcceptsGitBash 侧 A：真 Git Bash 必须**通过**。
// 若此用例红，说明修复把合法环境也拒了——那是过度收紧。
func TestResolveVerifiedBash_AcceptsGitBash(t *testing.T) {
	requireBashIn(t, gitBashDir)
	p, err := resolveVerifiedBash()
	if err != nil {
		t.Fatalf("**真 Git Bash 被误拒** —— %v；合法环境将跑不了点火", err)
	}
	if p == "" {
		t.Fatal("解析路径为空")
	}
	t.Logf("✅ 侧 A 通过：真 Git Bash 被接受 —— %s", p)
}

// TestResolveVerifiedBash_RejectsWSLStub 侧 B：WSL 桩必须**明确拒绝**。
// 若此用例红，说明 AT-7 的恒假闸口仍在——断言会再次"从未执行却报失败"。
func TestResolveVerifiedBash_RejectsWSLStub(t *testing.T) {
	requireBashIn(t, wslStubDir)
	p, err := resolveVerifiedBash()
	if err == nil {
		t.Fatalf("**WSL 桩未被拒绝** —— 解析到 %s 并判定可用；"+
			"这会让 ignition_test.sh 从未执行却报「六条断言未通过」（AT-7 恒假闸口）", p)
	}
	t.Logf("✅ 侧 B 通过：WSL 桩被明确拒绝 —— %v", err)
}

// TestResolveVerifiedBash_RejectsNonMSYSBash 侧 A2：真实但非 MSYS 的 bash 必须拒绝。
// 它 `uname -s` 报 `Windows_NT`，路径语义与 MSYS 不同；而驱动向脚本传的是
// `GOALOS_HOME=C:\…` 这类 Windows 路径 ⇒ 一并排除。
func TestResolveVerifiedBash_RejectsNonMSYSBash(t *testing.T) {
	requireBashIn(t, w64devkitDi)
	p, err := resolveVerifiedBash()
	if err == nil {
		t.Fatalf("**非 MSYS 的 bash 未被拒绝** —— 解析到 %s；其路径语义与 MSYS 不同", p)
	}
	t.Logf("✅ 侧 A2 通过：非 MSYS bash 被拒绝 —— %v", err)
}
