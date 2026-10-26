// presence_compliance_test.go — `PresenceComplianceAnalyzer` 的判据边界（AT-7 系统性修复）。
//
// 为什么必须钉边界：这条闸的价值**全在"放行什么"上**——若它把正解范式（bwrap 的实证 spawn、
// tailnet 的执行+解析）也判违规，就会被"为消除红灯而放宽判据"的正当压力推倒
// （与 `EmptyBodyAnalyzer` 未接入 vettool 的成因同型）。故逐条固定：
//
//	A 违规：解析结果**丢弃**（`_`）
//	B 违规：取了变量但**从不执行**
//	C 通过：紧跟 `exec.Command(解析值, …)` —— **bwrap 实证 spawn 范式**
//	D 通过：`exec.CommandContext(ctx, 解析值, …)` —— **tailnet 范式**
//	E ★ 回归：error 变量**不叫 `err`**（`pythonExe, pyErr := …`）时，
//	   须识别出 `pythonExe` 是路径、`pyErr` 不是——按**类型**判定而非按名猜
//	   （实例③ 的实际形态；曾按名猜 ⇒ 误取 `pyErr`）
package analysis

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// analyzePresenceSource 对单份源码运行 PresenceComplianceAnalyzer，返回诊断文本集合。
// **必须全量类型检查**——判据依赖 `pass.TypesInfo.TypeOf` 区分 string（路径）与 error。
func analyzePresenceSource(t *testing.T, src string) []string {
	t.Helper()

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "probe.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	// ⚠️ **三个 map 一个都不能少**（生产 `go vet` 全部填好，测试漏填即失真）：
	//
	//	`Types` —— 表达式类型（`exec.LookPath(...)` 这类）
	//	`Defs`  —— `:=` **定义**的标识符（`if _, err := …` 里的 `err` 在此，不在 Types）
	//	`Uses`  —— 引用处的标识符
	//
	// `types.Info.TypeOf` 查 `Types` 不中会退到 `ObjectOf`（查 `Defs`/`Uses`）。
	// 只填 `Types` ⇒ 被 `:=` 定义的标识符恒判为"无类型" ⇒ 分析器走降级分支 ⇒
	// **类型相关用例测了个寂寞**（曾实际踩到：应通过的 bwrap/tailnet 范式全被误报为
	// "结果被丢弃"，随后 `_`-形态又被误报成解析出 `err`）。
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("probe", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("类型检查失败: %v", err)
	}

	var got []string
	pass := &analysis.Pass{
		Analyzer:  PresenceComplianceAnalyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		ResultOf:  map[*analysis.Analyzer]any{inspect.Analyzer: inspector.New([]*ast.File{f})},
		Report:    func(d analysis.Diagnostic) { got = append(got, d.Message) },
	}
	if _, err := runPresenceCompliance(pass); err != nil {
		t.Fatalf("分析失败: %v", err)
	}
	return got
}

// ── A 违规：解析结果被丢弃（`_`）─────────────────────────────────

func TestPresence_DiscardedResult_Reported(t *testing.T) {
	src := `package p

import "os/exec"

func probe() bool {
	if _, err := exec.LookPath("sandbox-exec"); err == nil {
		return true
	}
	return false
}
`
	got := analyzePresenceSource(t, src)
	if len(got) != 1 {
		t.Fatalf("结果被丢弃应判 1 条违规，实得 %d 条: %v", len(got), got)
	}
	if !strings.Contains(got[0], "结果被丢弃") {
		t.Errorf("诊断未指出「结果被丢弃」: %q", got[0])
	}
}

// ── B 违规：取了变量但从不执行 ────────────────────────────────────

func TestPresence_ResolvedButNeverSpawned_Reported(t *testing.T) {
	src := `package p

import (
	"fmt"
	"os/exec"
)

func probe() {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		return
	}
	fmt.Println(bin)
}
`
	got := analyzePresenceSource(t, src)
	if len(got) != 1 {
		t.Fatalf("取了变量却不执行应判 1 条违规，实得 %d 条: %v", len(got), got)
	}
	if !strings.Contains(got[0], "bin") {
		t.Errorf("诊断未指名解析变量 bin: %q", got[0])
	}
}

// ── C 通过：紧跟实证 spawn（bwrap 范式）——**不得误判** ─────────────

func TestPresence_SpawnedImmediately_NotReported(t *testing.T) {
	src := `package p

import "os/exec"

func prepare() error {
	path, err := exec.LookPath("bwrap")
	if err != nil {
		return err
	}
	probe := exec.Command(path, "--ro-bind", "/", "/", "--unshare-all", "/bin/true")
	_, err = probe.CombinedOutput()
	return err
}
`
	if got := analyzePresenceSource(t, src); len(got) != 0 {
		t.Errorf("bwrap 实证 spawn 范式被误判为违规: %v", got)
	}
}

// ── D 通过：执行并解析输出（tailnet 范式）——**不得误判** ───────────

