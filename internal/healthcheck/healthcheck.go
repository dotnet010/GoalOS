// Package healthcheck — 启动自检（v0.1.1 Jobs 主导）。
// 启动时暴露所有配置/插件/连接问题，用户友好报告，不等到执行时才报错。
package healthcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/goalos/goalos/internal/config"
	"github.com/goalos/goalos/internal/pluginrunner"
)

// Result 是单项检查结果。
type Result struct {
	Name       string       // 检查项名称
	Passed     bool         // 是否通过
	Message    string       // 结果描述
	Suggestion string       // 用户可操作的修复建议。仅失败时有值
	CanAutoFix bool         // 系统是否能自动修复（v0.1.1）
	AutoFix    func() error // 自动修复函数。CanAutoFix=true 时调用
}

// RunAll 执行全部启动自检。返回所有结果（含通过和失败）。
func RunAll(cfg *config.Config, pluginsDir string) []Result {
	var results []Result

	results = append(results, checkPort(cfg.Daemon.Port))
	results = append(results, checkLLMConfig(cfg))
	results = append(results, checkLLMConnectivity(cfg))
	results = append(results, checkPluginDir(pluginsDir))
	results = append(results, checkPluginSignatures(pluginsDir)...)
	results = append(results, checkDiskSpace())

	return results
}

// HasErrors 是否有任何检查未通过。
func HasErrors(results []Result) bool {
	for _, r := range results {
		if !r.Passed {
			return true
		}
	}
	return false
}

// Report 生成用户友好的检查报告。
func Report(results []Result) string {
	var b strings.Builder
	b.WriteString("\n══════════════════════════════════════\n")
	b.WriteString("  GoalOS 启动自检\n")
	b.WriteString("══════════════════════════════════════\n\n")

	passed := 0
	failed := 0
	for _, r := range results {
		if r.Passed {
			marker := "✅"
			if r.CanAutoFix {
				marker = "🔧"
			}
			b.WriteString(fmt.Sprintf("  %s %s: %s\n", marker, r.Name, r.Message))
			passed++
		} else {
			b.WriteString(fmt.Sprintf("  ❌ %s: %s\n", r.Name, r.Message))
			if r.Suggestion != "" {
				b.WriteString(fmt.Sprintf("     💡 修复: %s\n", r.Suggestion))
			}
			failed++
		}
	}
	b.WriteString(fmt.Sprintf("\n  %d 通过, %d 失败\n", passed, failed))
	b.WriteString("══════════════════════════════════════\n")
	return b.String()
}

func checkPort(port int) Result {
	if port < 1 || port > 65535 {
		return Result{Name: "端口检查", Passed: false,
			Message:    fmt.Sprintf("端口 %d 不在有效范围 (1-65535)", port),
			Suggestion: "修改 daemon.yaml 中 daemon.port 为有效值，如 18920"}
	}
	return Result{Name: "端口检查", Passed: true,
		Message: fmt.Sprintf("端口 %d 有效", port)}
}

func checkLLMConfig(cfg *config.Config) Result {
	var issues []string
	if cfg.LLM.Model == "" {
		issues = append(issues, "model 未设置")
	}
	if cfg.LLM.APIKey == "" && cfg.LLM.APIKeyEnv == "" {
		issues = append(issues, "api_key 未设置")
	}
	if len(issues) > 0 {
		return Result{Name: "LLM 配置", Passed: false,
			Message:    strings.Join(issues, "; "),
			Suggestion: "编辑 ~/.goalos/config/daemon.yaml，填写 llm.model 和 llm.api_key"}
	}
	return Result{Name: "LLM 配置", Passed: true,
		Message: fmt.Sprintf("模型 %s 已配置", cfg.LLM.Model)}
}

func checkLLMConnectivity(cfg *config.Config) Result {
	if cfg.LLM.BaseURL == "" || cfg.LLM.Model == "" {
		return Result{Name: "LLM 连通性", Passed: true,
			Message: "跳过（未配置完整）"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, cfg.LLM.BaseURL, nil)
	if err != nil {
		return Result{Name: "LLM 连通性", Passed: false,
			Message:    fmt.Sprintf("无法创建请求: %v", err),
			Suggestion: "检查 LLM BaseURL 格式是否正确"}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Name: "LLM 连通性", Passed: false,
			Message:    fmt.Sprintf("无法连接 %s: %v", cfg.LLM.BaseURL, err),
			Suggestion: "检查网络连接和 LLM BaseURL 是否正确"}
	}
	resp.Body.Close()
	return Result{Name: "LLM 连通性", Passed: true,
		Message: fmt.Sprintf("端点 %s 可达", cfg.LLM.BaseURL)}
}

