package execsafe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const execSafeImportPath = "github.com/goalos/goalos/internal/execsafe"

type restrictedStartSpec struct {
	file     string
	function string
}

var restrictedStartSpecs = []restrictedStartSpec{
	{file: "cmd/plugin-shell/frontend_setup.go", function: "spawnWorkerProcess"},
	{file: "cmd/plugin-shell/worker.go", function: "executeWorkerCommandWithGuard"},
	// 该测试 helper 会被复制进 AppContainer/bwrap，不能因文件名是 _test.go 而排除。
	{file: "internal/pluginrunner/executor_shell_test.go", function: "runExecutorContractHelper"},
}

var execStartMethods = map[string]bool{
	"Start": true, "Run": true, "Output": true, "CombinedOutput": true,
}
var nativeStartPackages = map[string]bool{
	"os": true, "syscall": true, "golang.org/x/sys/windows": true, "golang.org/x/sys/unix": true,
}
var nativeStartMethods = map[string]bool{
	"StartProcess": true, "CreateProcess": true, "CreateProcessAsUser": true,
	"CreateProcessWithTokenW": true, "CreateProcessWithLogonW": true,
	"Exec": true, "ForkExec": true, "PosixSpawn": true, "PosixSpawnp": true, "ShellExecute": true,
}

func parseStartSource(filename string, src []byte) (*token.FileSet, *ast.File, string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, nil, "", err
	}
	alias := ""
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != execSafeImportPath {
			continue
		}
		if imp.Name == nil {
			alias = "execsafe"
		} else {
			alias = imp.Name.Name
		}
	}
	return fset, file, alias, nil
}

type startReceiverClasses struct {
	commands       map[string]bool
	nonCommands    map[string]bool
	nativePackages map[string]bool
}

func isExecCmdType(expr ast.Expr) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Cmd"
}

func isCommandConstructor(expr ast.Expr, commandFunctions map[string]bool, commands map[string]bool) bool {
	switch value := expr.(type) {
	case *ast.Ident:
		return commands[value.Name]
	case *ast.CallExpr:
		switch fun := value.Fun.(type) {
		case *ast.Ident:
			return commandFunctions[fun.Name]
		case *ast.SelectorExpr:
			return fun.Sel.Name == "Command" || fun.Sel.Name == "CommandContext"
		}
	}
	return false
}

// classifyStartReceivers 提供足够的局部类型信息区分 resp.Output 字段与 cmd.Output 方法值。
// 未知接收者按潜在命令处理（fail-closed），明确非命令的形参/变量才排除。
func classifyStartReceivers(file *ast.File) startReceiverClasses {
	classes := startReceiverClasses{
		commands: map[string]bool{}, nonCommands: map[string]bool{}, nativePackages: map[string]bool{},
	}
	commandFunctions := map[string]bool{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fn.Type.Results != nil {
			for _, field := range fn.Type.Results.List {
				if isExecCmdType(field.Type) {
					commandFunctions[fn.Name.Name] = true
				}
			}
		}
	}
	classifyFields := func(fields *ast.FieldList) {
		if fields == nil {
			return
		}
		for _, field := range fields.List {
			for _, name := range field.Names {
				if isExecCmdType(field.Type) {
					classes.commands[name.Name] = true
				} else {
					classes.nonCommands[name.Name] = true
				}
			}
		}
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			classifyFields(fn.Type.Params)
			classifyFields(fn.Type.Results)
		}
	}
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if !nativeStartPackages[importPath] {
			continue
		}
		name := importPath[strings.LastIndex(importPath, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		classes.nativePackages[name] = true
	}
	// 多轮传播 cmd 别名；未知工厂返回值不会被错误标成非命令。
	for range 3 {
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.ValueSpec:
				if node.Type != nil {
					for _, name := range node.Names {
						if isExecCmdType(node.Type) {
							classes.commands[name.Name] = true
							delete(classes.nonCommands, name.Name)
						} else if !classes.commands[name.Name] {
							classes.nonCommands[name.Name] = true
						}
					}
				}
				for i, value := range node.Values {
					if i < len(node.Names) && isCommandConstructor(value, commandFunctions, classes.commands) {
						classes.commands[node.Names[i].Name] = true
						delete(classes.nonCommands, node.Names[i].Name)
					}
				}
			case *ast.AssignStmt:
				for i, value := range node.Rhs {
					if i < len(node.Lhs) && isCommandConstructor(value, commandFunctions, classes.commands) {
						if name, ok := node.Lhs[i].(*ast.Ident); ok {
							classes.commands[name.Name] = true
							delete(classes.nonCommands, name.Name)
						}
					}
				}
			}
			return true
		})
	}
	return classes
}

func (c startReceiverClasses) potentialExecReceiver(expr ast.Expr, alias string) bool {
	if ident, ok := expr.(*ast.Ident); ok {
		if ident.Name == alias || c.commands[ident.Name] {
			return true
		}
		return !c.nonCommands[ident.Name]
	}
	return true
}

func (c startReceiverClasses) potentialNativeReceiver(expr ast.Expr) bool {
	if ident, ok := expr.(*ast.Ident); ok {
		return c.nativePackages[ident.Name]
	}
	return true
}

func typeCheckStartSource(fset *token.FileSet, file *ast.File, exports map[string]string) *types.Info {
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	// 单文件/合成 fixture 允许存在其他未定义符号；execsafe 本身必须由 gc 导出数据完整绑定，
	// 不能用 importer.Default 找不到内部包后留下的同名空包伪造合法锚点。
	lookup := func(path string) (io.ReadCloser, error) {
		filename, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("start source export data missing for %s", path)
		}
		return os.Open(filename)
	}
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "gc", lookup),
		Sizes:    types.SizesFor("gc", "amd64"),
		Error:    func(error) {},
	}
	_, _ = conf.Check("github.com/goalos/goalos/internal/execsafe/startscanfixture", fset, []*ast.File{file}, info)
	return info
}

func isNamedPointerType(typ types.Type, packagePath, name string) bool {
	if typ == nil {
		return false
	}
	ptr, ok := types.Unalias(typ).(*types.Pointer)
	if !ok {
		return false
	}
	return isNamedValueOrPointerType(ptr, packagePath, name)
}

func isNamedValueOrPointerType(typ types.Type, packagePath, name string) bool {
	if typ == nil {
		return false
	}
	typ = types.Unalias(typ)
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Name() == name && named.Obj().Pkg().Path() == packagePath
}

func isInvalidType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	basic, ok := types.Unalias(typ).Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Invalid
}

func isInterfaceType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	_, ok := types.Unalias(typ).Underlying().(*types.Interface)
	return ok
}

