// presence_compliance.go — 「presence ≠ correctness」闸（AT-7 系统性修复，2026-09-14）。
//
// 契约：`exec.LookPath` 的结果**必须**被实际执行（`exec.Command` / `exec.CommandContext`）
// 之后才可视为可信——**「找到了」不等于「是对的」**。
//
// ── 为什么需要这条闸（模式，不是个案）──────────────────────────────────
//
// 2026-09-14 一天内确认/登记了 4 个同型实例（详见 `开发文档/LLM层移植计划.md §三-D`）：
//
//	① `missionengine/ollama.go`  `len(resp.Choices) != 0` 即判成功（`Content==""` 不查）
//	② `test/ignition_driver_test.go`  `LookPath("bash")` 无错误 即当 Git Bash
//	    → 命中 WSL 桩 ⇒ 断言**从未执行却报「失败」**（恒假闸口，AT-7）
//	③ `prototype/appcontainer_toolchain_windows_test.go`  `LookPath("python")` 即当真实解释器
//	    → 本机存在 0 字节 `WindowsApps\python.exe` 别名桩
//	④ `internal/runtime/detect_platform.go` darwin 分支 纯 presence（与本文件自身
//	    「不信静态读数」的注释自相矛盾；已登记为低优先级独立工单）
//
// ⇒ 逐个修是打地鼠；**目标是让第 5 个实例在提交时被自动挡住**。
//
// ── 判据（第一版：简单静态模式）────────────────────────────────────────
//
// 在**同一个函数体**内，`exec.LookPath(...)` 解析出的路径变量若**从未**出现在
// `exec.Command` / `exec.CommandContext` 的实参里 ⇒ 报告。
//
// **校准边界**（依 PM 指令「明确排除两个非实例」）：
//
//	✅ 通过（**不是**违规）：`internal/runtime/provider_bwrap_linux.go` —— `LookPath` 后
//	   紧跟 `exec.Command(path, "--ro-bind", …)` **实证 spawn**，是本仓的**正解范式**。
//	✅ 通过：`internal/network/tailnet.go` —— `LookPath` 后真的跑
//	   `exec.CommandContext(ctx, bin, "status", "--json")` 并**解析输出**。
//	❌ 违规（本闸的判定对象）：把 presence 当作行为验证的**替代品**——
//	   结果丢弃（`_`）、或取了变量却从不执行。
//
// ⚠️ **覆盖边界（不得据此宣称「presence 问题已全面机检」）**——本分析器**只**识别：
//
//	① 解析结果**丢弃**（`_`）的形态；
//	② 解析结果**赋给变量但该名从不出现**在 `exec.Command*` 实参中的形态。
//
// **不在覆盖内**（每一条都是真实逃逸路径，非理论假设）：
//
//   - **名字相同即为通过**：判据按**标识符名**比对，非作用域精确绑定 ⇒ 同名变量会误判为通过；
//   - **执行了但未校验行为**：`exec.Command(p, …)` 若忽略其输出/退出码，本闸**看不见**
//     （例如 `exec.Command(p).Start()` 不查结果——那仍是 presence 冒充）；
//   - **间接执行**：把路径存进结构体字段/切片再执行、经封装函数执行；
//   - **非 `exec.LookPath` 的 presence 探测**：`os.Stat`、文件存在性检查、`os.Getenv` 非空检查、
//     以及一切「非空即判成功」的**结果**检查（如实例① 的内容判空）——本闸**完全不覆盖**；
//   - **`var (…)` 块声明形态**：本版只认 `AssignStmt`（`:=` / `=`）。
//
// ⇒ 本闸是**约定变更的早期警告**，**不是**完整性闸口。判据**不得为消除红灯而放宽**；
// 扩展覆盖须另开工作项，不得静默改判据。
package analysis

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// PresenceComplianceAnalyzer — presence ≠ correctness 检查（AT-7 系统性修复）。
var PresenceComplianceAnalyzer = &analysis.Analyzer{
	Name: "presencecompliance",
	Doc: "检查 exec.LookPath 的结果是否被实际执行——「找到了」不等于「是对的」（AT-7，" +
		"覆盖有界，边界见该文件头注释）",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      runPresenceCompliance,
}

