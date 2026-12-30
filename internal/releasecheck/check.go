// Package releasecheck — L6 发布就绪测试（v0.1.1 复盘新增）。
// 发布前强制执行。任一项不通过 = 禁止发布。
//
// 设计依据：R-010, R-011, R-012, R-013。
package releasecheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/goalos/goalos/internal/pluginrunner"
)

// CheckResult 是单次检查的结果。
type CheckResult struct {
	Name   string
	Passed bool
	Detail string
}

// RunAll 执行全部 5 项发布就绪检查。任一失败返回 error。
func RunAll(repoRoot, pluginsDir string) ([]CheckResult, error) {
	var results []CheckResult

	results = append(results, checkSecrets(repoRoot))
	results = append(results, checkTestConfigNotInGit(repoRoot))
	results = append(results, checkPluginSignatures(pluginsDir))
	results = append(results, checkConfigSchema(repoRoot))
	results = append(results, checkArchitectureContracts(repoRoot))

	for _, r := range results {
		if !r.Passed {
			return results, fmt.Errorf("release check FAILED: %s — %s", r.Name, r.Detail)
		}
	}
	return results, nil
}

// checkSecrets 敏感信息扫描。
// v0.3.0 fix（Windows 每日构建红出）: 原实现依赖 GNU grep——Windows runner 无
// GNU grep（exit status 2）。改纯 Go 递归扫描（跨平台行为一致，无外部依赖）。
func checkSecrets(repoRoot string) CheckResult {
	patterns := []string{
		`ghp_[A-Za-z0-9]{36}`,                           // GitHub PAT
		`sk-ant-[A-Za-z0-9_-]{32,}`,                     // Anthropic
		`sk-or-[A-Za-z0-9_-]{32,}`,                      // OpenRouter
		`sk-ws-[A-Za-z0-9_.-]{32,}`,                     // Alibaba Bailian
		`x-api-key\s*[:=]\s*["\x27]?[A-Za-z0-9_-]{20,}`, // generic API key header
	}
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		compiled = append(compiled, regexp.MustCompile(p))
	}

	var hits []string
	_ = filepath.Walk(repoRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // 不可读文件跳过——扫描是额外防线，不阻断
		}
		if info.IsDir() {
			name := info.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		switch ext {
		case ".go", ".yaml", ".yml", ".json":
		default:
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil || len(data) > 1<<20 { // 跳过超大文件（1MB——误报源）
			return nil
		}
		content := string(data)
		for _, re := range compiled {
			if loc := re.FindStringIndex(content); loc != nil {
				hits = append(hits, fmt.Sprintf("%s: %s", path, content[max(0, loc[0]-40):min(len(content), loc[1]+40)]))
				break
			}
		}
		return nil
	})
	if len(hits) > 0 {
		return CheckResult{Name: "secrets-scan", Passed: false,
			Detail: "检测到可能的密钥:\n" + strings.Join(hits, "\n")}
	}
	return CheckResult{Name: "secrets-scan", Passed: true, Detail: "无密钥泄漏"}
}

// checkTestConfigNotInGit 测试配置文件不应被 git 追踪。
func checkTestConfigNotInGit(repoRoot string) CheckResult {
	cmd := exec.Command("git", "ls-files")
	cmd.Dir = repoRoot
	// R-1629 落地修复：并发构建期（go test ./... 多包并行+buildvcs 烙印触发 git 状态探测）
	// 可选锁竞争导致 ls-files 间歇 exit 128——GIT_OPTIONAL_LOCKS=0 声明只读操作不取可选锁
	// （git 官方为并发只读场景设计）；stderr 并入错误详情（裸 exit code 不可诊断——本次定位实证）。
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		return CheckResult{Name: "test-config-git", Passed: false, Detail: fmt.Sprintf("git ls-files failed: %v (stderr: %s)", err, stderr)}
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "daemon.test.yaml") {
			return CheckResult{Name: "test-config-git", Passed: false,
				Detail: "daemon.test.yaml 被 git 追踪——应立即从追踪中移除"}
		}
	}
	return CheckResult{Name: "test-config-git", Passed: true, Detail: "测试配置文件已保护"}
}