// isDeclaredMethod 以 Selections 绑定到方法的声明处；值接收者、指针接收者和嵌入提升
// 都归一到声明接收者，避免把 exec.Cmd 值或 struct{*exec.Cmd} 误判为普通具体类型。
func isDeclaredMethod(info *types.Info, sel *ast.SelectorExpr, packagePath, receiverName, methodName string) bool {
	if info == nil || sel == nil || sel.Sel.Name != methodName {
		return false
	}
	selection := info.Selections[sel]
	if selection == nil {
		return false
	}
	fn, ok := selection.Obj().(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != packagePath {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() != nil && isNamedValueOrPointerType(sig.Recv().Type(), packagePath, receiverName)
}

// isInterfaceMethodSelection 识别直接接口调用及经具体外层嵌入提升的接口方法。
// 外层是 struct 不能证明动态方法安全；普通具体声明仍由其他分支精确豁免。
func isInterfaceMethodSelection(info *types.Info, sel *ast.SelectorExpr) bool {
	if info == nil || sel == nil {
		return false
	}
	selection := info.Selections[sel]
	if selection == nil {
		return false
	}
	fn, ok := selection.Obj().(*types.Func)
	if !ok {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() != nil && isInterfaceType(sig.Recv().Type())
}

// isBoundNonExecPackageFunction 只豁免对象一致的普通包级函数。
// 包级变量、未知对象、execsafe 锚点/方法值和 os/exec 均继续走原有 fail-closed 分支。
func isBoundNonExecPackageFunction(info *types.Info, sel *ast.SelectorExpr) bool {
	if info == nil || sel == nil || info.Selections[sel] != nil {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	pkg, ok := info.Uses[ident].(*types.PkgName)
	if !ok || pkg.Imported() == nil {
		return false
	}
	packagePath := pkg.Imported().Path()
	if packagePath == execSafeImportPath || packagePath == "os/exec" {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != packagePath || fn.Name() != sel.Sel.Name {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() == nil
}

func (c startReceiverClasses) potentialExecSelectionTyped(info *types.Info, sel *ast.SelectorExpr, alias string) bool {
	if info != nil {
		if isExecSafeStartSelector(info, sel, alias) {
			return true
		}
		if isDeclaredMethod(info, sel, "os/exec", "Cmd", sel.Sel.Name) {
			return true
		}
		if isBoundNonExecPackageFunction(info, sel) {
			return false
		}
		if selection := info.Selections[sel]; selection != nil {
			typ := info.TypeOf(sel.X)
			// 已知其他具体方法/字段可放行；接口与无效类型仍可能是进程入口。
			return isInvalidType(typ) || isInterfaceType(typ) || isInterfaceMethodSelection(info, sel)
		}
		if typ := info.TypeOf(sel.X); typ != nil {
			if isInvalidType(typ) || isNamedValueOrPointerType(typ, "os/exec", "Cmd") {
				return true
			}
			return isInterfaceType(typ)
		}
	}
	return c.potentialExecReceiver(sel.X, alias)
}

func (c startReceiverClasses) potentialNativeReceiverTyped(info *types.Info, sel *ast.SelectorExpr) bool {
	expr := sel.X
	if info != nil {
		if isInterfaceMethodSelection(info, sel) {
			return true
		}
		if ident, ok := expr.(*ast.Ident); ok {
			// 先绑定标识符对象，再判断导入路径；局部变量可合法 shadow syscall/os 包名。
			if pkg, ok := info.Uses[ident].(*types.PkgName); ok {
				return pkg.Imported() != nil && nativeStartPackages[pkg.Imported().Path()]
			}
			if typ := info.TypeOf(ident); typ != nil {
				return isInvalidType(typ)
			}
			return true // 未解析标识符 fail-closed。
		}
		if typ := info.TypeOf(expr); typ != nil {
			return isInvalidType(typ)
		}
		return true
	}
	return c.potentialNativeReceiver(expr)
}

// isExecSafeStartSelector 同时绑定包名和 Start 函数对象；局部同名变量、
// 普通同名方法以及任一未知对象都不能成为正锚点。
func isExecSafeStartSelector(info *types.Info, sel *ast.SelectorExpr, alias string) bool {
	ident, ok := sel.X.(*ast.Ident)
	if !ok || ident.Name != alias || info == nil || sel.Sel.Name != "Start" {
		return false
	}
	pkg, ok := info.Uses[ident].(*types.PkgName)
	if !ok || pkg.Imported() == nil || pkg.Imported().Path() != execSafeImportPath {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != execSafeImportPath || fn.Name() != "Start" {
		return false
	}
	return true
}

func nativeProcCallReceiver(info *types.Info, sel *ast.SelectorExpr) (string, bool) {
	if sel.Sel.Name != "Call" {
		return "", false
	}
	for _, packagePath := range []string{"syscall", "golang.org/x/sys/windows"} {
		for _, receiverName := range []string{"Proc", "LazyProc"} {
			if isDeclaredMethod(info, sel, packagePath, receiverName, "Call") {
				return receiverName, true
			}
		}
	}
	return "", false
}

// potentialNativeProcCall 先按实际声明识别 Proc/LazyProc；未知或接口接收者 fail-closed，
// 已知普通具体类型的 Call 不属于 native 动态调用。
func potentialNativeProcCall(info *types.Info, sel *ast.SelectorExpr) (string, bool) {
	if receiverName, ok := nativeProcCallReceiver(info, sel); ok {
		return receiverName, true
	}
	if sel.Sel.Name != "Call" {
		return "", false
	}
	if info == nil {
		return "unknown", true
	}
	if isInterfaceMethodSelection(info, sel) {
		return "unknown", true
	}
	if ident, ok := sel.X.(*ast.Ident); ok {
		if pkg, ok := info.Uses[ident].(*types.PkgName); ok {
			fn, fnOK := info.Uses[sel.Sel].(*types.Func)
			if pkg.Imported() != nil && fnOK && fn.Pkg() != nil &&
				fn.Pkg().Path() == pkg.Imported().Path() && !nativeStartPackages[fn.Pkg().Path()] {
				return "", false
			}
			return "unknown", true
		}
	}
	if typ := info.TypeOf(sel.X); typ != nil {
		return "unknown", isInvalidType(typ) || isInterfaceType(typ)
	}
	return "unknown", true
}

func isRawSyscallName(name string) bool {
	return strings.HasPrefix(name, "Syscall") || strings.HasPrefix(name, "RawSyscall")
}

func isDeclaredPackageFunction(info *types.Info, sel *ast.SelectorExpr, packagePath, name string) bool {
	if info == nil || sel == nil || sel.Sel.Name != name || info.Selections[sel] != nil {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == packagePath && fn.Name() == name
}

func isDeclaredPackageConst(info *types.Info, expr ast.Expr, packagePath, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || info == nil {
		return false
	}
	constant, ok := info.Uses[sel.Sel].(*types.Const)
	return ok && constant.Pkg() != nil && constant.Pkg().Path() == packagePath && constant.Name() == name
}

func unwrapUintptrConversion(info *types.Info, expr ast.Expr) ast.Expr {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return expr
	}
	ident, ok := call.Fun.(*ast.Ident)
	if !ok || ident.Name != "uintptr" || info == nil {
		return expr
	}
	typeName, ok := info.Uses[ident].(*types.TypeName)
	if !ok || typeName.Parent() != types.Universe {
		return expr
	}
	return call.Args[0]
}

// allowedAuditedFcntlCall 只豁免现有 frontend_linux.go 的两种直接 fcntl 形态。
// 数字 trap、其他 fcntl 命令、SyscallN 和方法值均不在豁免内。
func allowedAuditedFcntlCall(info *types.Info, call *ast.CallExpr, sel *ast.SelectorExpr) bool {
	if call == nil || len(call.Args) != 4 || !isDeclaredPackageFunction(info, sel, "syscall", "Syscall") {
		return false
	}
	if !isDeclaredPackageConst(info, call.Args[0], "syscall", "SYS_FCNTL") {
		return false
	}
	operation := unwrapUintptrConversion(info, call.Args[2])
	return isDeclaredPackageConst(info, operation, "syscall", "F_GETFL") ||
		isDeclaredPackageConst(info, operation, "syscall", "F_SETFL")
}

func (c startReceiverClasses) potentialRawSyscallSelectionTyped(info *types.Info, sel *ast.SelectorExpr) bool {
	if !isRawSyscallName(sel.Sel.Name) {
		return false
	}
	for packagePath := range nativeStartPackages {
		if isDeclaredPackageFunction(info, sel, packagePath, sel.Sel.Name) {
			return true
		}
	}
	if info != nil && isInterfaceType(info.TypeOf(sel.X)) {
		return true
	}
	return c.potentialNativeReceiverTyped(info, sel)
}

func isTestingMRun(info *types.Info, sel *ast.SelectorExpr) bool {
	return isDeclaredMethod(info, sel, "testing", "M", "Run")
}

// allowedTestMainRuns 只豁免 TestMain 真正 *testing.M 形参的直接 m.Run() 调用。
// Uses 对象身份绑定可拒绝函数内 shadowing；方法值和其他 testing.M 变量不在豁免内。
func allowedTestMainRuns(file *ast.File, info *types.Info) map[*ast.SelectorExpr]bool {
	allowed := map[*ast.SelectorExpr]bool{}
	if info == nil {
		return allowed
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "TestMain" || fn.Body == nil {
			continue
		}
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				obj := info.Defs[name]
				if obj == nil || !isNamedPointerType(obj.Type(), "testing", "M") {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Run" {
						return true
					}
					if ident, ok := sel.X.(*ast.Ident); ok && info.Uses[ident] == obj {
						allowed[sel] = true
					}
					return true
				})
			}
		}
	}
	return allowed
}

// inspectStartNodeWithTypes 返回直接 execsafe.Start 正锚点和所有裸启动/方法值/native/反射旁路。
func inspectStartNodeWithTypes(fset *token.FileSet, file *ast.File, alias string, root ast.Node, info *types.Info) (int, []string) {
	classes := classifyStartReceivers(file)
	anchors := 0
	allowed := allowedTestMainRuns(file, info)
	reported := map[*ast.SelectorExpr]bool{}
	violations := []string{}
	report := func(sel *ast.SelectorExpr, why string) {
		reported[sel] = true
		violations = append(violations, fmt.Sprintf("%s: %s", fset.Position(sel.Pos()), why))
	}
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: invalid import path", fset.Position(imp.Pos())))
			continue
		}
		if importPath == "reflect" {
			// 受限文件不需要反射。禁止整个入口可同时封闭字面/动态 MethodByName、Method(index) 等形式。
			violations = append(violations, fmt.Sprintf("%s: reflect import forbidden in restricted process-start scope", fset.Position(imp.Pos())))
		}
		if imp.Name != nil && imp.Name.Name == "." {
			if importPath == execSafeImportPath {
				violations = append(violations, fmt.Sprintf("%s: execsafe dot import forbidden", fset.Position(imp.Pos())))
			}
			if nativeStartPackages[importPath] {
				violations = append(violations, fmt.Sprintf("%s: native dot import forbidden", fset.Position(imp.Pos())))
			}
		}
	}
	ast.Inspect(root, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if allowed[sel] {
			return true
		}
		name := sel.Sel.Name
		if name == "Run" && isTestingMRun(info, sel) {
			report(sel, "testing.M Run outside bound TestMain parameter call")
			return true
		}
		if execStartMethods[name] {
			if name == "Start" && isExecSafeStartSelector(info, sel, alias) {
				anchors++
				allowed[sel] = true
				return true
			}
			if classes.potentialExecSelectionTyped(info, sel, alias) {
				report(sel, "bare exec convenience start bypass: "+name)
			}
		}
		if nativeStartMethods[name] && classes.potentialNativeReceiverTyped(info, sel) {
			report(sel, "native process-start bypass: "+name)
		}
		if receiverName, ok := potentialNativeProcCall(info, sel); ok {
			report(sel, "native "+receiverName+".Call bypass")
		}
		if isRawSyscallName(name) {
			if allowedAuditedFcntlCall(info, call, sel) {
				allowed[sel] = true
				return true
			}
			if classes.potentialRawSyscallSelectionTyped(info, sel) {
				report(sel, "raw syscall bypass: "+name)
			}
		}
		return true
	})
	ast.Inspect(root, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || allowed[sel] || reported[sel] {
			return true
		}
		if sel.Sel.Name == "Run" && isTestingMRun(info, sel) {
			report(sel, "testing.M Run method value or unbound call")
			return true
		}
		if execStartMethods[sel.Sel.Name] && classes.potentialExecSelectionTyped(info, sel, alias) {
			report(sel, "exec method value bypass: "+sel.Sel.Name)
		}
		if nativeStartMethods[sel.Sel.Name] && classes.potentialNativeReceiverTyped(info, sel) {
			report(sel, "native method value bypass: "+sel.Sel.Name)
		}
		if receiverName, ok := potentialNativeProcCall(info, sel); ok {
			report(sel, "native "+receiverName+".Call method value bypass")
		}
		if classes.potentialRawSyscallSelectionTyped(info, sel) {
			report(sel, "raw syscall method value bypass: "+sel.Sel.Name)
		}
		return true
	})
	return anchors, violations
}

