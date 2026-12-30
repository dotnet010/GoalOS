// Package test_pyramid 实现 GoalOS Test Pyramid（金字塔第1层~第6层）分层登记、车道隔离机检与
// S-266 专项特征化结果分类/日志核验。
//
// 双轴模型（不混淆验证层级与执行车道）：
//   - layer（验证层级，R-1114 命名纪律——金字塔第 N 层）：unit/contract/integration/e2e/benchmark/release。
//   - lane（执行车道）：routine（默认单测/契约/集成常规车道）/ platform（OS 平台原型与 platformtest 平台特测车道）/
//     specialized（需管理员/建删本地账户/跨账户登录/外部环境等敏感面专项车道）。
//
// 机检 fail-closed：未分类、幽灵（stale）、重复、畸形 YAML、layer/lane/goos 非法、文件名含非 ASCII 字母数字下划线字符、
// specialized 缺默认关闭的 env+t.Skip 门禁、specialized 门禁或测试名泄入例行 lane、例行 -skip 非由 --skip-regex 产出，
// 独立 s266_winlogon_specialized.yml 存在或恢复、windows-daily.yml 的 s266-characterization 手动 job 契约（精确
// workflow_dispatch job 级 if、只读权限、无步骤级 if/continue-on-error/hypothesis 步、GITHUB_SHA 精确核对）不符，均返回非零错误。
package test_pyramid

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	// RegistryRelPath 是 Test Pyramid 注册表相对仓库根的路径。
	RegistryRelPath = "scripts/test_pyramid_registry.yaml"
	// DefaultScope 是必须始终在登记范围内的目录（防止通过删 scope 绕过未分类检查）。
	DefaultScope = "prototype"
	// WindowsDailyWorkflowRel 是已在默认分支 main 上、承载例行 Windows 车道与手动 S-266 专项 job 的 workflow。
	WindowsDailyWorkflowRel = ".github/workflows/windows-daily.yml"
	// ForbiddenStandaloneSpecializedWorkflowRel 是已删除且禁止恢复的独立 S-266 workflow。
	// GitHub workflow_dispatch 只能触发默认分支上已有的 workflow 文件；独立新文件在合并前无法手动 dispatch。
	ForbiddenStandaloneSpecializedWorkflowRel = ".github/workflows/s266_winlogon_specialized.yml"
	// RoutineWindowsJobID 是 windows-daily.yml 例行 job ID（push/schedule/workflow_dispatch 均运行）。
	RoutineWindowsJobID = "windows-build-test"
	// ReleaseSmokeJobID 是 windows-daily.yml 内 ubuntu-latest 发布层安装冒烟 job ID。
	ReleaseSmokeJobID = "release-smoke-linux"
	// SpecializedJobID 是 windows-daily.yml 内唯一允许运行 S-266 专项的 job ID。
	SpecializedJobID = "s266-characterization"
	// SpecializedJobIf 是 s266-characterization job 唯一合法的 job 级触发条件表达式。
	SpecializedJobIf = "${{ github.event_name == 'workflow_dispatch' }}"

	LayerUnit        = "unit"
	LayerContract    = "contract"
	LayerIntegration = "integration"
	LayerE2E         = "e2e"
	LayerBenchmark   = "benchmark"
	LayerRelease     = "release"

	LaneRoutine     = "routine"
	LanePlatform    = "platform"
	LaneSpecialized = "specialized"
)

// Entry 是注册表中单条测试的精确分类记录。
type Entry struct {
	Name  string `yaml:"name"`
	File  string `yaml:"file"`
	Layer string `yaml:"layer"`
	Lane  string `yaml:"lane"`
	GOOS  string `yaml:"goos"`
}

// Registry 是 scripts/test_pyramid_registry.yaml 的严格结构。
type Registry struct {
	Version int      `yaml:"version"`
	Scope   []string `yaml:"scope"`
	Tests   []Entry  `yaml:"tests"`
}

// DiscoveredTest 是从源码 AST 发现的顶层 Go 测试函数。
type DiscoveredTest struct {
	Name      string
	File      string
	buildExpr constraint.Expr
	fn        *ast.FuncDecl
}

var (
	testNameRe   = regexp.MustCompile(`^Test[A-Za-z0-9_]+$`)
	fileBaseRe   = regexp.MustCompile(`^[A-Za-z0-9_]+\.go$`)
	canonicalNum = regexp.MustCompile(`^[0-9]{1,10}$`)
)

