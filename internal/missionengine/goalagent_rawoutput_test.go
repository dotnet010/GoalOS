package missionengine

// goalagent_rawoutput_test.go —— 原始输出落盘路径守护测试（2026-09-14）。
//
// ── 被守护的缺陷（已实测确证）─────────────────────────────────────────────
//
// `planInternal` 曾把调试用原始输出硬编码写到字面量 `"/tmp/llm-raw-<goalID>.json"`：
//
//	rawFile := fmt.Sprintf("/tmp/llm-raw-%s.json", ctx.GoalID)
//	os.WriteFile(rawFile, []byte(content), 0644)   // ← error 被丢弃
//	log.Printf("... written to %s", rawFile)       // ← 无条件声称"已写"
//
// Windows 原生 API **不认识** Git Bash 的 `/tmp`——它把 `/tmp/...` 解析成**当前盘**的
// `\tmp\...`（如 `D:\tmp\...`），该目录不存在 ⇒ 写盘 ENOENT。错误被丢弃且日志无条件声称成功，
// 于是 S3b 记录里出现「报错称已存原始输出 /tmp/llm-raw-goal_ignition_001.json，但全盘搜索无此文件」
// 的**存证落空**（`stub追踪清单.md` 三-AS 节）。
//
// ── 判据设计（**双边**，防恒真）──────────────────────────────────────────
//
// ① 成功侧：路径必须落在 `os.TempDir()` **之下**，且内容可回读——
//    硬编码 `"/tmp/..."` 的旧实现**必然**违反（解析到盘符根，不在 `os.TempDir()` 之下）。
// ② 失败侧：写盘失败必须**返回空路径 + 错误**——若退化为"永远返回非空路径"，
//    调用方又会声称「已存原始输出」。两侧合起来才钉住「可观测」这一契约。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWriteRawOutput_LandsInTempDir 断言落盘路径在 `os.TempDir()` 之下、内容可回读。
//
// 承重性：把 `writeRawOutput` 的路径改回硬编码 `"/tmp/llm-raw-%s.json"` ⇒ 本断言转红
// （Windows 上解析为当前盘 `\tmp\...`，`filepath.Dir` 不等于 `os.TempDir()`）。
func TestWriteRawOutput_LandsInTempDir(t *testing.T) {
	const content = `{"nodes":[],"edges":[]}`
	path, err := writeRawOutput("goal_rawoutput_ut", content)
	if err != nil {
		t.Fatalf("writeRawOutput 失败: %v", err)
	}
	defer os.Remove(path)

	if dir := filepath.Dir(path); dir != os.TempDir() {
		t.Errorf("落盘目录 = %q，期望 os.TempDir() = %q——"+
			"不在 temp 之下正是 Windows 上 \"/tmp/...\" 被解析成当前盘 \\tmp\\ 的缺陷形态", dir, os.TempDir())
	}
	got, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("回读 %s 失败: %v", path, rerr)
	}
	if string(got) != content {
		t.Errorf("落盘内容不符: got %q, want %q", string(got), content)
	}
}

func TestWriteRawOutput_SanitizesSensitiveMaterial(t *testing.T) {
	const canary = "sk-ant-round10Canary0123456789"
	content := `{"nodes":[{"id":"1","target":"` + canary + `"}],"edges":[]}`
	path, err := writeRawOutput("goal_rawoutput_sanitize_ut", content)
	if err != nil {
		t.Fatalf("writeRawOutput 失败: %v", err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), canary) || !strings.Contains(string(got), "[REDACTED]") {
		t.Fatalf("原始参数落盘必须脱敏，实得 %q", got)
	}
}

// TestWriteRawOutput_GoalIDWithSeparators_StaysInTempDir 断言含路径分隔符的 goalID
// **不会**把文件写出 temp 目录之外（goalID 源自目标，属外部输入）。
func TestWriteRawOutput_GoalIDWithSeparators_StaysInTempDir(t *testing.T) {
	path, err := writeRawOutput(`..\..\evil/goal`, "x")
	if err != nil {
		t.Fatalf("writeRawOutput 失败: %v", err)
	}
	defer os.Remove(path)

	if dir := filepath.Dir(path); dir != os.TempDir() {
		t.Errorf("goalID 含分隔符时逃出 temp：dir = %q，期望 %q", dir, os.TempDir())
	}
	if base := filepath.Base(path); strings.ContainsAny(base, `/\`) {
		t.Errorf("文件名仍含路径分隔符: %q", base)
	}
}

// TestWriteRawOutput_FailureReturnsEmptyPath 断言写盘失败时返回**空路径 + 错误**。
//
// 承重性：这是「报错不得声称『已存原始输出』」的判据载体。若把失败分支改成
// 「失败仍返回原路径」，本断言转红。
func TestWriteRawOutput_FailureReturnsEmptyPath(t *testing.T) {
	// 把 os.TempDir() 指向一个**不存在**的目录 ⇒ 写盘必然失败。
	// （os.TempDir() 每次调用都读环境变量，故 t.Setenv 生效；三个键覆盖 Windows/Unix。）
	missing := filepath.Join(os.TempDir(), "goalos-nonexistent-tmpdir-ut", "nope")
	t.Setenv("TMPDIR", missing) // Unix
	t.Setenv("TMP", missing)    // Windows
	t.Setenv("TEMP", missing)   // Windows

	path, err := writeRawOutput("goal_rawoutput_fail_ut", "x")
	if err == nil {
		os.Remove(path)
		t.Fatalf("temp 目录不存在时写盘竟成功（path=%q）——写盘失败必须可观测", path)
	}
	if path != "" {
		t.Errorf("写盘失败却返回非空路径 %q——调用方会据此声称『已存原始输出』", path)
	}
}