func inspectStartNode(fset *token.FileSet, file *ast.File, alias string, root ast.Node, exports map[string]string) (int, []string) {
	return inspectStartNodeWithTypes(fset, file, alias, root, typeCheckStartSource(fset, file, exports))
}

type typedStartVariant struct {
	goos  string
	fset  *token.FileSet
	file  *ast.File
	info  *types.Info
	alias string
}

type typedStartFile struct {
	variants []typedStartVariant
}

func execSafeStartAlias(file *ast.File) string {
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != execSafeImportPath {
			continue
		}
		alias := "execsafe"
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		return alias
	}
	return ""
}

// loadPluginShellProductionTypes 按文件实际 GOOS 分别加载完整生产包。
// 单文件类型检查无法识别跨文件字段/工厂；未知类型虽须 fail-closed，也不能误伤合法字段。
func loadPluginShellProductionTypes(t *testing.T) map[string]typedStartFile {
	t.Helper()
	root := goalOSRepositoryRoot(t)
	const packagePath = "github.com/goalos/goalos/cmd/plugin-shell"
	typed := map[string]typedStartFile{}
	for _, goos := range []string{"windows", "linux", "darwin"} {
		metadata := goListPackagesInEnvironment(t, root,
			[]string{"GOOS=" + goos, "GOARCH=amd64", "CGO_ENABLED=0"},
			"-deps", "-export", "-json", "./cmd/plugin-shell")
		exports := exportDataMap(metadata)
		var target *goListExportPackage
		for _, meta := range metadata {
			if meta.ImportPath == packagePath {
				copy := meta
				target = &copy
				break
			}
		}
		if target == nil {
			t.Fatalf("go list %s did not return plugin-shell production package", goos)
		}
		filenames := target.CompiledGoFiles
		if len(filenames) == 0 {
			filenames = append(append([]string{}, target.GoFiles...), target.CgoFiles...)
		}
		fset := token.NewFileSet()
		files := make([]*ast.File, 0, len(filenames))
		parsedNames := make([]string, 0, len(filenames))
		for _, name := range filenames {
			if !filepath.IsAbs(name) {
				name = filepath.Join(target.Dir, name)
			}
			file, err := parser.ParseFile(fset, name, nil, 0)
			if err != nil {
				t.Fatalf("parse %s plugin-shell file %s: %v", goos, name, err)
			}
			files = append(files, file)
			parsedNames = append(parsedNames, name)
		}
		info := &types.Info{
			Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
			Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		lookup := func(path string) (io.ReadCloser, error) {
			filename, ok := exports[path]
			if !ok {
				return nil, fmt.Errorf("%s export data missing for %s", goos, path)
			}
			return os.Open(filename)
		}
		var typeErrors []string
		conf := types.Config{
			Importer: importer.ForCompiler(fset, "gc", lookup),
			Sizes:    types.SizesFor("gc", "amd64"),
			Error:    func(err error) { typeErrors = append(typeErrors, err.Error()) },
		}
		if _, err := conf.Check(packagePath, fset, files, info); err != nil || len(typeErrors) != 0 {
			t.Fatalf("type-check %s plugin-shell production package: %v (all errors: %v)", goos, err, typeErrors)
		}
		for i, file := range files {
			key := filepath.ToSlash(filepath.Join("cmd", "plugin-shell", filepath.Base(parsedNames[i])))
			entry := typed[key]
			entry.variants = append(entry.variants, typedStartVariant{
				goos: goos, fset: fset, file: file, info: info, alias: execSafeStartAlias(file),
			})
			typed[key] = entry
		}
	}
	return typed
}

type goListExportPackage struct {
	ImportPath      string
	ForTest         string
	Dir             string
	Export          string
	GoFiles         []string
	CgoFiles        []string
	CompiledGoFiles []string
}

// commandStdout 永远分离 stdout/stderr；go list 成功时也可在 stderr 写下载/编译诊断。
func commandStdout(cmd *exec.Cmd) (stdout, stderr []byte, err error) {
	var outBuffer, errBuffer bytes.Buffer
	cmd.Stdout = &outBuffer
	cmd.Stderr = &errBuffer
	err = cmd.Run()
	return outBuffer.Bytes(), errBuffer.Bytes(), err
}

func decodeGoListPackages(raw []byte) ([]goListExportPackage, error) {
	var packages []goListExportPackage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		var meta goListExportPackage
		if err := decoder.Decode(&meta); err == io.EOF {
			return packages, nil
		} else if err != nil {
			return nil, err
		}
		packages = append(packages, meta)
	}
}

func goListPackagesInEnvironment(t *testing.T, root string, extraEnv []string, args ...string) []goListExportPackage {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list"}, args...)...)
	cmd.Dir = root
	if len(extraEnv) != 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	stdout, stderr, err := commandStdout(cmd)
	if err != nil {
		t.Fatalf("go list %v: %v\nstdout:\n%s\nstderr:\n%s", args, err, stdout, stderr)
	}
	if len(stderr) != 0 {
		t.Logf("go list succeeded with separate stderr diagnostics:\n%s", stderr)
	}
	packages, err := decodeGoListPackages(stdout)
	if err != nil {
		t.Fatalf("decode go list JSON metadata: %v\nstdout:\n%s", err, stdout)
	}
	return packages
}

// TestStartScannerCommandHelperProcess — layer: integration 的进程夹具，lane: routine。
func TestStartScannerCommandHelperProcess(t *testing.T) {
	if os.Getenv("GOALOS_START_SCANNER_COMMAND_HELPER") != "json_with_stderr" {
		return
	}
	fmt.Fprintln(os.Stdout, `{"ImportPath":"fixture","Export":"fixture-export"}`)
	fmt.Fprintln(os.Stderr, "successful go-list-shaped diagnostic")
	os.Exit(0)
}

// TestCommandStdoutKeepsSuccessfulStderrSeparate — layer: integration, lane: routine。
// 成功命令同时写 JSON stdout 与诊断 stderr；二者不得拼接破坏元数据解码。
func TestCommandStdoutKeepsSuccessfulStderrSeparate(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartScannerCommandHelperProcess$")
	cmd.Env = append(os.Environ(), "GOALOS_START_SCANNER_COMMAND_HELPER=json_with_stderr")
	stdout, stderr, err := commandStdout(cmd)
	if err != nil {
		t.Fatalf("helper command failed: %v; stderr=%s", err, stderr)
	}
	if !strings.Contains(string(stderr), "successful go-list-shaped diagnostic") {
		t.Fatalf("helper did not exercise successful stderr: %q", stderr)
	}
	packages, err := decodeGoListPackages(stdout)
	if err != nil || len(packages) != 1 || packages[0].ImportPath != "fixture" {
		t.Fatalf("stdout JSON was corrupted by stderr: packages=%+v err=%v stdout=%q", packages, err, stdout)
	}
}

func exportDataMap(packages []goListExportPackage) map[string]string {
	exports := map[string]string{}
	for _, meta := range packages {
		if meta.Export == "" {
			continue
		}
		exports[meta.ImportPath] = meta.Export
		base, _, _ := strings.Cut(meta.ImportPath, " ")
		exports[base] = meta.Export
	}
	return exports
}

// loadStartFixtureExports 为合成 Go 源提供与真实包一致的 gc 导出数据。
// Unix x/sys 不在当前 vendor 中，相关用例明确只做未知类型 fail-closed，不冒充可编译证据。
func loadStartFixtureExports(t *testing.T) map[string]string {
	t.Helper()
	return loadStartFixtureExportsForGOOS(t, runtime.GOOS)
}

func loadStartFixtureExportsForGOOS(t *testing.T, goos string) map[string]string {
	t.Helper()
	args := []string{"-deps", "-export", "-json", "./internal/execsafe", "os", "os/exec", "testing", "reflect", "syscall",
		"github.com/goalos/goalos/internal/execsafe/testdata/safecall"}
	if goos == "windows" {
		args = append(args, "golang.org/x/sys/windows")
	}
	return exportDataMap(goListPackagesInEnvironment(t, goalOSRepositoryRoot(t),
		[]string{"GOOS=" + goos, "GOARCH=amd64", "CGO_ENABLED=0"}, args...))
}

func shouldStrictTypeCheckFixture(platform string) bool {
	switch platform {
	case "":
		return true
	case "windows":
		return runtime.GOOS == "windows"
	case "unix":
		return runtime.GOOS != "windows"
	default:
		return false // "partial"：故意未解析/跨文件，仅验证 fail-closed。
	}
}

func assertStartFixtureCompiles(t *testing.T, src string, exports map[string]string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, parser.AllErrors)
	if err != nil {
		t.Fatalf("strict fixture parse failed: %v", err)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	lookup := func(path string) (io.ReadCloser, error) {
		filename, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("fixture export data missing for %s", path)
		}
		return os.Open(filename)
	}
	var typeErrors []string
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "gc", lookup),
		Error:    func(err error) { typeErrors = append(typeErrors, err.Error()) },
	}
	_, checkErr := conf.Check("github.com/goalos/goalos/internal/execsafe/startscanfixture", fset, []*ast.File{file}, info)
	if checkErr != nil || len(typeErrors) != 0 {
		t.Fatalf("fixture must be compilable Go, checkErr=%v; all errors=%v\nsource:\n%s", checkErr, typeErrors, src)
	}
}

