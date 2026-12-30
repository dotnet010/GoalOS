// Package analysis — GoalOS 自定义 go/analysis 检查器（R-1449/R-1461 合并——W3-4 迁移任务）。
//
// 本包含 CI 检查的 go/analysis 实现——替代 shell 脚本的正则猜语法（发现 7/8/20 第三次实锤后
// 迁移定论）。检查器=语义级 AST 遍历，非文本模式匹配。
package analysis

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// NakedMapAnalyzer — 裸可变 map 检测（R-1461 方案 3：真实赋值/mutation 追踪）。
//
// 契约：包级 var 声明的 map 类型——若该标识符在任何函数体内出现在赋值语句左侧
// （m[k]=v）或被传给 delete()，则判定为可变 map=FAIL。字面量初始化（含 {...}）不再
// 作为"只读"的代理特征——真实语义=是否被写。
//
// **收集面（形态无关）**：`pass.Pkg.Scope()` + `Type().Underlying().(*types.Map)`
// ⇒ 无论声明写成 `var m map[K]V` / `var m = make(map[K]V)` / `var m = map[K]V{…}`
// / `var ( m = make(map[K]V) )` **块形态**，或经**类型别名/具名类型**，一律命中。
// （旧 shell 判据只认行首 `var 名 = map[…]` 的字面形态——`var (…)` 块形态整条不可见，
// 且 `^\s*` 会把函数局部 var 误判为包级。缺陷对照见 red-evidence W-08。）
//
// ⚠️ **覆盖边界（不得据此宣称"全仓可变 map 已受控"）**——本分析器**只**识别两种写入形态：
//
//	① `标识符[下标] = …`（赋值语句左侧的 IndexExpr）
//	② `delete(标识符, …)`（首个实参为标识符）
//
// **不在覆盖内**：`clear(m)`（Go 1.21+ 内建）；把 map 传给会写它的函数（实参别名写入，
// 静态不可判定）；`m = 另一 map`（变量重绑定，非元素写入）；经接口/反射的写入；
// 通过内层容器取出的 map 写入。⇒ 本分析器是**纵深防御网**，非完备证明。
//
// ── 显式豁免（2026-09-12 · PM 裁定 ⚑W08-1）──────────────────────────────────
//
//	//nakedmap:allow <非空理由>      ← 写在**声明**的文档注释里（GenDecl.Doc 或 ValueSpec.Doc）
//
// 理由**必须非空**——`//nakedmap:allow`（无理由）**不**构成豁免，与其他诊断一视同仁。
//
// **为什么需要豁免**：判据 = 「包级 + 被写」。它对「**已有等效保护、只是不叫 SafeMap**」
// 的一类**整体无区分能力**——⚑W08-3 排查实证：规格点名的 5 处"保护机制=SafeMap"模块中，
// 实际存在的 4 处**全是手写锁**（EventBus.mu / revokedMu 为 RWMutex，NonceRegistry.mu 为
// Mutex），全仓 `goalos/internal/safemap` 导入数 = **0**。⇒ 这不是本处孤例，而是**全仓
// 普遍形态**；放宽判据本身被 W-08 DoD 6 明禁，故走**逐点带理由豁免**（比照 W-01 对
// `Close()` no-op 的处理：先验证实质等效保护，再豁免——不是因为嫌麻烦而豁免）。
//
// **报告渠道（与 `//emptybody:allow` 的关键差别，勿照抄）**：`go vet` 对**任何**诊断
// 一律非零退出 ⇒ 若把豁免也走 `pass.Reportf`，闸口会因合法豁免**恒红**（这正是
// `EmptyBodyAnalyzer` 的 ⚑W08-4 阻塞点）。故此处**默认不报**（豁免不是失败），
// 清单由独立开关 `-nakedmap.audit_exemptions` 按需列出（`make analyze-exemptions`）——
// 该开关**只增加输出、不改变任何判定**，故不构成"可关断的闸口"（B-04 甲形状）。
var NakedMapAllowPrefix = "//nakedmap:allow"

// auditExemptions 由 `-nakedmap.audit_exemptions` 置位（仅审计用；不影响判定）。
var auditExemptions bool

var NakedMapAnalyzer = newNakedMapAnalyzer()

func newNakedMapAnalyzer() *analysis.Analyzer {
	a := &analysis.Analyzer{
		Name:     "nakedmap",
		Doc:      "检查包级裸 map 的可变性——赋值/删除追踪（R-1461）；豁免须 //nakedmap:allow <理由>",
		Requires: []*analysis.Analyzer{inspect.Analyzer},
		Run:      runNakedMap,
	}
	a.Flags.BoolVar(&auditExemptions, "audit_exemptions", false,
		"列出所有 //nakedmap:allow 豁免及其理由（仅审计——不影响任何判定结果）")
	return a
}