// LoadRegistry 严格解析注册表 YAML：拒绝未知字段、重复键、多文档与非法枚举/重复测试名。
func LoadRegistry(path string) (*Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read registry %s: %w", path, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var reg Registry
	if err := dec.Decode(&reg); err != nil {
		return nil, fmt.Errorf("registry YAML decode failed: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("registry must contain exactly one YAML document")
		}
		return nil, fmt.Errorf("registry trailing YAML document invalid: %w", err)
	}
	if err := validateRegistryFields(&reg); err != nil {
		return nil, err
	}
	return &reg, nil
}

func validLayer(layer string) bool {
	switch layer {
	case LayerUnit, LayerContract, LayerIntegration, LayerE2E, LayerBenchmark, LayerRelease:
		return true
	}
	return false
}

func validLane(lane string) bool {
	switch lane {
	case LaneRoutine, LanePlatform, LaneSpecialized:
		return true
	}
	return false
}

func validScopePath(scope string) bool {
	if scope == "" || !filepath.IsLocal(scope) {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(scope)))
	if clean != scope || clean == "." {
		return false
	}
	return true
}

func validateRegistryFields(reg *Registry) error {
	if reg.Version != 1 {
		return fmt.Errorf("registry version must be 1, got %d", reg.Version)
	}
	if len(reg.Scope) == 0 {
		return fmt.Errorf("registry scope must be non-empty")
	}
	seenScope := map[string]bool{}
	hasDefault := false
	for _, s := range reg.Scope {
		if !validScopePath(s) {
			return fmt.Errorf("invalid scope entry %q (clean relative directory expected)", s)
		}
		if seenScope[s] {
			return fmt.Errorf("duplicate scope entry %q", s)
		}
		seenScope[s] = true
		if s == DefaultScope {
			hasDefault = true
		}
	}
	if !hasDefault {
		return fmt.Errorf("registry scope must include %q (cannot drop default scope to bypass classification)", DefaultScope)
	}
	if len(reg.Tests) == 0 {
		return fmt.Errorf("registry tests list must be non-empty")
	}
	seenName := map[string]bool{}
	for i, e := range reg.Tests {
		if !testNameRe.MatchString(e.Name) {
			return fmt.Errorf("entry #%d has invalid exact test name %q", i, e.Name)
		}
		if seenName[e.Name] {
			return fmt.Errorf("duplicate registry test name %s", e.Name)
		}
		seenName[e.Name] = true
		if !validEntryFile(e.File, reg.Scope) {
			return fmt.Errorf("entry %s has invalid file %q (expected clean scope-relative path with ASCII letters/digits/underscore filename)", e.Name, e.File)
		}
		if !validLayer(e.Layer) {
			return fmt.Errorf("entry %s has invalid layer %q", e.Name, e.Layer)
		}
		if !validLane(e.Lane) {
			return fmt.Errorf("entry %s has invalid lane %q", e.Name, e.Lane)
		}
		switch e.GOOS {
		case "windows", "linux", "darwin", "any":
		default:
			return fmt.Errorf("entry %s has invalid goos %q", e.Name, e.GOOS)
		}
		if e.Lane == LaneSpecialized && e.Layer != LayerIntegration && e.Layer != LayerE2E {
			return fmt.Errorf("specialized entry %s has incompatible layer %q (unit tests must not create accounts/need admin)", e.Name, e.Layer)
		}
		if e.Lane == LaneRoutine && e.Layer != LayerUnit && e.Layer != LayerContract && e.Layer != LayerIntegration {
			return fmt.Errorf("routine entry %s has incompatible layer %q", e.Name, e.Layer)
		}
	}
	return nil
}

func validEntryFile(file string, scopes []string) bool {
	if file == "" || strings.Contains(file, "\\") {
		return false
	}
	if !filepath.IsLocal(filepath.FromSlash(file)) {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(file)))
	if clean != file || !strings.HasSuffix(file, "_test.go") {
		return false
	}
	base := file[strings.LastIndex(file, "/")+1:]
	if !fileBaseRe.MatchString(base) {
		return false
	}
	inScope := false
	for _, s := range scopes {
		if strings.HasPrefix(file, s+"/") {
			inScope = true
			break
		}
	}
	return inScope
}

func isTestFuncName(name string) bool {
	if !strings.HasPrefix(name, "Test") || len(name) <= 4 {
		return false
	}
	r, size := utf8.DecodeRuneInString(name[4:])
	return size > 0 && !unicode.IsLower(r)
}