type startFixtureSource struct {
	name string
	src  string
}

// typeCheckStartFixturePackageForGOOS 严格编译显式选择的公共文件与平台文件，
// 返回公共文件的完整类型信息；构建标签由用例选择，不在扫描时丢掉后续 GOOS。
func typeCheckStartFixturePackageForGOOS(t *testing.T, goos string, exports map[string]string, sources ...startFixtureSource) (*token.FileSet, *ast.File, *types.Info) {
	t.Helper()
	if len(sources) == 0 {
		t.Fatal("fixture package has no files")
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(sources))
	for _, source := range sources {
		file, err := parser.ParseFile(fset, source.name, source.src, parser.AllErrors)
		if err != nil {
			t.Fatalf("strict %s fixture parse failed for %s: %v", goos, source.name, err)
		}
		files = append(files, file)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	lookup := func(path string) (io.ReadCloser, error) {
		filename, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("%s fixture export data missing for %s", goos, path)
		}
		return os.Open(filename)
	}
	var typeErrors []string
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "gc", lookup),
		Sizes:    types.SizesFor("gc", "amd64"),
		Error:    func(err error) { typeErrors = append(typeErrors, err.Error()) },
	}
	_, checkErr := conf.Check("github.com/goalos/goalos/internal/execsafe/startscanfixture", fset, files, info)
	if checkErr != nil || len(typeErrors) != 0 {
		t.Fatalf("%s fixture must be compilable Go, checkErr=%v; all errors=%v", goos, checkErr, typeErrors)
	}
	return fset, files[0], info
}

// loadExecutorShellTestTypesForGOOS 用指定 GOOS 的全包 go/types 信息识别 Execute、testing.T/TestMain 等跨文件类型。
func loadExecutorShellTestTypesForGOOS(t *testing.T, root, goos string) typedStartVariant {
	t.Helper()
	metadata := goListPackagesInEnvironment(t, root,
		[]string{"GOOS=" + goos, "GOARCH=amd64", "CGO_ENABLED=0"},
		"-deps", "-export", "-json", "-test", "./internal/pluginrunner")
	exports := exportDataMap(metadata)
	var target *goListExportPackage
	for _, meta := range metadata {
		for _, name := range append(append([]string{}, meta.GoFiles...), meta.CompiledGoFiles...) {
			if filepath.Base(name) == "executor_shell_test.go" && meta.ForTest == "github.com/goalos/goalos/internal/pluginrunner" {
				copy := meta
				target = &copy
			}
		}
	}
	if target == nil {
		t.Fatalf("go list %s did not return the complete pluginrunner test variant", goos)
	}
	filenames := target.CompiledGoFiles
	if len(filenames) == 0 {
		filenames = append(append([]string{}, target.GoFiles...), target.CgoFiles...)
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(filenames))
	var executor *ast.File
	want := filepath.Join(root, "internal", "pluginrunner", "executor_shell_test.go")
	for _, name := range filenames {
		if !filepath.IsAbs(name) {
			name = filepath.Join(target.Dir, name)
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s complete test package file %s: %v", goos, name, err)
		}
		files = append(files, file)
		if sameFilePath(name, want) {
			executor = file
		}
	}
	if executor == nil {
		t.Fatalf("typed executor test file not found in %s complete package: %s", goos, want)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	lookup := func(path string) (io.ReadCloser, error) {
		filename, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("%s go list export data missing for %s", goos, path)
		}
		return os.Open(filename)
	}
	var typeErrors []string
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "gc", lookup),
		Sizes:    types.SizesFor("gc", "amd64"),
		Error:    func(err error) { typeErrors = append(typeErrors, err.Error()) },
	}
	pkgPath, _, _ := strings.Cut(target.ImportPath, " ")
	if _, err := conf.Check(pkgPath, fset, files, info); err != nil || len(typeErrors) != 0 {
		t.Fatalf("type-check %s complete pluginrunner test package: %v (all errors: %v)", goos, err, typeErrors)
	}
	return typedStartVariant{goos: goos, fset: fset, file: executor, info: info, alias: execSafeStartAlias(executor)}
}

// loadExecutorShellTestVariants 保留公共 staging 文件的全部目标 GOOS 变体，不只扫描开发机宿主。
func loadExecutorShellTestVariants(t *testing.T) []typedStartVariant {
	t.Helper()
	root := goalOSRepositoryRoot(t)
	variants := make([]typedStartVariant, 0, 3)
	for _, goos := range []string{"windows", "linux", "darwin"} {
		variants = append(variants, loadExecutorShellTestTypesForGOOS(t, root, goos))
	}
	return variants
}

func sameFilePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func restrictedFunctionBody(file *ast.File, functionName string) *ast.BlockStmt {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == functionName {
			return fn.Body
		}
	}
	return nil
}

func inspectRestrictedStartNodeWithTypes(fset *token.FileSet, file *ast.File, alias, functionName string, info *types.Info) (int, []string) {
	body := restrictedFunctionBody(file, functionName)
	if body == nil {
		return 0, []string{"registered function is missing: " + functionName}
	}
	anchors, violations := inspectStartNodeWithTypes(fset, file, alias, body, info)
	if anchors != 1 {
		violations = append(violations, fmt.Sprintf("execsafe.Start anchor count=%d, want exactly 1", anchors))
	}
	return anchors, violations
}

// inspectRestrictedStarts 只分析登记的受限函数，避免把 TestMain 的 m.Run 等非进程调用误伤。
func inspectRestrictedStarts(filename, functionName string, src []byte, exports map[string]string) (int, []string) {
	fset, file, alias, err := parseStartSource(filename, src)
	if err != nil {
		return 0, []string{fmt.Sprintf("parse: %v", err)}
	}
	return inspectRestrictedStartNodeWithTypes(fset, file, alias, functionName, typeCheckStartSource(fset, file, exports))
}

func inspectWholeFileStarts(filename string, src []byte, exports map[string]string) (int, []string) {
	fset, file, alias, err := parseStartSource(filename, src)
	if err != nil {
		return 0, []string{fmt.Sprintf("parse: %v", err)}
	}
	return inspectStartNode(fset, file, alias, file, exports)
}

func goalOSRepositoryRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(thisFile), "..", "..")
}

// TestRestrictedProcessStartsUseExecSafe — layer: contract, lane: routine。
// 同时钉住生产两入口和沙箱内测试孙进程入口；缺文件/函数/正锚点均 fail-closed。
func TestRestrictedProcessStartsUseExecSafe(t *testing.T) {
	root := goalOSRepositoryRoot(t)
	exports := loadStartFixtureExports(t)
	for _, spec := range restrictedStartSpecs {
		t.Run(spec.file+"/"+spec.function, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(spec.file)))
			if err != nil {
				t.Fatal(err)
			}
			anchors, violations := inspectRestrictedStarts(spec.file, spec.function, raw, exports)
			if anchors != 1 || len(violations) != 0 {
				t.Fatalf("restricted start contract failed: anchors=%d violations:\n%s", anchors, strings.Join(violations, "\n"))
			}
		})
	}
}

// TestPluginShellProductionStartsUseExecSafe — layer: contract, lane: routine。
// 全目录扫描防止在登记函数之外、另一个生产文件或包级初始化中新增裸进程入口。
func TestPluginShellProductionStartsUseExecSafe(t *testing.T) {
	dir := filepath.Join(goalOSRepositoryRoot(t), "cmd", "plugin-shell")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	typedFiles := loadPluginShellProductionTypes(t)
	files := 0
	totalAnchors := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files++
		t.Run(name, func(t *testing.T) {
			key := filepath.ToSlash(filepath.Join("cmd", "plugin-shell", name))
			typed, ok := typedFiles[key]
			if !ok {
				t.Fatalf("no full-package GOOS type information for %s", key)
			}
			expectedGOOS := map[string]bool{}
			for _, goos := range []string{"windows", "linux", "darwin"} {
				context := build.Default
				context.GOOS = goos
				context.GOARCH = "amd64"
				context.CgoEnabled = false
				match, err := context.MatchFile(dir, name)
				if err != nil {
					t.Fatalf("match %s for GOOS=%s: %v", key, goos, err)
				}
				if match {
					expectedGOOS[goos] = true
				}
			}
			if len(expectedGOOS) == 0 {
				t.Fatalf("independent build matching found no applicable GOOS for %s", key)
			}
			if len(typed.variants) != len(expectedGOOS) {
				t.Fatalf("%s retained %d GOOS variants, want exact applicable set %v", key, len(typed.variants), expectedGOOS)
			}
			fileAnchors := -1
			seenGOOS := map[string]bool{}
			violations := []string{}
			for _, variant := range typed.variants {
				if seenGOOS[variant.goos] {
					t.Fatalf("duplicate GOOS variant %s for %s", variant.goos, key)
				}
				seenGOOS[variant.goos] = true
				anchors, variantViolations := inspectStartNodeWithTypes(variant.fset, variant.file, variant.alias, variant.file, variant.info)
				if fileAnchors < 0 {
					fileAnchors = anchors
				} else if anchors != fileAnchors {
					violations = append(violations, fmt.Sprintf("GOOS=%s anchor count=%d differs from first GOOS count=%d", variant.goos, anchors, fileAnchors))
				}
				for _, violation := range variantViolations {
					violations = append(violations, "GOOS="+variant.goos+": "+violation)
				}
			}
			for goos := range expectedGOOS {
				if !seenGOOS[goos] {
					t.Fatalf("%s missing applicable GOOS=%s type information", key, goos)
				}
			}
			// 锚点是同一份公共源码的语法事实，只按文件计一次；类型判定仍逐 GOOS 全跑。
			totalAnchors += fileAnchors
			if len(violations) != 0 {
				t.Fatalf("production process-start bypass:\n%s", strings.Join(violations, "\n"))
			}
		})
	}
	if files == 0 {
		t.Fatal("no plugin-shell production files scanned")
	}
	if totalAnchors != 2 {
		t.Fatalf("plugin-shell execsafe.Start anchors=%d, want exactly 2 registered production entries", totalAnchors)
	}
}