// isLookPathCall 判断表达式是否为 `exec.LookPath(...)`。
func isLookPathCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == "exec" && sel.Sel.Name == "LookPath"
}

// isExecSpawn 判断调用是否为「真的执行」——`exec.Command` / `exec.CommandContext`。
func isExecSpawn(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok || ident.Name != "exec" {
		return false
	}
	return sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext"
}

func runPresenceCompliance(pass *analysis.Pass) (interface{}, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	// 按函数体为单位分析（作用域粗粒度——见包注释的覆盖边界）
	insp.Preorder([]ast.Node{(*ast.FuncDecl)(nil), (*ast.FuncLit)(nil)}, func(n ast.Node) {
		var body *ast.BlockStmt
		switch f := n.(type) {
		case *ast.FuncDecl:
			if f.Body == nil {
				return
			}
			body = f.Body
		case *ast.FuncLit:
			body = f.Body
		}

		// ① 收集本函数体内「被真正执行过」的标识符名
		//    （出现在 exec.Command / exec.CommandContext 实参里的任意标识符）
		spawned := map[string]bool{}
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isExecSpawn(call) {
				return true
			}
			for _, a := range call.Args {
				ast.Inspect(a, func(inner ast.Node) bool {
					if id, ok := inner.(*ast.Ident); ok {
						spawned[id.Name] = true
					}
					return true
				})
			}
			return true
		})

		// ② 找 `exec.LookPath` 的赋值点，核对解析结果是否被真正执行
		ast.Inspect(body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, rhs := range as.Rhs {
				if !isLookPathCall(rhs) {
					continue
				}
				// 取 LHS 中"被解析出的路径"变量。
				// **按类型语义判定，不按变量名猜**——`err` 是惯例名，实际常写作
				// `pyErr` / `ndErr` / `lerr`（实例③ 即为 `pythonExe, pyErr := …`）；
				// 按名猜会把 error 变量误当成路径。`exec.LookPath` 返回 `(string, error)`
				// ⇒ **string 类型的那一个**才是路径。
				//
				// **降级纪律**：类型信息缺席时（`TypeOf` 返回 nil）退回**位置惯例**
				// （第一个非空白 LHS——Go 惯例值在前、error 在后），而**不是**判成
				// "结果被丢弃"。否则闸口会在缺类型信息时把**全部**调用误报违规——
				// 那会让"为消除红灯而放宽判据"的压力变成正当的。
				name := ""
				for _, lhs := range as.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					if t := pass.TypesInfo.TypeOf(id); t != nil && t.String() != "string" {
						break // 类型信息可用且**明确**不是 string（如 error）⇒ 不是路径
					}
					name = id.Name
					break
				}

				if name == "" {
					reportPresence(pass, as.Pos(),
						"exec.LookPath 的结果被丢弃——「找到了」不等于「是对的」："+
							"同名二进制可能在 PATH 中冒充（Win 上 System32\\bash.exe 是 WSL 桩、"+
							"WindowsApps\\*.exe 是 0 字节别名桩）；须对解析结果**实际执行并校验行为**"+
							"（范式见 internal/runtime/provider_bwrap_linux.go 的实证 spawn）")
					continue
				}
				if !spawned[name] {
					reportPresence(pass, as.Pos(),
						fmt.Sprintf("exec.LookPath 解析出 %q 但该名从未出现在 exec.Command/exec.CommandContext 实参中——"+
							"presence 冒充 correctness：须把「找到了」升级为「实机跑通」（AT-7）", name))
				}
			}
			return true
		})
	})

	return nil, nil
}

