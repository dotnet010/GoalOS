// naked_map_exemption_contract_test.go — `//nakedmap:allow` 豁免机制契约（PM 裁定 ⚑W08-1）。
//
// 为什么需要这些断言：豁免机制本身是**一条能让闸口变绿的路径**——若不验证它的边界，
// 它就会退化成"写个注释就能过"的形式豁免（即本工程反复处理的"闸口无牙"P4 形态）。
// 故逐条钉死四条性质：
//
//	① 无豁免的包级可变 map ⇒ 判违规（基线——防"豁免机制把所有人都放行"）
//	② 带非空理由的豁免 ⇒ 不判违规（默认静默，见下）
//	③ **空理由的 `//nakedmap:allow` ⇒ 仍判违规**（拒绝无理由放行——与 //emptybody:allow 同纪律）
//	④ `-nakedmap.audit_exemptions` ⇒ 豁免清单可见（**非静默**；且该开关不改变 ①~③ 的判定）
//
// ③ 是关键反证：没有它，"豁免必须带理由"就只是一句注释里的承诺。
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

// analyzeNakedMapSource 对单份源码运行 NakedMapAnalyzer，返回诊断文本集合。
// 与生产驱动等价的最小构造：parser.ParseComments（豁免指令依赖注释）+ 全量类型检查
// （收集面走 pass.Pkg.Scope()，**无类型信息则收集面为空**——这正是旧 shell 判据做不到的）。
func analyzeNakedMapSource(t *testing.T, src string) []string {
	t.Helper()

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "probe.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	info := &types.Info{}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("probe", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("类型检查失败: %v", err)
	}

	var got []string
	pass := &analysis.Pass{
		Analyzer:  NakedMapAnalyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		ResultOf:  map[*analysis.Analyzer]any{inspect.Analyzer: inspector.New([]*ast.File{f})},
		Report:    func(d analysis.Diagnostic) { got = append(got, d.Message) },
	}
	if _, err := runNakedMap(pass); err != nil {
		t.Fatalf("分析失败: %v", err)
	}
	return got
}

// withAudit 临时打开/关闭豁免审计开关（包级变量——测试内隔离）。
func withAudit(t *testing.T, on bool) {
	t.Helper()
	prev := auditExemptions
	auditExemptions = on
	t.Cleanup(func() { auditExemptions = prev })
}

// ── ① 基线：无豁免的可变 map 必须判违规 ──────────────────────────

func TestNakedMap_NoExemption_StillReported(t *testing.T) {
	withAudit(t, false)
	got := analyzeNakedMapSource(t, "package p\n\nvar cache = make(map[string]int)\n\nfunc Put(k string, v int) { cache[k] = v }\n")
	if len(got) != 1 {
		t.Fatalf("无豁免的包级可变 map 应判 1 条违规，实得 %d 条: %v", len(got), got)
	}
	if !strings.Contains(got[0], "裸可变 map cache") {
		t.Errorf("诊断未指名 cache: %q", got[0])
	}
}

// ── ② 带非空理由的豁免：不判违规（块形态 + 行形态各一）────────────

func TestNakedMap_ExemptionWithReason_NotReported(t *testing.T) {
	withAudit(t, false)

	blockForm := "package p\n\nvar (\n\t//nakedmap:allow 已用 activeMu 提供等效读写隔离\n\tcache = make(map[string]int)\n\tmu    = new(int)\n)\n\nfunc Put(k string, v int) { cache[k] = v }\n"
	if got := analyzeNakedMapSource(t, blockForm); len(got) != 0 {
		t.Errorf("块形态带理由豁免仍被报违规: %v", got)
	}

	declForm := "package p\n\n//nakedmap:allow 同上理由\nvar cache = make(map[string]int)\n\nfunc Put(k string, v int) { cache[k] = v }\n"
	if got := analyzeNakedMapSource(t, declForm); len(got) != 0 {
		t.Errorf("行形态带理由豁免仍被报违规: %v", got)
	}
}

// ── ③ ★ 空理由不构成豁免（拒绝无理由放行）──────────────────────

func TestNakedMap_ExemptionRequiresReason(t *testing.T) {
	withAudit(t, false)

	noReason := "package p\n\nvar (\n\t//nakedmap:allow\n\tcache = make(map[string]int)\n)\n\nfunc Put(k string, v int) { cache[k] = v }\n"
	got := analyzeNakedMapSource(t, noReason)
	if len(got) != 1 {
		t.Fatalf("无理由的 //nakedmap:allow 被当成了豁免——豁免不得无理由放行（实得 %d 条: %v）", len(got), got)
	}
	if !strings.Contains(got[0], "裸可变 map cache") {
		t.Errorf("无理由豁免应回落为违规诊断，实得: %q", got[0])
	}
}

// ── ④ 豁免清单非静默：审计开关下可见，且不改变判定 ──────────────

func TestNakedMap_ExemptionAuditable_AndJudgementUnchanged(t *testing.T) {
	src := "package p\n\nvar (\n\t//nakedmap:allow 已用 activeMu 提供等效读写隔离\n\tcache = make(map[string]int)\n)\n\nfunc Put(k string, v int) { cache[k] = v }\n"

	withAudit(t, true)
	got := analyzeNakedMapSource(t, src)
	if len(got) != 1 {
		t.Fatalf("审计模式下豁免清单应可见（1 条），实得 %d 条: %v", len(got), got)
	}
	// 机读锚点契约：`make analyze-exemptions` 以 grep 提取该 ASCII 前缀
	// （GNU Make(mingw) 下多字节 pattern 传递不可靠——见 naked_map.go 内注）。
	// 锚点一旦被改，审计清单会**静默变空**——故在此钉死。
	if !strings.HasPrefix(got[0], "NAKEDMAP_EXEMPT ") {
		t.Errorf("豁免诊断未以机读锚点 NAKEDMAP_EXEMPT 开头（Makefile 的 grep 会静默漏掉）: %q", got[0])
	}
	if !strings.Contains(got[0], "activeMu") {
		t.Errorf("豁免诊断未带理由原文: %q", got[0])
	}

	// 执行顺序纪律：审计开关**只增加输出**——同一源码在关闭时不判违规（②），
	// 在开启时也不判违规（仅列清单）。**判据本身不因开关而变**。
	for _, m := range got {
		if strings.Contains(m, "被赋值") || strings.Contains(m, "被 delete()") {
			t.Errorf("审计开关改变了判定——豁免被当成违规报出: %q", m)
		}
	}
}