// TestRestrictedStartScannerSyntheticBypasses — layer: contract, lane: routine。
// 每个反例同时保留一个合法锚点，并精确要求目标违规；无/双锚点单独断言，不能互相代签。
// 当前平台可解析的 fixture 必须另经严格 go/types 检查，编译错误不得冒充扫描 RED。
func TestRestrictedStartScannerSyntheticBypasses(t *testing.T) {
	cases := []struct {
		name          string
		call          string
		alias         string
		compileOn     string
		wantAnchors   int
		wantViolation string
	}{
		{name: "direct_wrapper", call: "execsafe.Start(cmd)", wantAnchors: 1},
		{name: "response_output_field", call: "var resp struct{ Output string }; _ = resp.Output", wantAnchors: 1},
		{name: "alias_wrapper", call: "es.Start(cmd)", alias: `es "github.com/goalos/goalos/internal/execsafe"`, wantAnchors: 1},
		{name: "bare_start", call: "cmd.Start()", wantAnchors: 1, wantViolation: "bare exec convenience start bypass: Start"},
		{name: "run", call: "cmd.Run()", wantAnchors: 1, wantViolation: "bare exec convenience start bypass: Run"},
		{name: "output", call: "cmd.Output()", wantAnchors: 1, wantViolation: "bare exec convenience start bypass: Output"},
		{name: "combined_output", call: "cmd.CombinedOutput()", wantAnchors: 1, wantViolation: "bare exec convenience start bypass: CombinedOutput"},
		{name: "method_value", call: "f := cmd.Start; _ = f", wantAnchors: 1, wantViolation: "exec method value bypass: Start"},
		{name: "complex_method_value", call: "f := factory().Output; _ = f", wantAnchors: 1, wantViolation: "exec method value bypass: Output"},
		{name: "native_method_value", call: "f := os.StartProcess; _ = f", wantAnchors: 1, wantViolation: "native method value bypass: StartProcess"},
		{name: "wrapper_method_value", call: "f := execsafe.Start; _ = f", wantAnchors: 1, wantViolation: "exec method value bypass: Start"},
		{name: "native_start", call: `os.StartProcess("", nil, nil)`, wantAnchors: 1, wantViolation: "native process-start bypass: StartProcess"},
		{name: "native_create", call: "windows.CreateProcess(nil, nil, nil, nil, false, 0, nil, nil, nil, nil)", compileOn: "windows", wantAnchors: 1, wantViolation: "native process-start bypass: CreateProcess"},
		{name: "no_anchor", call: "_ = cmd", wantAnchors: 0, wantViolation: "anchor count=0"},
		{name: "duplicate_anchor", call: "execsafe.Start(cmd); execsafe.Start(cmd)", wantAnchors: 2, wantViolation: "anchor count=2"},
	}
	exports := loadStartFixtureExports(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			importLine := `"github.com/goalos/goalos/internal/execsafe"`
			if tc.alias != "" {
				importLine = tc.alias
			}
			if tc.name == "no_anchor" {
				importLine = `_ "github.com/goalos/goalos/internal/execsafe"`
			}
			body := tc.call
			if tc.name != "direct_wrapper" && tc.name != "alias_wrapper" && tc.name != "no_anchor" && tc.name != "duplicate_anchor" {
				body = "execsafe.Start(cmd); " + body
			}
			extraImports := ""
			if strings.Contains(tc.call, "os.") {
				extraImports += "\"os\"\n"
			}
			if strings.Contains(tc.call, "windows.") {
				extraImports += "\"golang.org/x/sys/windows\"\n"
			}
			src := "package fixture\nimport (\n" + importLine + "\n\"os/exec\"\n\"testing\"\n" + extraImports + ")\n" +
				"func factory() *exec.Cmd { return nil }\n" +
				"func spawnWorkerProcess() { var cmd *exec.Cmd; " + body + " }\n" +
				"func TestMain(m *testing.M) { _ = m }\n"
			if shouldStrictTypeCheckFixture(tc.compileOn) {
				assertStartFixtureCompiles(t, src, exports)
			}
			anchors, violations := inspectRestrictedStarts("fixture.go", "spawnWorkerProcess", []byte(src), exports)
			assertExactScanResult(t, anchors, violations, tc.wantAnchors, tc.wantViolation)
		})
	}
}

func assertExactScanResult(t *testing.T, anchors int, violations []string, wantAnchors int, wantViolation string) {
	t.Helper()
	if anchors != wantAnchors {
		t.Fatalf("anchors=%d want=%d; violations=%v", anchors, wantAnchors, violations)
	}
	if wantViolation == "" {
		if len(violations) != 0 {
			t.Fatalf("valid control rejected: %v", violations)
		}
		return
	}
	if len(violations) != 1 {
		t.Fatalf("violations=%v, want exactly one %q violation", violations, wantViolation)
	}
	if !strings.Contains(violations[0], wantViolation) {
		t.Fatalf("violation=%q, want kind/name %q", violations[0], wantViolation)
	}
	if !strings.Contains(wantViolation, "anchor count") && !strings.Contains(violations[0], "fixture.go:") {
		t.Fatalf("violation lacks source position: %q", violations[0])
	}
}