// ── 基线豁免（范围收紧，不是开关）────────────────────────────────────────
//
// **这不是 `-presencecompliance=false` 的等价物。** 那把万能钥匙能关断全部检查，
// 对新违规一并赦免。本机制只能豁免**已被点名追踪的具体坐标**：新增豁免必须
// **显式修改 `presence-baseline.yaml` 这份被审查的文件本身** ⇒ 进入代码审查视线；
// 对任何**新出现的第 5 个实例没有赦免作用** ⇒ 闸口对"未知的新违规"依然是硬红。
//
// 行号漂移会静默失去豁免（**这正是设计意图**：坐标漂移时新违规重新变红，不静默豁免）。

// presenceBaselineOnce 让清单只读一次（每个 unitchecker 进程）。
var presenceBaselineOnce struct {
	m     map[string]bool
	ready bool
}

// presenceBaselineKey 生成坐标的唯一键（归一化分隔符）。
//
// **匹配是后缀式**：`pass.Fset.Position` 会把文件名**绝对化**（如
// `D:/project/pi2/GoalOS/internal/runtime/x.go`），而清单里记的是**包相对坐标**
// （`internal/runtime/x.go:21`）。绝对/相对两种形态都要命中 ⇒ 不比等值，比
// 「清单坐标是诊断键的后缀」。
func presenceBaselineKey(f string, line int) string {
	return filepath.ToSlash(f) + ":" + itoa(line)
}

// presenceExempted 判定诊断坐标是否在基线内（后缀匹配——见 presenceBaselineKey）。
func presenceExempted(f string, line int) bool {
	key := presenceBaselineKey(f, line)
	for loc := range loadPresenceBaseline(f) {
		if key == loc {
			return true
		}
		// 诊断键为绝对路径、清单为包相对：须以路径分隔符衔接，避免 `x.go:21` 误匹配 `ax.go:21`
		if strings.HasSuffix(key, "/"+loc) {
			return true
		}
	}
	return false
}

// loadPresenceBaseline 读取清单。文件缺席 ⇒ 空基线（**不报错**——缺席即"无豁免"）。
// 格式极简（解析容错、不引入 YAML 依赖）：注释/空行忽略，坐标行即 `file:line`。
//
// **路径解析**：vettool 进程的工作目录**实测为模块根**（`go vet` 由此驱动），
// 但 `unitchecker` 在个别调用形态下会以包目录为 cwd。⇒ **两条都试**，且
// 从诊断 `Filename` 反推模块根作为第三兜底（`/…/internal/runtime/x.go` → 其前缀）。
func loadPresenceBaseline(fromFile string) map[string]bool {
	if presenceBaselineOnce.ready {
		return presenceBaselineOnce.m
	}
	presenceBaselineOnce.ready = true
	m := map[string]bool{}

	root := ""
	f := filepath.ToSlash(fromFile)
	if i := strings.Index(f, "/internal/"); i != -1 {
		root = f[:i]
	}
	cands := []string{
		"internal/analysis/presence-baseline.yaml",       // cwd = 模块根（go vet 实测形态）
		"../../internal/analysis/presence-baseline.yaml", // cwd = 某包目录（unitchecker 兜底）
	}
	if root != "" {
		cands = append([]string{filepath.Join(root, "internal", "analysis", "presence-baseline.yaml")}, cands...)
	}
	for _, cand := range cands {
		data, err := os.ReadFile(cand)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(strings.NewReader(string(data)))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			// 形如 "  - location: internal/runtime/detect_platform.go:21"
			if i := strings.Index(line, "location:"); i != -1 {
				v := strings.TrimSpace(line[i+len("location:"):])
				v = strings.Trim(v, `"'`)
				m[filepath.ToSlash(v)] = true
			}
		}
	}
	presenceBaselineOnce.m = m
	return m
}

// reportPresence 统一报告入口：坐标在基线里 ⇒ 不报错；**不在 ⇒ 一律报错**。
func reportPresence(pass *analysis.Pass, pos token.Pos, msg string) {
	posn := pass.Fset.Position(pos)
	if presenceExempted(posn.Filename, posn.Line) {
		return // 已点名追踪的具体坐标 ⇒ 豁免（见文件头：不影响对未知新违规的硬红）
	}
	pass.Reportf(pos, "%s", msg)
}

// itoa 最小化依赖（避免 strconv——本包现有分析器一致不引它）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