func TestPresence_SpawnedViaCommandContext_NotReported(t *testing.T) {
	src := `package p

import (
	"context"
	"encoding/json"
	"os/exec"
)

type st struct {
	Peer map[string]struct{} ` + "`json:\"Peer\"`" + `
}

func query(ctx context.Context) error {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, bin, "status", "--json").Output()
	if err != nil {
		return err
	}
	var s st
	return json.Unmarshal(out, &s)
}
`
	if got := analyzePresenceSource(t, src); len(got) != 0 {
		t.Errorf("tailnet（执行+解析输出）范式被误判为违规: %v", got)
	}
}

// ── E ★ 回归：error 变量不叫 `err` 时，须按类型认出路径（实例③ 形态）──

func TestPresence_ErrorVarNotNamedErr_IdentifiesPath(t *testing.T) {
	src := `package p

import (
	"os/exec"
	"path/filepath"
)

func toolchain() string {
	pythonExe, pyErr := exec.LookPath("python")
	nodeExe, ndErr := exec.LookPath("node")
	if pyErr != nil {
		return ""
	}
	_ = ndErr
	return filepath.Dir(pythonExe) + nodeExe
}
`
	got := analyzePresenceSource(t, src)
	if len(got) != 2 {
		t.Fatalf("pythonExe / nodeExe 各应判 1 条（共 2 条），实得 %d 条: %v", len(got), got)
	}
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, `"pythonExe"`) {
		t.Errorf("未按类型识别出 pythonExe 是解析出的路径: %v", got)
	}
	if !strings.Contains(joined, `"nodeExe"`) {
		t.Errorf("未按类型识别出 nodeExe 是解析出的路径: %v", got)
	}
	if strings.Contains(joined, `"pyErr"`) || strings.Contains(joined, `"ndErr"`) {
		t.Errorf("把 error 变量误当成路径（按名猜的旧 bug 复发）: %v", got)
	}
}

// ── F ★★ 降级路径专项：类型信息**缺失**时，分析器按位置惯例放行，不误判违规 ──
//
// 这条是 2026-09-14 实测踩到的坑：测试夹具只填 `Types` 未填 `Defs`/`Uses` ⇒
// `TypeOf` 恒返回 nil ⇒ 分析器若据此判"结果被丢弃"，就会**把全部调用误判违规**——
// 包括 bwrap 实证 spawn 这种**正解范式**。那会让"为消除红灯而放宽判据"的压力变成正当的。
//
// ⇒ 分析器的纪律是：**缺类型信息时退回位置惯例**（第一个非空白 LHS = 路径），
// 而不是判成违规。本条钉死这个降级路径本身，不只是"类型信息完整时正常"。

// analyzePresenceSourceUntyped 用**空的** `types.Info` 运行分析器（模拟类型信息缺失）。
func analyzePresenceSourceUntyped(t *testing.T, src string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "probe.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	// ⚠️ **刻意不填 Types/Defs/Uses**——这正是降级路径要覆盖的场景
	info := &types.Info{}
	conf := types.Config{Importer: importer.Default()}
	pkg, _ := conf.Check("probe", fset, []*ast.File{f}, info) // 允许类型检查部分失败

	var got []string
	pass := &analysis.Pass{
		Analyzer:  PresenceComplianceAnalyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info, // 空
		ResultOf:  map[*analysis.Analyzer]any{inspect.Analyzer: inspector.New([]*ast.File{f})},
		Report:    func(d analysis.Diagnostic) { got = append(got, d.Message) },
	}
	if _, err := runPresenceCompliance(pass); err != nil {
		t.Fatalf("分析失败: %v", err)
	}
	return got
}

func TestPresence_DegradedMode_DoesNotMisfireOnSpawned(t *testing.T) {
	// bwrap 范式：LookPath 后紧跟实证 spawn。类型信息缺失时**不得**误判违规。
	src := `package p

import "os/exec"

func prepare() error {
	path, err := exec.LookPath("bwrap")
	if err != nil {
		return err
	}
	probe := exec.Command(path, "--ro-bind", "/", "/", "/bin/true")
	_, err = probe.CombinedOutput()
	return err
}
`
	if got := analyzePresenceSourceUntyped(t, src); len(got) != 0 {
		t.Errorf("类型信息缺失时误把实证 spawn 判为违规: %v", got)
	}
}

func TestPresence_DegradedMode_StillCatchesDiscarded(t *testing.T) {
	// 反向：类型信息缺失时，"结果被丢弃"的**真违规**仍须被抓住。
	src := `package p

import "os/exec"

func probe() bool {
	if _, err := exec.LookPath("sandbox-exec"); err == nil {
		return true
	}
	return false
}
`
	got := analyzePresenceSourceUntyped(t, src)
	if len(got) != 1 {
		t.Fatalf("类型信息缺失时「结果被丢弃」仍应判违规，实得 %d 条: %v", len(got), got)
	}
}