// TestWholeFileReviewSyntheticBoundaries — layer: contract, lane: routine。
// 跨 helper、值/提升方法、反射/native、TestMain 对象绑定与具体非命令类型均有独立正反例。
func TestWholeFileReviewSyntheticBoundaries(t *testing.T) {
	cases := []struct {
		name           string
		execSafeImport string
		extraImport    string
		mainBody       string
		extraDecl      string
		testMainBody   string
		compileOn      string
		zeroAnchor     bool
		wantViolation  string
	}{
		{name: "cross_helper_bare_start", mainBody: "execsafe.Start(cmd)", extraDecl: "func newTreeHelperChildCommand() { var other *exec.Cmd; other.Start() }", wantViolation: "bare exec convenience start bypass: Start"},
		{name: "exec_cmd_value_start", mainBody: `execsafe.Start(cmd); other := *exec.Command("unrestricted"); other.Start()`, wantViolation: "bare exec convenience start bypass: Start"},
		{name: "exec_cmd_value_run", mainBody: `execsafe.Start(cmd); other := *exec.Command("unrestricted"); other.Run()`, wantViolation: "bare exec convenience start bypass: Run"},
		{name: "exec_cmd_value_output", mainBody: `execsafe.Start(cmd); other := *exec.Command("unrestricted"); other.Output()`, wantViolation: "bare exec convenience start bypass: Output"},
		{name: "exec_cmd_value_combined_output", mainBody: `execsafe.Start(cmd); other := *exec.Command("unrestricted"); other.CombinedOutput()`, wantViolation: "bare exec convenience start bypass: CombinedOutput"},
		{name: "exec_cmd_value_method_value", mainBody: `execsafe.Start(cmd); other := *exec.Command("unrestricted"); f := other.Output; _ = f`, wantViolation: "exec method value bypass: Output"},
		{name: "exec_method_expression_call", mainBody: "execsafe.Start(cmd); (*exec.Cmd).Start(cmd)", wantViolation: "bare exec convenience start bypass: Start"},
		{name: "exec_method_expression_value", mainBody: "execsafe.Start(cmd); f := (*exec.Cmd).Start; _ = f", wantViolation: "exec method value bypass: Start"},
		{name: "promoted_exec_start", mainBody: "execsafe.Start(cmd); var other EmbeddedCmd; other.Start()", extraDecl: "type EmbeddedCmd struct{ *exec.Cmd }", wantViolation: "bare exec convenience start bypass: Start"},
		{name: "promoted_exec_method_value", mainBody: "execsafe.Start(cmd); var other EmbeddedCmd; f := other.Output; _ = f", extraDecl: "type EmbeddedCmd struct{ *exec.Cmd }", wantViolation: "exec method value bypass: Output"},
		{name: "promoted_value_exec_combined_output", mainBody: "execsafe.Start(cmd); var other EmbeddedValueCmd; other.CombinedOutput()", extraDecl: "type EmbeddedValueCmd struct{ exec.Cmd }", wantViolation: "bare exec convenience start bypass: CombinedOutput"},
		{name: "cross_file_factory", mainBody: "execsafe.Start(cmd); other := commandFromAnotherFile(); other.Start()", compileOn: "partial", wantViolation: "bare exec convenience start bypass: Start"},
		{name: "unknown_factory_method_value", mainBody: "execsafe.Start(cmd); f := commandFromAnotherFile().Output; _ = f", compileOn: "partial", wantViolation: "exec method value bypass: Output"},
		{name: "unknown_native_receiver", mainBody: "execsafe.Start(cmd); other := nativeFromAnotherFile(); other.Exec()", compileOn: "partial", wantViolation: "native process-start bypass: Exec"},
		{name: "reflection_literal", extraImport: `"reflect"`, mainBody: `execsafe.Start(cmd); reflect.ValueOf(cmd).MethodByName("Start").Call(nil)`, wantViolation: "reflect import forbidden"},
		{name: "reflection_dynamic", extraImport: `"reflect"`, mainBody: `execsafe.Start(cmd); name := "Run"; _ = reflect.ValueOf(cmd).MethodByName(name)`, wantViolation: "reflect import forbidden"},
		{name: "reflection_index", extraImport: `"reflect"`, mainBody: "execsafe.Start(cmd); reflect.ValueOf(cmd).Method(0).Call(nil)", wantViolation: "reflect import forbidden"},
		{name: "native_exec", extraImport: `"syscall"`, mainBody: `execsafe.Start(cmd); syscall.Exec("", nil, nil)`, wantViolation: "native process-start bypass: Exec"},
		{name: "native_syscall_fork_exec", extraImport: `"syscall"`, mainBody: `execsafe.Start(cmd); syscall.ForkExec("", nil, nil)`, compileOn: "unix", wantViolation: "native process-start bypass: ForkExec"},
		{name: "native_syscall_fork_exec_method_value", extraImport: `"syscall"`, mainBody: "execsafe.Start(cmd); f := syscall.ForkExec; _ = f", compileOn: "unix", wantViolation: "native method value bypass: ForkExec"},
		{name: "native_unix_direct", extraImport: `"golang.org/x/sys/unix"`, mainBody: `execsafe.Start(cmd); unix.ForkExec("", nil, nil)`, compileOn: "partial", wantViolation: "native process-start bypass: ForkExec"},
		{name: "native_unix_method_value", extraImport: `"golang.org/x/sys/unix"`, mainBody: "execsafe.Start(cmd); f := unix.ForkExec; _ = f", compileOn: "partial", wantViolation: "native method value bypass: ForkExec"},
		{name: "native_posix_spawn", extraImport: `"golang.org/x/sys/unix"`, mainBody: `execsafe.Start(cmd); unix.PosixSpawn("", nil, nil, nil)`, compileOn: "partial", wantViolation: "native process-start bypass: PosixSpawn"},
		{name: "native_posix_spawnp_method_value", extraImport: `"golang.org/x/sys/unix"`, mainBody: "execsafe.Start(cmd); f := unix.PosixSpawnp; _ = f", compileOn: "partial", wantViolation: "native method value bypass: PosixSpawnp"},
		{name: "native_dot_import", extraImport: `. "golang.org/x/sys/unix"`, mainBody: "execsafe.Start(cmd); _ = ForkExec", compileOn: "partial", wantViolation: "native dot import forbidden"},
		{name: "execsafe_dot_import", execSafeImport: `. "github.com/goalos/goalos/internal/execsafe"`, mainBody: "Start(cmd)", compileOn: "partial", zeroAnchor: true, wantViolation: "execsafe dot import forbidden"},
		{name: "valid_test_main_and_testing_t", mainBody: `execsafe.Start(cmd); var t *testing.T; t.Run("case", func(t *testing.T) {})`, testMainBody: "os.Exit(m.Run())"},
		{name: "valid_exec_result_output", mainBody: "execsafe.Start(cmd); res := Execute(); _ = res.Output", testMainBody: "os.Exit(m.Run())"},
		{name: "valid_non_native_exec_method", mainBody: "execsafe.Start(cmd); var r Runner; r.Exec()", extraDecl: "type Runner struct{}\nfunc (Runner) Exec() {}", testMainBody: "os.Exit(m.Run())"},
		{name: "test_main_other_start", mainBody: "execsafe.Start(cmd)", testMainBody: "var other *exec.Cmd; other.Start()", wantViolation: "bare exec convenience start bypass: Start"},
		{name: "test_main_shadowed_run", mainBody: "execsafe.Start(cmd)", testMainBody: "{ m := &testing.M{}; m.Run() }", wantViolation: "testing.M Run outside bound TestMain parameter call"},
		{name: "test_main_value_shadowed_run", mainBody: "execsafe.Start(cmd)", testMainBody: "{ m := testing.M{}; m.Run() }", wantViolation: "testing.M Run outside bound TestMain parameter call"},
		{name: "promoted_testing_m_run", mainBody: "execsafe.Start(cmd)", extraDecl: "type EmbeddedM struct{ *testing.M }", testMainBody: "{ var embedded EmbeddedM; embedded.Run() }", wantViolation: "testing.M Run outside bound TestMain parameter call"},
		{name: "native_package_shadow_valid", extraImport: `"syscall"`, mainBody: "execsafe.Start(cmd); syscall := Runner{}; syscall.Exec()", extraDecl: "var _ = syscall.Getpid\ntype Runner struct{}\nfunc (Runner) Exec() {}", testMainBody: "os.Exit(m.Run())"},
		{name: "native_package_shadow_invalid", extraImport: `"syscall"`, mainBody: "execsafe.Start(cmd); var syscall = nativeFromAnotherFile(); syscall.Exec()", extraDecl: "var _ = syscall.Getpid", compileOn: "partial", wantViolation: "native process-start bypass: Exec"},
		{name: "test_main_method_value", mainBody: "execsafe.Start(cmd)", testMainBody: "f := m.Run; _ = f", wantViolation: "testing.M Run method value or unbound call"},
		{name: "interface_run", mainBody: "execsafe.Start(cmd); var x interface{ Run() }; x.Run()", wantViolation: "bare exec convenience start bypass: Run"},
	}
	exports := loadStartFixtureExports(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			execSafeImport := `"github.com/goalos/goalos/internal/execsafe"`
			if tc.execSafeImport != "" {
				execSafeImport = tc.execSafeImport
			}
			extraImport := ""
			if tc.extraImport != "" {
				extraImport = tc.extraImport + "\n"
			}
			osImport := ""
			if strings.Contains(tc.mainBody, "os.") || strings.Contains(tc.testMainBody, "os.") {
				osImport = "\"os\"\n"
			}
			// 反例默认不放 m.Run，避免无关违规把漏检伪装成 RED。
			src := "package fixture\nimport (\n" + execSafeImport + "\n" + osImport + "\"os/exec\"\n\"testing\"\n" + extraImport + ")\n" +
				"type ExecResult struct{ Output string }\nfunc Execute() *ExecResult { return nil }\n" + tc.extraDecl + "\n" +
				"func spawnWorkerProcess() { var cmd *exec.Cmd; " + tc.mainBody + " }\n" +
				"func TestMain(m *testing.M) { " + tc.testMainBody + " }\n"
			if shouldStrictTypeCheckFixture(tc.compileOn) {
				assertStartFixtureCompiles(t, src, exports)
			}
			anchors, violations := inspectWholeFileStarts("fixture.go", []byte(src), exports)
			wantAnchors := 1
			if tc.zeroAnchor {
				wantAnchors = 0
			}
			assertExactScanResult(t, anchors, violations, wantAnchors, tc.wantViolation)
		})
	}
}

// TestExecutorShellHelperWholeFileStartsUseExecSafe — layer: contract, lane: routine。
// staged 文件全量覆盖构造器、测试 helper 和包级初始化；全包类型信息只豁免真正的 testing/字段用法。
func TestExecutorShellHelperWholeFileStartsUseExecSafe(t *testing.T) {
	variants := loadExecutorShellTestVariants(t)
	wantGOOS := map[string]bool{"windows": true, "linux": true, "darwin": true}
	if len(variants) != len(wantGOOS) {
		t.Fatalf("executor common file retained %d GOOS variants, want exact windows/linux/darwin set", len(variants))
	}
	seenGOOS := map[string]bool{}
	fileAnchors := -1
	violations := []string{}
	for _, variant := range variants {
		if !wantGOOS[variant.goos] || seenGOOS[variant.goos] {
			t.Fatalf("unexpected or duplicate executor GOOS variant %q", variant.goos)
		}
		seenGOOS[variant.goos] = true
		anchors, variantViolations := inspectStartNodeWithTypes(variant.fset, variant.file, variant.alias, variant.file, variant.info)
		if fileAnchors < 0 {
			fileAnchors = anchors
		} else if anchors != fileAnchors {
			violations = append(violations, fmt.Sprintf("GOOS=%s anchor count=%d differs from first GOOS count=%d", variant.goos, anchors, fileAnchors))
		}
		for _, violation := range variantViolations {
			violations = append(violations, "GOOS="+variant.goos+": "+violation)
		}
	}
	for goos := range wantGOOS {
		if !seenGOOS[goos] {
			t.Errorf("executor common file missing GOOS=%s", goos)
		}
	}
	if fileAnchors != 2 || len(violations) != 0 {
		t.Fatalf("whole-file executor contract: anchors=%d want=2 violations=%v", fileAnchors, violations)
	}
}