// releaseCandidatePluginDirs 返回 pluginsDir 下预期的插件目录（类型子目录 + 非类型直接子目录），
// 用于检出「插件目录存在但 plugin.json 缺失」的静默漏检。
func releaseCandidatePluginDirs(pluginsDir string) []string {
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return nil
	}
	typeNames := map[string]bool{"capability": true, "agent": true, "channel": true}
	seen := map[string]bool{}
	var dirs []string
	add := func(p string) {
		c := filepath.Clean(p)
		if !seen[c] {
			seen[c] = true
			dirs = append(dirs, c)
		}
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if typeNames[e.Name()] {
			subs, err := os.ReadDir(filepath.Join(pluginsDir, e.Name()))
			if err != nil {
				continue
			}
			for _, se := range subs {
				if se.IsDir() {
					add(filepath.Join(pluginsDir, e.Name(), se.Name()))
				}
			}
			continue
		}
		add(filepath.Join(pluginsDir, e.Name()))
	}
	return dirs
}

// checkPluginSignatures 插件二进制签名与 plugin.json 一致（fail-closed）。
// 与 pluginrunner 共用 ResolveBinary（Windows .exe、不回落裸名诱饵、IsLocal、常规文件）和 VerifySignature
// （Ed25519 / SHA256）。任何 manifest 读取/解析/字段/二进制/签名问题或零 manifest 均为 Passed=false。
func checkPluginSignatures(pluginsDir string) CheckResult {
	var failures []string
	manifestSet := map[string]bool{}

	for _, dir := range releaseCandidatePluginDirs(pluginsDir) {
		manifestSet[filepath.Join(dir, "plugin.json")] = true
	}

	walkErr := filepath.WalkDir(pluginsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: walk error: %v", path, err))
			return nil
		}
		if d.IsDir() || d.Name() != "plugin.json" {
			return nil
		}
		manifestSet[path] = true
		return nil
	})
	if walkErr != nil {
		failures = append(failures, fmt.Sprintf("walk %s failed: %v", pluginsDir, walkErr))
	}

	manifestPaths := make([]string, 0, len(manifestSet))
	for p := range manifestSet {
		manifestPaths = append(manifestPaths, p)
	}
	sort.Strings(manifestPaths)

	if len(manifestPaths) == 0 {
		return CheckResult{Name: "plugin-signatures", Passed: false,
			Detail: fmt.Sprintf("no plugin.json manifests found under %s (zero-plugin release forbidden)", pluginsDir)}
	}

	checkedCount := 0
	for _, manifestPath := range manifestPaths {
		dir := filepath.Dir(manifestPath)
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: manifest read failed: %v", dir, err))
			continue
		}
		var m struct {
			Name      string `json:"name"`
			Type      string `json:"type"`
			Signature string `json:"signature"`
			PublicKey string `json:"public_key"`
			Binary    string `json:"binary"`
		}
		if err := json.Unmarshal(data, &m); err != nil {
			failures = append(failures, fmt.Sprintf("%s: manifest parse failed: %v", dir, err))
			continue
		}
		if m.Name == "" || m.Type == "" || m.Binary == "" || m.Signature == "" {
			failures = append(failures, fmt.Sprintf("%s: manifest missing field: name=%q type=%q binary=%q signature_empty=%t", dir, m.Name, m.Type, m.Binary, m.Signature == ""))
			continue
		}
		binaryPath, berr := pluginrunner.ResolveBinary(dir, m.Binary)
		if berr != nil {
			if errors.Is(berr, fs.ErrNotExist) || strings.Contains(berr.Error(), "binary not found") {
				failures = append(failures, fmt.Sprintf("%s: binary not found: %s (%v)", dir, m.Binary, berr))
			} else {
				failures = append(failures, fmt.Sprintf("%s: binary invalid (not local or not regular): %v", dir, berr))
			}
			continue
		}
		if verr := pluginrunner.VerifySignature(binaryPath, m.Signature, m.PublicKey); verr != nil {
			failures = append(failures, fmt.Sprintf("%s: signature mismatch: %v", filepath.Base(dir), verr))
			continue
		}
		checkedCount++
	}

	if checkedCount == 0 || len(failures) > 0 {
		if len(failures) == 0 {
			failures = append(failures, "zero valid plugin signatures verified")
		}
		return CheckResult{Name: "plugin-signatures", Passed: false,
			Detail: strings.Join(failures, "\n")}
	}
	return CheckResult{Name: "plugin-signatures", Passed: true, Detail: "所有插件签名一致"}
}