func isPluginTypeName(name string) bool {
	switch name {
	case "capability", "agent", "channel":
		return true
	default:
		return false
	}
}

// candidatePluginDirs 枚举 pluginsDir 下的候选插件目录。
// 兼容两种入参布局：plugins 根目录（含 capability/agent/channel 类型子目录）与
// cmd/goalos/main.go 传入的类型目录（~/.goalos/plugins/capability）。
// 候选插件子目录即使没有 plugin.json 也计入候选，由后续检查给出具体失败原因（fail-closed，不静默跳过）。
func candidatePluginDirs(pluginsDir string) ([]string, error) {
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var dirs []string
	add := func(p string) {
		c := filepath.Clean(p)
		if !seen[c] {
			seen[c] = true
			dirs = append(dirs, c)
		}
	}
	var typeReadErrs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if isPluginTypeName(e.Name()) {
			tdir := filepath.Join(pluginsDir, e.Name())
			subs, serr := os.ReadDir(tdir)
			if serr != nil {
				typeReadErrs = append(typeReadErrs, fmt.Sprintf("%s: %v", tdir, serr))
				continue
			}
			for _, se := range subs {
				if se.IsDir() {
					add(filepath.Join(tdir, se.Name()))
				}
			}
			continue
		}
		add(filepath.Join(pluginsDir, e.Name()))
	}
	sort.Strings(dirs)
	if len(typeReadErrs) > 0 {
		return dirs, fmt.Errorf("type directory read failure: %s", strings.Join(typeReadErrs, "; "))
	}
	return dirs, nil
}

func checkPluginDir(dir string) Result {
	candidates, err := candidatePluginDirs(dir)
	if err != nil && len(candidates) == 0 {
		return Result{Name: "插件目录", Passed: false,
			Message:    fmt.Sprintf("无法读取 %s: %v", dir, err),
			Suggestion: "确保 ~/.goalos/plugins/ 目录存在且可读"}
	}
	if len(candidates) == 0 {
		return Result{Name: "插件目录", Passed: false,
			Message:    fmt.Sprintf("%s 中未发现插件 (0 plugin directories found, zero valid plugins)", dir),
			Suggestion: "将插件安装到 ~/.goalos/plugins/capability/<plugin>/ 目录（含 plugin.json 与二进制）"}
	}
	if err != nil {
		return Result{Name: "插件目录", Passed: false,
			Message:    fmt.Sprintf("插件目录 %s 读取不完整: %v", dir, err),
			Suggestion: "检查 ~/.goalos/plugins/ 下类型子目录权限"}
	}
	return Result{Name: "插件目录", Passed: true,
		Message: fmt.Sprintf("发现 %d 个插件目录", len(candidates))}
}

func checkDiskSpace() Result {
	home, err := os.UserHomeDir()
	if err != nil {
		return Result{Name: "磁盘空间", Passed: true,
			Message: "跳过（无法获取 home 目录）"}
	}
	// R-867 go-vet: cross-platform disk space check (no syscall.Statfs)
	// Simplified: check if .goalos directory is writable
	testFile := filepath.Join(home, ".goalos", ".disk-test")
	if err := os.WriteFile(testFile, []byte("ok"), 0600); err != nil {
		return Result{Name: "磁盘空间", Passed: false,
			Message: fmt.Sprintf("❌ 磁盘不可写: %v", err)}
	}
	os.Remove(testFile)
	return Result{Name: "磁盘空间", Passed: true,
		Message: "✅ 磁盘可写"}
}