// TestExecSafeAnchorRequiresBoundPackage — layer: contract, lane: routine。
// 同名局部变量不得伪装 execsafe 包锚点；普通同名 Start 与合法真锚点仍分别保持原语义。
func TestExecSafeAnchorRequiresBoundPackage(t *testing.T) {
	forgedSource := `package fixture
import (
 "os/exec"
 "github.com/goalos/goalos/internal/execsafe"
)
var _ = execsafe.Start
func runExecutorContractHelper() {
 child := exec.Command("unrestricted")
 execsafe := child
 if err := execsafe.Start(); err != nil { return }
}
`
	exports := loadStartFixtureExports(t)
	fset, file, info := typeCheckStartFixturePackageForGOOS(t, runtime.GOOS, exports,
		startFixtureSource{name: "fixture.go", src: forgedSource})
	t.Run("same_name_variable", func(t *testing.T) {
		anchors, violations := inspectRestrictedStartNodeWithTypes(fset, file, "execsafe", "runExecutorContractHelper", info)
		if anchors != 0 {
			t.Fatalf("forged local variable counted as package anchor: anchors=%d violations=%v", anchors, violations)
		}
		if len(violations) != 2 || !strings.Contains(violations[0], "bare exec convenience start bypass: Start") ||
			!strings.Contains(violations[1], "execsafe.Start anchor count=0") {
			t.Fatalf("forged anchor must produce target bypass and zero-anchor failure, got %v", violations)
		}
	})
	t.Run("missing_type_object", func(t *testing.T) {
		anchors, violations := inspectRestrictedStartNodeWithTypes(fset, file, "execsafe", "runExecutorContractHelper", nil)
		if anchors != 0 || len(violations) != 2 || !strings.Contains(violations[0], "bare exec convenience start bypass: Start") ||
			!strings.Contains(violations[1], "execsafe.Start anchor count=0") {
			t.Fatalf("unknown identifier object must fail closed: anchors=%d violations=%v", anchors, violations)
		}
	})
	t.Run("true_and_forged_anchor", func(t *testing.T) {
		src := `package fixture
import (
 "os/exec"
 "github.com/goalos/goalos/internal/execsafe"
)
func runExecutorContractHelper() {
 var cmd *exec.Cmd
 if err := execsafe.Start(cmd); err != nil { return }
 {
  execsafe := cmd
  if err := execsafe.Start(); err != nil { return }
 }
}
`
		strictFset, strictFile, strictInfo := typeCheckStartFixturePackageForGOOS(t, runtime.GOOS, exports,
			startFixtureSource{name: "fixture.go", src: src})
		anchors, violations := inspectRestrictedStartNodeWithTypes(strictFset, strictFile, "execsafe", "runExecutorContractHelper", strictInfo)
		assertExactScanResult(t, anchors, violations, 1, "bare exec convenience start bypass: Start")
	})
	t.Run("ordinary_same_name_start", func(t *testing.T) {
		src := `package fixture
import "github.com/goalos/goalos/internal/execsafe"
var _ = execsafe.Start
type ordinaryStarter struct{}
func (ordinaryStarter) Start() {}
func runExecutorContractHelper() {
 execsafe := ordinaryStarter{}
 execsafe.Start()
}
`
		strictFset, strictFile, strictInfo := typeCheckStartFixturePackageForGOOS(t, runtime.GOOS, exports,
			startFixtureSource{name: "fixture.go", src: src})
		body := restrictedFunctionBody(strictFile, "runExecutorContractHelper")
		if body == nil {
			t.Fatal("ordinary fixture function missing")
		}
		anchors, violations := inspectStartNodeWithTypes(strictFset, strictFile, "execsafe", body, strictInfo)
		assertExactScanResult(t, anchors, violations, 0, "")
	})
}

// TestCrossGOOSCommonFileUsesEachPlatformType — layer: contract, lane: routine。
// 同一公共文件在 Windows 绑定普通 Start，在 Linux/Darwin 绑定提升的 exec.Cmd.Start。
func TestCrossGOOSCommonFileUsesEachPlatformType(t *testing.T) {
	common := `package fixture
import (
 "os/exec"
 "github.com/goalos/goalos/internal/execsafe"
)
func spawnWorkerProcess() {
 cmd := exec.Command("audited")
 if err := execsafe.Start(cmd); err != nil { return }
 command := newPlatformCommand()
 command.Start()
}
`
	windowsPlatform := `//go:build windows
package fixture
type platformCommand struct{}
func (platformCommand) Start() {}
func newPlatformCommand() platformCommand { return platformCommand{} }
`
	unixPlatform := `//go:build linux || darwin
package fixture
import "os/exec"
type platformCommand struct{ *exec.Cmd }
func newPlatformCommand() platformCommand { return platformCommand{} }
`
	for _, tc := range []struct {
		goos          string
		platform      startFixtureSource
		wantViolation string
	}{
		{goos: "windows", platform: startFixtureSource{name: "platform_windows.go", src: windowsPlatform}},
		{goos: "linux", platform: startFixtureSource{name: "platform_unix.go", src: unixPlatform}, wantViolation: "bare exec convenience start bypass: Start"},
		{goos: "darwin", platform: startFixtureSource{name: "platform_unix.go", src: unixPlatform}, wantViolation: "bare exec convenience start bypass: Start"},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			exports := loadStartFixtureExportsForGOOS(t, tc.goos)
			fset, file, info := typeCheckStartFixturePackageForGOOS(t, tc.goos, exports,
				startFixtureSource{name: "fixture.go", src: common}, tc.platform)
			anchors, violations := inspectStartNodeWithTypes(fset, file, "execsafe", file, info)
			assertExactScanResult(t, anchors, violations, 1, tc.wantViolation)
		})
	}
}

func numberedSyscallCall(name string, argumentCount int, windowsConvention bool) string {
	args := []string{"1"}
	if windowsConvention {
		args = append(args, "0") // Windows 第二形参是 nargs。
	}
	for range argumentCount {
		args = append(args, "0")
	}
	return "syscall." + name + "(" + strings.Join(args, ", ") + ")"
}