// checkConfigSchema 配置文件结构合法性。
func checkConfigSchema(repoRoot string) CheckResult {
	examplePath := filepath.Join(repoRoot, "daemon.yaml.example")
	data, err := os.ReadFile(examplePath)
	if err != nil {
		return CheckResult{Name: "config-schema", Passed: true,
			Detail: "daemon.yaml.example 不存在（跳过 Schema 检查）"}
	}
	content := string(data)
	checks := []struct{ key, desc string }{
		{"daemon:", "缺少 [daemon:] 配置块"},
		{"autonomy_level", "缺少 autonomy_level 字段"},
		{"llm:", "缺少 [llm:] 配置块"},
		{"model:", "缺少 model 字段"},
		{"api_key:", "缺少 api_key 字段"},
		{"persona:", "缺少 persona 字段"},
	}
	var missing []string
	for _, c := range checks {
		if !strings.Contains(content, c.key) {
			missing = append(missing, c.desc)
		}
	}
	if len(missing) > 0 {
		return CheckResult{Name: "config-schema", Passed: false,
			Detail: "配置模板缺失字段: " + strings.Join(missing, ", ")}
	}
	return CheckResult{Name: "config-schema", Passed: true, Detail: "配置模板结构完整"}
}

// checkArchitectureContracts 架构契约覆盖率。
func checkArchitectureContracts(repoRoot string) CheckResult {
	// 检查 PipelineRunner check() 是否为硬编码 stub
	prPath := filepath.Join(repoRoot, "internal/scheduler/pipelinerunner.go")
	data, err := os.ReadFile(prPath)
	if err != nil {
		return CheckResult{Name: "architecture-contracts", Passed: false,
			Detail: "无法读取 pipelinerunner.go"}
	}
	content := string(data)
	// 核心契约：check() 不应硬编码返回 CheckPASS
	if strings.Contains(content, "return CheckPASS") && !strings.Contains(content, "MultiLLMVerifier") {
		return CheckResult{Name: "architecture-contracts", Passed: false,
			Detail: "pipelinerunner.go check() 硬编码返回 CheckPASS，未集成 MultiLLMVerifier"}
	}
	// B16: 测试用例计数——≥115 测试函数
	testCount := countTestFunctions(repoRoot)
	if testCount < 115 {
		return CheckResult{Name: "architecture-contracts", Passed: false,
			Detail: fmt.Sprintf("测试用例不足：%d < 115（最低要求）", testCount)}
	}
	// B16: 契约测试文件计数——≥8
	contractCount := countContractTests(repoRoot)
	if contractCount < 8 {
		return CheckResult{Name: "architecture-contracts", Passed: false,
			Detail: fmt.Sprintf("契约测试文件不足：%d < 8（最低要求）", contractCount)}
	}
	return CheckResult{Name: "architecture-contracts", Passed: true,
		Detail: fmt.Sprintf("核心契约已实现 (%d tests, %d contract files)", testCount, contractCount)}
}

// countTestFunctions 统计所有 *_test.go 中的 Test 函数数量（B16）。
func countTestFunctions(repoRoot string) int {
	count := 0
	filepath.Walk(repoRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "func Test") {
				count++
			}
		}
		return nil
	})
	return count
}

// countContractTests 统计契约测试文件数量（B16）。
func countContractTests(repoRoot string) int {
	count := 0
	filepath.Walk(repoRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if strings.Contains(path, "_contract_test.go") {
			count++
		}
		return nil
	})
	return count
}