func isTestingTType(expr ast.Expr, aliases []string) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "T" {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	for _, alias := range aliases {
		if pkgIdent.Name == alias {
			return true
		}
	}
	return false
}

func hasTestingTParam(fn *ast.FuncDecl, aliases []string) bool {
	if fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
		return false
	}
	field := fn.Type.Params.List[0]
	if len(field.Names) > 1 {
		return false
	}
	if !isTestingTType(field.Type, aliases) {
		return false
	}
	return fn.Type.Results == nil || len(fn.Type.Results.List) == 0
}

// DiscoverTests 用 go/parser AST 扫描 scope 目录下所有顶层测试函数（排除 TestMain/Benchmark/方法/小写后缀函数）。
// 每个 *_test.go 必须声明 //go:build 约束，否则 fail-closed。
func DiscoverTests(rootDir string, scopes []string) ([]DiscoveredTest, error) {
	var files []string
	seenFile := map[string]bool{}
	for _, scope := range scopes {
		scopeAbs := filepath.Join(rootDir, filepath.FromSlash(scope))
		err := filepath.WalkDir(scopeAbs, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if p != scopeAbs {
					name := d.Name()
					if name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
						return filepath.SkipDir
					}
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return nil
			}
			if !seenFile[p] {
				seenFile[p] = true
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk scope %s: %w", scope, err)
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("zero *_test.go files found in scopes %v (fail-closed)", scopes)
	}

	var out []DiscoveredTest
	for _, abs := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, abs, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", abs, err)
		}
		var buildExpr constraint.Expr
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if c.Pos() > f.Package {
					continue
				}
				if strings.HasPrefix(c.Text, "//go:build") {
					e, perr := constraint.Parse(c.Text)
					if perr != nil {
						return nil, fmt.Errorf("invalid //go:build in %s: %w", abs, perr)
					}
					buildExpr = e
				}
			}
		}
		if buildExpr == nil {
			rel, relErr := filepath.Rel(rootDir, abs)
			if relErr != nil {
				return nil, fmt.Errorf("relative path for %s: %w", abs, relErr)
			}
			return nil, fmt.Errorf("test file %s missing //go:build constraint (fail-closed in pyramid scope)", filepath.ToSlash(rel))
		}

		var aliases []string
		for _, imp := range f.Imports {
			p, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil || p != "testing" {
				continue
			}
			if imp.Name != nil {
				if imp.Name.Name != "_" && imp.Name.Name != "." {
					aliases = append(aliases, imp.Name.Name)
				}
			} else {
				aliases = append(aliases, "testing")
			}
		}

		rel, err := filepath.Rel(rootDir, abs)
		if err != nil {
			return nil, fmt.Errorf("relative path for %s: %w", abs, err)
		}
		relSlash := filepath.ToSlash(rel)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil {
				continue
			}
			if !isTestFuncName(fn.Name.Name) || !hasTestingTParam(fn, aliases) {
				continue
			}
			out = append(out, DiscoveredTest{
				Name:      fn.Name.Name,
				File:      relSlash,
				buildExpr: buildExpr,
				fn:        fn,
			})
		}
	}
	return out, nil
}

func evalPrototypeGOOS(expr constraint.Expr, goos string) bool {
	return expr.Eval(func(tag string) bool {
		switch tag {
		case "prototype", "amd64":
			return true
		case "windows", "linux", "darwin":
			return tag == goos
		default:
			return false
		}
	})
}

func entryGOOSMatches(entryGOOS string, expr constraint.Expr) bool {
	switch entryGOOS {
	case "windows":
		return evalPrototypeGOOS(expr, "windows") && !evalPrototypeGOOS(expr, "linux") && !evalPrototypeGOOS(expr, "darwin")
	case "linux":
		return evalPrototypeGOOS(expr, "linux") && !evalPrototypeGOOS(expr, "windows") && !evalPrototypeGOOS(expr, "darwin")
	case "darwin":
		return evalPrototypeGOOS(expr, "darwin") && !evalPrototypeGOOS(expr, "windows") && !evalPrototypeGOOS(expr, "linux")
	case "any":
		return evalPrototypeGOOS(expr, "windows") && evalPrototypeGOOS(expr, "linux") && evalPrototypeGOOS(expr, "darwin")
	default:
		return false
	}
}

func goosApplies(entryGOOS, target string) bool {
	return entryGOOS == "any" || entryGOOS == target
}