func runNakedMap(pass *analysis.Pass) (interface{}, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	// 第一步：收集包级 map 变量（TypesInfo 驱动——R-1463 发现 25 治本：穿透类型别名/
	// make() 调用/复合字面量/init() 延迟赋值——语法形态无关）。
	mapVars := make(map[string]token.Pos)
	scope := pass.Pkg.Scope()
	for _, name := range scope.Names() {
		v, ok := scope.Lookup(name).(*types.Var)
		if !ok {
			continue
		}
		// 穿透类型别名和具名类型直接拿到底层类型（Underlying()）
		if _, isMap := v.Type().Underlying().(*types.Map); isMap {
			mapVars[name] = v.Pos()
		}
	}

	if len(mapVars) == 0 {
		return nil, nil
	}

	// 第一步半：收集**显式豁免**（`//nakedmap:allow <非空理由>`）。
	// 覆盖两种声明形态：`var m = …`（doc 在 GenDecl）与 `var ( … )` 块（doc 在 ValueSpec）。
	exempt := map[string]string{}
	insp.Preorder([]ast.Node{(*ast.GenDecl)(nil)}, func(n ast.Node) {
		gd := n.(*ast.GenDecl)
		if gd.Tok != token.VAR {
			return
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			groups := []*ast.CommentGroup{}
			if gd.Doc != nil {
				groups = append(groups, gd.Doc)
			}
			if vs.Doc != nil {
				groups = append(groups, vs.Doc)
			}
			reason, ok := allowReason(groups)
			if !ok {
				continue
			}
			for _, id := range vs.Names {
				if _, isMap := mapVars[id.Name]; isMap {
					exempt[id.Name] = reason
				}
			}
		}
	})

	// 第二步：追踪这些标识符的赋值/mutation——排除测试文件（测试中的局部 map 不检查）
	insp.Preorder([]ast.Node{(*ast.AssignStmt)(nil), (*ast.CallExpr)(nil)}, func(n ast.Node) {
		// 跳过测试文件
		pos := pass.Fset.Position(n.Pos())
		if len(pos.Filename) > 8 && pos.Filename[len(pos.Filename)-8:] == "_test.go" {
			return
		}
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			// 检查左侧是否为包级 map 变量的索引赋值（m[k]=v）
			for _, lhs := range stmt.Lhs {
				if idx, ok := lhs.(*ast.IndexExpr); ok {
					if ident, ok := idx.X.(*ast.Ident); ok {
						reportNakedMapUse(pass, stmt.Pos(), ident.Name, mapVars, exempt, "被赋值（m[k]=v）")
					}
				}
			}
		case *ast.CallExpr:
			// 检查 delete(m, k) 调用
			if ident, ok := stmt.Fun.(*ast.Ident); ok && ident.Name == "delete" {
				if len(stmt.Args) > 0 {
					if arg, ok := stmt.Args[0].(*ast.Ident); ok {
						reportNakedMapUse(pass, stmt.Pos(), arg.Name, mapVars, exempt, "被 delete() 调用")
					}
				}
			}
		}
	})

	return nil, nil
}

// reportNakedMapUse 报告一次写入点——name 是包级 map 且未被豁免时判违规。
//
// 豁免语义（PM 裁定 ⚑W08-1）：**豁免即不判违规**（不是降级为 WARN——本分析器无 WARN 档）；
// 豁免清单**默认不输出**（`go vet` 任何诊断即致红，输出即等于闸口失效），
// 由 `-nakedmap.audit_exemptions` 按需列出。**该开关不改变任何判定**。
func reportNakedMapUse(pass *analysis.Pass, pos token.Pos, name string,
	mapVars map[string]token.Pos, exempt map[string]string, how string) {
	if _, exists := mapVars[name]; !exists {
		return
	}
	if reason, ok := exempt[name]; ok {
		if auditExemptions {
			// ASCII 锚点 `NAKEDMAP_EXEMPT`——**必须**：审计清单由 Makefile 以 grep 提取，
			// 而 GNU Make(mingw) 下 grep 对**多字节 pattern** 的传递不可靠（实测：同一输入，
			// ASCII pattern 命中 3 次、中文 pattern 零命中，管道字节与文件字节却逐字节相同）。
			// 与项目既有的 `EMPTY_BODY_SUMMARY` 机读行同惯例：机检面用 ASCII，人读面用中文。
			pass.Reportf(pos, "NAKEDMAP_EXEMPT 裸可变 map %s（理由：%s）", name, reason)
		}
		return
	}
	pass.Reportf(pos, "裸可变 map %s %s——R-1461：包级可变 map 须包私有化（外部拿不到 map 本身）或改用受控包装类型", name, how)
}

// allowReason 从注释组里取豁免指令的理由；**理由为空视为不豁免**（拒绝无理由放行）。
func allowReason(groups []*ast.CommentGroup) (string, bool) {
	for _, cg := range groups {
		for _, c := range cg.List {
			text := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
			rest, ok := strings.CutPrefix(text, strings.TrimPrefix(NakedMapAllowPrefix, "//"))
			if !ok {
				continue
			}
			if reason := strings.TrimSpace(rest); reason != "" {
				return reason, true
			}
		}
	}
	return "", false
}