// checkPluginSignatures 检查所有插件 manifest、二进制存在性与签名有效性（只读，绝不改写 plugin.json）。
// 任一插件 manifest 读取/解析失败、缺必填字段、二进制缺失/非普通文件/非 local、签名不匹配，或零有效插件，
// 均返回 Passed=false 的具体原因且 CanAutoFix=false。二进制路径与签名规则与 pluginrunner 共用。
func checkPluginSignatures(pluginsDir string) []Result {
	candidates, scanErr := candidatePluginDirs(pluginsDir)
	var results []Result
	if scanErr != nil {
		results = append(results, Result{
			Name:       "插件签名 (目录扫描)",
			Passed:     false,
			Message:    fmt.Sprintf("manifest read failed: 插件目录扫描失败: %v", scanErr),
			Suggestion: "检查 ~/.goalos/plugins/ 目录结构与权限",
			CanAutoFix: false,
		})
	}

	validCount := 0
	for _, pluginDir := range candidates {
		dirLabel := filepath.Base(pluginDir)
		manifestPath := filepath.Join(pluginDir, "plugin.json")
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			results = append(results, Result{
				Name:       fmt.Sprintf("插件签名 (%s)", dirLabel),
				Passed:     false,
				Message:    fmt.Sprintf("manifest read failed: 读取 %s 失败: %v", manifestPath, err),
				Suggestion: "确保插件目录包含可读 plugin.json（重新安装完整发布包）",
				CanAutoFix: false,
			})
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
			results = append(results, Result{
				Name:       fmt.Sprintf("插件签名 (%s)", dirLabel),
				Passed:     false,
				Message:    fmt.Sprintf("manifest parse failed: plugin.json 解析失败 (%s): %v", manifestPath, err),
				Suggestion: "修复或重新安装损坏的 plugin.json（healthcheck 不会自动改写）",
				CanAutoFix: false,
			})
			continue
		}
		name := m.Name
		if name == "" {
			name = dirLabel
		}
		var missing []string
		if m.Name == "" {
			missing = append(missing, "name")
		}
		if m.Type == "" {
			missing = append(missing, "type")
		}
		if m.Binary == "" {
			missing = append(missing, "binary")
		}
		if m.Signature == "" {
			missing = append(missing, "signature")
		}
		if len(missing) > 0 {
			results = append(results, Result{
				Name:       fmt.Sprintf("插件签名 (%s)", name),
				Passed:     false,
				Message:    fmt.Sprintf("manifest missing field: plugin.json 缺少必填字段: %s", strings.Join(missing, ", ")),
				Suggestion: "使用完整插件 plugin.json（含 name/type/binary/signature）",
				CanAutoFix: false,
			})
			continue
		}

		binaryPath, berr := pluginrunner.ResolveBinary(pluginDir, m.Binary)
		if berr != nil {
			msg := fmt.Sprintf("binary invalid: 插件 %s 二进制路径无效 (%s): %v", name, m.Binary, berr)
			if strings.Contains(berr.Error(), "binary not found") || os.IsNotExist(berr) {
				msg = fmt.Sprintf("binary not found: 插件 %s 缺少二进制文件 %s（解析于 %s，err=%v）", name, m.Binary, pluginDir, berr)
			}
			results = append(results, Result{
				Name:       fmt.Sprintf("插件签名 (%s)", name),
				Passed:     false,
				Message:    msg,
				Suggestion: "重新安装匹配当前平台的发布包（Windows 需 .exe 插件二进制）",
				CanAutoFix: false,
			})
			continue
		}
		if err := pluginrunner.VerifySignature(binaryPath, m.Signature, m.PublicKey); err != nil {
			results = append(results, Result{
				Name:       fmt.Sprintf("插件签名 (%s)", name),
				Passed:     false,
				Message:    fmt.Sprintf("signature mismatch: 插件 %s 签名不匹配 (%s): %v — 未改写 plugin.json", name, m.Binary, err),
				Suggestion: "重新安装与 plugin.json 匹配的插件包；切勿用篡改或签名不一致的二进制",
				CanAutoFix: false,
			})
			continue
		}

		validCount++
		results = append(results, Result{
			Name:       fmt.Sprintf("插件签名 (%s)", name),
			Passed:     true,
			Message:    fmt.Sprintf("插件签名有效 (%s)", filepath.Base(binaryPath)),
			CanAutoFix: false,
		})
	}

	if validCount == 0 {
		results = append(results, Result{
			Name:       "插件签名 (汇总)",
			Passed:     false,
			Message:    fmt.Sprintf("zero valid plugins: 零有效插件（候选 %d 个均未通过校验），拒绝启动", len(candidates)),
			Suggestion: "修复上述插件缺失/签名问题，确保至少 1 个插件（发布包为 2 个）有效后再启动",
			CanAutoFix: false,
		})
	}
	return results
}