// TestNativeDynamicAndRawSyscallBoundaries — layer: contract, lane: routine。
// 动态 Proc/LazyProc.Call 与 raw syscall 默认拒绝；仅审计过的 fcntl 直调和非 native Call 放行。
func TestNativeDynamicAndRawSyscallBoundaries(t *testing.T) {
	cases := []struct {
		name          string
		goos          string
		extraImports  string
		extraDecl     string
		body          string
		wantViolation string
	}{
		{name: "windows_proc_call", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `var proc *windows.Proc; proc.Call()`, wantViolation: "native Proc.Call bypass"},
		{name: "windows_proc_call_method_value", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `var proc *windows.Proc; f := proc.Call; _ = f`, wantViolation: "native Proc.Call method value bypass"},
		{name: "windows_proc_method_expression", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `var proc *windows.Proc; (*windows.Proc).Call(proc)`, wantViolation: "native Proc.Call bypass"},
		{name: "windows_proc_method_expression_value", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `f := (*windows.Proc).Call; _ = f`, wantViolation: "native Proc.Call method value bypass"},
		{name: "windows_embedded_proc_call", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, extraDecl: `type embeddedProc struct{ *windows.Proc }`, body: `var proc embeddedProc; proc.Call()`, wantViolation: "native Proc.Call bypass"},
		{name: "windows_lazy_proc_call", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateProcessW").Call()`, wantViolation: "native LazyProc.Call bypass"},
		{name: "windows_lazy_proc_call_method_value", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateProcessW"); f := proc.Call; _ = f`, wantViolation: "native LazyProc.Call method value bypass"},
		{name: "windows_lazy_proc_method_expression_value", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `f := (*windows.LazyProc).Call; _ = f`, wantViolation: "native LazyProc.Call method value bypass"},
		{name: "syscall_proc_call", goos: "windows", extraImports: `"syscall"`, body: `var proc *syscall.Proc; proc.Call()`, wantViolation: "native Proc.Call bypass"},
		{name: "syscall_proc_call_method_value", goos: "windows", extraImports: `"syscall"`, body: `var proc *syscall.Proc; f := proc.Call; _ = f`, wantViolation: "native Proc.Call method value bypass"},
		{name: "syscall_proc_method_expression", goos: "windows", extraImports: `"syscall"`, body: `var proc *syscall.Proc; (*syscall.Proc).Call(proc)`, wantViolation: "native Proc.Call bypass"},
		{name: "syscall_lazy_proc_call", goos: "windows", extraImports: `"syscall"`, body: `proc := syscall.NewLazyDLL("kernel32.dll").NewProc("CreateProcessW"); proc.Call()`, wantViolation: "native LazyProc.Call bypass"},
		{name: "syscall_lazy_proc_call_method_value", goos: "windows", extraImports: `"syscall"`, body: `proc := syscall.NewLazyDLL("kernel32.dll").NewProc("CreateProcessW"); f := proc.Call; _ = f`, wantViolation: "native LazyProc.Call method value bypass"},
		{name: "syscall_lazy_proc_method_expression_value", goos: "windows", extraImports: `"syscall"`, body: `f := (*syscall.LazyProc).Call; _ = f`, wantViolation: "native LazyProc.Call method value bypass"},
		{name: "syscall6_numeric_trap", goos: "windows", extraImports: `"syscall"`, body: `syscall.Syscall6(1, 0, 0, 0, 0, 0, 0, 0)`, wantViolation: "raw syscall bypass: Syscall6"},
		{name: "windows_syscall_numeric_trap", goos: "windows", extraImports: `"syscall"`, body: `syscall.Syscall(1, 0, 0, 0, 0)`, wantViolation: "raw syscall bypass: Syscall"},
		{name: "syscall9_numeric_trap", goos: "windows", extraImports: `"syscall"`, body: numberedSyscallCall("Syscall9", 9, true), wantViolation: "raw syscall bypass: Syscall9"},
		{name: "syscall12_numeric_trap", goos: "windows", extraImports: `"syscall"`, body: numberedSyscallCall("Syscall12", 12, true), wantViolation: "raw syscall bypass: Syscall12"},
		{name: "syscall15_numeric_trap", goos: "windows", extraImports: `"syscall"`, body: numberedSyscallCall("Syscall15", 15, true), wantViolation: "raw syscall bypass: Syscall15"},
		{name: "syscall18_numeric_trap", goos: "windows", extraImports: `"syscall"`, body: numberedSyscallCall("Syscall18", 18, true), wantViolation: "raw syscall bypass: Syscall18"},
		{name: "syscalln_numeric_trap", goos: "windows", extraImports: `"syscall"`, body: `syscall.SyscallN(1, 0, 0)`, wantViolation: "raw syscall bypass: SyscallN"},
		{name: "windows_syscall_method_value", goos: "windows", extraImports: `"syscall"`, body: `f := syscall.Syscall; _ = f`, wantViolation: "raw syscall method value bypass: Syscall"},
		{name: "linux_sys_execve", goos: "linux", extraImports: `"syscall"`, body: `syscall.Syscall(syscall.SYS_EXECVE, 0, 0, 0)`, wantViolation: "raw syscall bypass: Syscall"},
		{name: "darwin_sys_execve", goos: "darwin", extraImports: `"syscall"`, body: `syscall.Syscall(syscall.SYS_EXECVE, 0, 0, 0)`, wantViolation: "raw syscall bypass: Syscall"},
		{name: "darwin_syscall9", goos: "darwin", extraImports: `"syscall"`, body: numberedSyscallCall("Syscall9", 9, false), wantViolation: "raw syscall bypass: Syscall9"},
		{name: "linux_numeric_execve_trap", goos: "linux", extraImports: `"syscall"`, body: `syscall.Syscall(59, 0, 0, 0)`, wantViolation: "raw syscall bypass: Syscall"},
		{name: "linux_raw_syscall", goos: "linux", extraImports: `"syscall"`, body: `syscall.RawSyscall(syscall.SYS_EXECVE, 0, 0, 0)`, wantViolation: "raw syscall bypass: RawSyscall"},
		{name: "linux_raw_syscall_method_value", goos: "linux", extraImports: `"syscall"`, body: `f := syscall.RawSyscall; _ = f`, wantViolation: "raw syscall method value bypass: RawSyscall"},
		{name: "linux_raw_syscall6", goos: "linux", extraImports: `"syscall"`, body: `syscall.RawSyscall6(syscall.SYS_EXECVE, 0, 0, 0, 0, 0, 0)`, wantViolation: "raw syscall bypass: RawSyscall6"},
		{name: "linux_syscall6", goos: "linux", extraImports: `"syscall"`, body: numberedSyscallCall("Syscall6", 6, false), wantViolation: "raw syscall bypass: Syscall6"},
		{name: "linux_raw_fcntl_denied", goos: "linux", extraImports: `"syscall"`, body: `syscall.RawSyscall(syscall.SYS_FCNTL, 0, uintptr(syscall.F_GETFL), 0)`, wantViolation: "raw syscall bypass: RawSyscall"},
		{name: "linux_syscall6_fcntl_denied", goos: "linux", extraImports: `"syscall"`, body: `syscall.Syscall6(syscall.SYS_FCNTL, 0, uintptr(syscall.F_GETFL), 0, 0, 0, 0)`, wantViolation: "raw syscall bypass: Syscall6"},
		{name: "linux_local_fcntl_const_denied", goos: "linux", extraImports: `"syscall"`, body: `const trap = syscall.SYS_FCNTL; syscall.Syscall(trap, 0, uintptr(syscall.F_GETFL), 0)`, wantViolation: "raw syscall bypass: Syscall"},
		{name: "linux_fcntl_dupfd_denied", goos: "linux", extraImports: `"syscall"`, body: `syscall.Syscall(syscall.SYS_FCNTL, 0, uintptr(syscall.F_DUPFD), 0)`, wantViolation: "raw syscall bypass: Syscall"},
		{name: "linux_syscall_method_value", goos: "linux", extraImports: `"syscall"`, body: `f := syscall.Syscall; _ = f`, wantViolation: "raw syscall method value bypass: Syscall"},
		{name: "linux_numeric_fcntl_trap", goos: "linux", extraImports: `"syscall"`, body: `syscall.Syscall(4, 0, uintptr(syscall.F_GETFL), 0)`, wantViolation: "raw syscall bypass: Syscall"},
		{name: "linux_fcntl_getfl_safe", goos: "linux", extraImports: `"syscall"`, body: `_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, 0, uintptr(syscall.F_GETFL), 0); _ = errno`},
		{name: "linux_fcntl_setfl_safe", goos: "linux", extraImports: `"syscall"`, body: `_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, 0, uintptr(syscall.F_SETFL), 0); _ = errno`},
		{name: "darwin_fcntl_getfl_safe", goos: "darwin", extraImports: `"syscall"`, body: `_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, 0, uintptr(syscall.F_GETFL), 0); _ = errno`},
		{name: "ordinary_call_and_method_values", goos: runtime.GOOS, extraDecl: "type ordinaryCaller struct{}\nfunc (ordinaryCaller) Call() {}\nfunc (ordinaryCaller) Syscall() {}", body: `var caller ordinaryCaller; caller.Call(); call := caller.Call; _ = call; caller.Syscall(); raw := caller.Syscall; _ = raw`},
		{name: "windows_shell_execute", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `windows.ShellExecute(0, nil, nil, nil, nil, 1)`, wantViolation: "native process-start bypass: ShellExecute"},
		{name: "windows_shell_execute_method_value", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, body: `f := windows.ShellExecute; _ = f`, wantViolation: "native method value bypass: ShellExecute"},
		{name: "interface_exec", goos: runtime.GOOS, extraDecl: `type nativeExecInterface interface { Exec(string, []string, []string) error }`, body: `var launcher nativeExecInterface; launcher.Exec("", nil, nil)`, wantViolation: "native process-start bypass: Exec"},
		{name: "interface_exec_method_value", goos: runtime.GOOS, extraDecl: `type nativeExecInterface interface { Exec(string, []string, []string) error }`, body: `var launcher nativeExecInterface; f := launcher.Exec; _ = f`, wantViolation: "native method value bypass: Exec"},
		{name: "promoted_interface_exec_start", goos: runtime.GOOS, extraDecl: `type execStartInterface interface { Start() error }
		type execStartHolder struct{ execStartInterface }`, body: `holder := execStartHolder{execStartInterface: exec.Command("unrestricted")}; holder.Start()`, wantViolation: "bare exec convenience start bypass: Start"},
		{name: "promoted_interface_exec_start_method_value", goos: runtime.GOOS, extraDecl: `type execStartInterface interface { Start() error }
		type execStartHolder struct{ execStartInterface }`, body: `holder := execStartHolder{execStartInterface: exec.Command("unrestricted")}; f := holder.Start; _ = f`, wantViolation: "exec method value bypass: Start"},
		{name: "promoted_interface_exec_start_method_expression", goos: runtime.GOOS, extraDecl: `type execStartInterface interface { Start() error }
		type execStartHolder struct{ execStartInterface }`, body: `f := execStartHolder.Start; _ = f`, wantViolation: "exec method value bypass: Start"},
		{name: "windows_promoted_interface_lazy_proc_call", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, extraDecl: `type nativeCallInterface interface { Call(...uintptr) (uintptr, uintptr, error) }
		type nativeCallHolder struct{ nativeCallInterface }`, body: `holder := nativeCallHolder{nativeCallInterface: windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateProcessW")}; holder.Call()`, wantViolation: "native unknown.Call bypass"},
		{name: "windows_promoted_interface_proc_call_method_value", goos: "windows", extraImports: `"golang.org/x/sys/windows"`, extraDecl: `type nativeCallInterface interface { Call(...uintptr) (uintptr, uintptr, error) }
		type nativeCallHolder struct{ nativeCallInterface }`, body: `holder := nativeCallHolder{nativeCallInterface: new(windows.Proc)}; f := holder.Call; _ = f`, wantViolation: "native unknown.Call method value bypass"},
		{name: "windows_promoted_interface_proc_call_method_expression", goos: "windows", extraDecl: `type nativeCallInterface interface { Call(...uintptr) (uintptr, uintptr, error) }
		type nativeCallHolder struct{ nativeCallInterface }`, body: `f := nativeCallHolder.Call; _ = f`, wantViolation: "native unknown.Call method value bypass"},
		{name: "windows_promoted_interface_syscall_proc_call", goos: "windows", extraImports: `"syscall"`, extraDecl: `type nativeCallInterface interface { Call(...uintptr) (uintptr, uintptr, error) }
		type nativeCallHolder struct{ nativeCallInterface }`, body: `holder := nativeCallHolder{nativeCallInterface: new(syscall.Proc)}; holder.Call()`, wantViolation: "native unknown.Call bypass"},
		{name: "ordinary_package_call_and_method_value", goos: runtime.GOOS, extraImports: `"github.com/goalos/goalos/internal/execsafe/testdata/safecall"`, body: `safecall.Call(); f := safecall.Call; _ = f`},
		{name: "ordinary_package_exec_named_functions", goos: runtime.GOOS, extraImports: `"github.com/goalos/goalos/internal/execsafe/testdata/safecall"`, body: `safecall.Start(); safecall.Run(); safecall.Output(); safecall.CombinedOutput(); start := safecall.Start; run := safecall.Run; output := safecall.Output; combined := safecall.CombinedOutput; _, _, _, _ = start, run, output, combined`},
		{name: "ordinary_embedded_call_and_method_expressions", goos: runtime.GOOS, extraDecl: `type ordinaryEmbeddedCaller struct{}
		func (ordinaryEmbeddedCaller) Call() {}
		type ordinaryEmbeddedHolder struct{ ordinaryEmbeddedCaller }`, body: `var holder ordinaryEmbeddedHolder; holder.Call(); f := holder.Call; _ = f; g := ordinaryEmbeddedHolder.Call; _ = g`},
	}
	exportsByGOOS := map[string]map[string]string{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exports := exportsByGOOS[tc.goos]
			if exports == nil {
				exports = loadStartFixtureExportsForGOOS(t, tc.goos)
				exportsByGOOS[tc.goos] = exports
			}
			extraImports := ""
			if tc.extraImports != "" {
				extraImports = tc.extraImports + "\n"
			}
			src := "package fixture\nimport (\n\"os/exec\"\n\"github.com/goalos/goalos/internal/execsafe\"\n" + extraImports + ")\n" +
				tc.extraDecl + "\nfunc spawnWorkerProcess() { var cmd *exec.Cmd; if err := execsafe.Start(cmd); err != nil { return }; " + tc.body + " }\n"
			fset, file, info := typeCheckStartFixturePackageForGOOS(t, tc.goos, exports,
				startFixtureSource{name: "fixture.go", src: src})
			anchors, violations := inspectStartNodeWithTypes(fset, file, "execsafe", file, info)
			assertExactScanResult(t, anchors, violations, 1, tc.wantViolation)
		})
	}
}
