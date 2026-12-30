// skeleton_compliance.go — Skeleton[T] 合规检查（R-1473——会议 #226 发现 35）。
//
// 契约：检测骨架函数是否返回规范 ErrNotImplemented 而非临时拼出的 fmt.Errorf 文本——
// CI 在写下第一个不合规文件时就拦住（约定+靠记忆遵守路线第四次失效规模更大=CI 机检化
// 必须落地非文档约定）。检测形态：函数体含"骨架"或"未实现"字样的 fmt.Errorf 调用=
// 不合规（应返回包级 ErrNotImplemented）。
package analysis

import (
	"go/ast"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// SkeletonComplianceAnalyzer — Skeleton[T] 合规检查（R-1473）。
//
// 契约：函数体含"骨架"或"未实现"字样的 fmt.Errorf 调用=不合规（应返回包级
// ErrNotImplemented——R-1468 统一纪律）。
//
// ⚠️ **覆盖边界（W-08 DoD 4 强制标注——不得据此宣称"骨架合规已全面机检"）**：
// 本分析器**只**命中同时满足以下**全部**条件的调用（`skeleton_compliance.go` 判据）：
//
//	① 调用形如 `fmt.Errorf(...)`（SelectorExpr，X=标识符且名为 `fmt`）
//	② **第一个实参是字面量** `*ast.BasicLit`（不是变量、不是 `fmt.Sprintf` 结果、不是拼接式）
//	③ 该字面量的**源码文本**含 `骨架` 或 `未实现` 二字
//
// **不在覆盖内**（每一条都是真实的逃逸路径，非理论假设）：
//
//   - **英文/其它措辞**：`fmt.Errorf("not implemented")` / `"stub:"` / `"TODO"` / `"待实现"`；
//   - **非字面量实参**：`fmt.Errorf(msg)`、`fmt.Errorf(errFmt, args...)`、`fmt.Errorf("骨架："+name)`（CallExpr/BinaryExpr）；
//   - **包装形态**：`fmt.Errorf("…: %w", err)` 若首参不含二字同样逃逸；
//   - **其它构造器**：`errors.New(...)`、`errors.New("not implemented")`、自定义 `Err()` 工厂、
//     `fmt.Errorf` 经别名包导入（`import f "fmt"` → `f.Errorf`，X 名非 `fmt`）；
//   - **返回处不构造**：变量里预先存好错误文本再返回。
//
// ⇒ 本分析器是**约定变更的早期警告**，**不是**完整性闸口。判据**不得为消除红灯而放宽**
// （W-08 DoD 6）；扩展覆盖须另开工作项，不得静默改判据。
var SkeletonComplianceAnalyzer = &analysis.Analyzer{
	Name:     "skeletoncompliance",
	Doc:      "检查骨架函数是否返回规范 ErrNotImplemented 而非临时拼出的 fmt.Errorf 文本（R-1473）",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      runSkeletonCompliance,
}

func runSkeletonCompliance(pass *analysis.Pass) (interface{}, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	insp.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		// 检查是否为 fmt.Errorf 调用
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || ident.Name != "fmt" || sel.Sel.Name != "Errorf" {
			return
		}
		// 检查第一个参数（格式字符串）是否含"骨架"或"未实现"字样
		if len(call.Args) == 0 {
			return
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok {
			if strings.Contains(lit.Value, "骨架") || strings.Contains(lit.Value, "未实现") {
				pass.Reportf(call.Pos(), "骨架函数返回临时拼出的 fmt.Errorf 文本——应返回包级 ErrNotImplemented（R-1468 统一纪律，R-1473 CI 机检化）")
			}
		}
	})

	return nil, nil
}