// hasEnvSkipGate 检查函数体存在 `if ... os.Getenv(...) ... { t.Skip/t.Skipf(...) }` 形态默认关闭门禁。
func hasEnvSkipGate(fn *ast.FuncDecl) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		ifs, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		if !condCallsGetenv(ifs.Cond) {
			return true
		}
		if blockCallsSkip(ifs.Body) {
			found = true
			return false
		}
		return true
	})
	return found
}

func condCallsGetenv(cond ast.Expr) bool {
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "Getenv" {
			found = true
			return false
		}
		return true
	})
	return found
}

func blockCallsSkip(body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if ok && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf") {
			found = true
			return false
		}
		return true
	})
	return found
}

// Validate 校验注册表字段、与 scope 内 AST 发现测试的精确集合/文件/build-tag 对应关系及 specialized 门禁。
func Validate(rootDir string, reg *Registry) error {
	if reg == nil {
		return fmt.Errorf("nil registry")
	}
	if err := validateRegistryFields(reg); err != nil {
		return err
	}
	for _, scope := range reg.Scope {
		st, err := os.Stat(filepath.Join(rootDir, filepath.FromSlash(scope)))
		if err != nil || !st.IsDir() {
			return fmt.Errorf("scope directory %s does not exist or is not a directory", scope)
		}
	}

	disc, err := DiscoverTests(rootDir, reg.Scope)
	if err != nil {
		return err
	}
	if len(disc) == 0 {
		return fmt.Errorf("zero tests discovered in scope (fail-closed)")
	}
	byName := make(map[string]DiscoveredTest, len(disc))
	for _, d := range disc {
		if prev, dup := byName[d.Name]; dup {
			return fmt.Errorf("duplicate test function %s discovered in %s and %s", d.Name, prev.File, d.File)
		}
		byName[d.Name] = d
	}

	regByName := make(map[string]Entry, len(reg.Tests))
	for _, e := range reg.Tests {
		d, ok := byName[e.Name]
		if !ok {
			return fmt.Errorf("stale registry entry %s: no matching test function in scope (registry file=%s)", e.Name, e.File)
		}
		if d.File != e.File {
			return fmt.Errorf("registry file mismatch for %s: registry says %s, code declares in %s", e.Name, e.File, d.File)
		}
		if !entryGOOSMatches(e.GOOS, d.buildExpr) {
			return fmt.Errorf("registry goos %q for %s does not match file build constraint in %s", e.GOOS, e.Name, d.File)
		}
		if e.Lane == LaneSpecialized && !hasEnvSkipGate(d.fn) {
			return fmt.Errorf("specialized test %s missing default-off env skip gate (os.Getenv condition + t.Skip) — refusing unsafe lane", e.Name)
		}
		regByName[e.Name] = e
	}
	for _, d := range disc {
		if _, ok := regByName[d.Name]; !ok {
			return fmt.Errorf("unclassified prototype test %s in %s: add exact name/file/layer/lane/goos to %s", d.Name, d.File, RegistryRelPath)
		}
	}
	return nil
}

// SpecializedSkipRegex 生成 go test -skip 使用的精确锚定正则（仅含适用该 goos 的 registered specialized 测试名）。
// 当集合为空时返回 `^$`（不匹配任何非空测试名——严禁返回空字符串导致全跳过）。
func SpecializedSkipRegex(reg *Registry, goos string) (string, error) {
	if reg == nil {
		return "", fmt.Errorf("nil registry")
	}
	if err := validateRegistryFields(reg); err != nil {
		return "", err
	}
	var names []string
	for _, e := range reg.Tests {
		if e.Lane == LaneSpecialized && goosApplies(e.GOOS, goos) {
			names = append(names, e.Name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "^$", nil
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = regexp.QuoteMeta(n)
	}
	return "^(?:" + strings.Join(quoted, "|") + ")$", nil
}

// ExpectedRoutineTests 返回该 goos 下预期在例行 prototype 车道执行的测试名集合（全部非 specialized 条目）。
func ExpectedRoutineTests(reg *Registry, goos string) ([]string, error) {
	if reg == nil {
		return nil, fmt.Errorf("nil registry")
	}
	if err := validateRegistryFields(reg); err != nil {
		return nil, err
	}
	var names []string
	for _, e := range reg.Tests {
		if e.Lane != LaneSpecialized && goosApplies(e.GOOS, goos) {
			names = append(names, e.Name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("expected routine test set is empty for goos=%s (fail-closed)", goos)
	}
	return names, nil
}
