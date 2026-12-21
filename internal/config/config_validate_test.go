// Config 校验链路契约测试（R-1060, 会议 #191 修正）。
// D-3/D-7/D-8 系统性修复：Validate() 曾是死代码——Load/Reload 均不调用；
// approval_timeout 负值穿透（AfterFunc(负值)→立即超时→审批全线秒拒）。
// 契约：三条加载路径（Load/LoadTest 经 Load/Reload）全部过 Validate，
// 非法配置在任何路径上都必须拒绝（AWS STS MaxSessionDuration 语义：请求时校验）。
package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goalos/goalos/internal/config"
)

// writeTempConfig 写临时 daemon.yaml，返回路径。
func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

const validBaseConfig = `llm:
  provider: anthropic
  model: claude-test
  base_url: https://api.example.com/v1
  tools: true
daemon:
  port: 18920
  autonomy_level: approve
`

// TestConfig_LoadValidates 启动路径必须过 Validate——非法 port 被 Load 拒绝。
// 注意：port: 0 会被 merge 语义（!= 0 = 未设置）吞为默认值，非显式非法；
// 用非零越界值 70000 才是用户显式非法输入。
func TestConfig_LoadValidates(t *testing.T) {
	path := writeTempConfig(t, `daemon:
  port: 70000
llm:
  provider: anthropic
  model: claude-test
  base_url: https://api.example.com/v1
  tools: true
`)
	_, err := config.Load(path)
	if err == nil {
		t.Fatal("Load 必须拒绝非法配置（port: 70000）——Validate() 曾是死代码（D-8）")
	}
}

// TestConfig_ReloadValidates 热重载路径必须过 Validate——非法值被 Reload 拒绝，
// 不得静默换入运行中 daemon（D-7）。
func TestConfig_ReloadValidates(t *testing.T) {
	path := writeTempConfig(t, validBaseConfig)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("valid config must load: %v", err)
	}

	bad := writeTempConfig(t, validBaseConfig+`
policy:
  approval_timeout: -5
`)
	if err := cfg.Reload(bad); err == nil {
		t.Fatal("Reload 必须拒绝非法配置（approval_timeout: -5）")
	}
}

// TestConfig_ValidateRejectsNonPositiveApprovalTimeout
// approval_timeout ≤ 0 必须拒绝——负值穿透 = AfterFunc 立即触发 = 审批不可用。
func TestConfig_ValidateRejectsNonPositiveApprovalTimeout(t *testing.T) {
	path := writeTempConfig(t, validBaseConfig+`
policy:
  approval_timeout: -5
`)
	if _, err := config.Load(path); err == nil {
		t.Fatal("approval_timeout: -5 必须被拒绝（D-3）")
	}
}

// TestConfig_ValidateRejectsNonPositiveTokenTTL
// token_ttl ≤ 0 必须拒绝——token TTL 为行动执行窗口，非法值 fail-closed。
// 注意：token_ttl: 0 会被 merge 语义吞为默认值（见 TestConfig_LoadValidates 注释），
// 用 -5 走显式非法路径。
func TestConfig_ValidateRejectsNonPositiveTokenTTL(t *testing.T) {
	path := writeTempConfig(t, validBaseConfig+`
policy:
  token_ttl: -5
`)
	if _, err := config.Load(path); err == nil {
		t.Fatal("token_ttl: -5 必须被拒绝")
	}
}

// TestConfig_TokenTTLDefault token_ttl 默认 300s（与审批窗口同尺度，R-1059）。
func TestConfig_TokenTTLDefault(t *testing.T) {
	cfg := config.Default()
	if cfg.Policy.TokenTTL != 300 {
		t.Errorf("expected default token_ttl 300, got %d", cfg.Policy.TokenTTL)
	}
}

func TestConfig_PlanningProvidersRequireExplicitToolCapability(t *testing.T) {
	for _, env := range []string{"OLLAMA_MODEL", "GOALOS_LLM_BASE_URL"} {
		t.Setenv(env, "")
	}
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{name: "真实主 Provider 未声明能力", yaml: `llm:
  provider: ollama
  model: qwen3.8
`, wantErr: true},
		{name: "真实主 Provider 显式无工具能力", yaml: `llm:
  provider: ollama
  model: qwen3.8
  tools: false
`, wantErr: true},
		{name: "真实主 Provider 显式支持", yaml: `llm:
  provider: ollama
  model: qwen3.8
  tools: true
`, wantErr: false},
		{name: "默认 Stub 不需要工具声明", yaml: `llm:
  provider: anthropic
  model: stub-default
`, wantErr: false},
		{name: "GoalAgent fallback 未声明能力", yaml: `multi_llm:
  providers:
    - {name: review, model: review-model}
    - {name: fallback, model: fallback-model}
`, wantErr: true},
		{name: "GoalAgent fallback 显式支持", yaml: `multi_llm:
  providers:
    - {name: review, model: review-model}
    - {name: fallback, model: fallback-model, tools: true}
`, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeTempConfig(t, tt.yaml)
			cfg, err := config.Load(path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load error=%v, wantErr=%t", err, tt.wantErr)
			}
			if err == nil && cfg == nil {
				t.Fatal("成功 Load 不得返回 nil config")
			}
		})
	}
}

func TestConfig_LoadFailureNeverReturnsDefaultConfig(t *testing.T) {
	for _, tt := range []struct {
		name string
		yaml string
	}{
		{name: "YAML 损坏", yaml: "llm: [\n"},
		{name: "真实 Provider 未声明 tools", yaml: "llm:\n  provider: ollama\n  model: qwen3.8\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, env := range []string{"OLLAMA_MODEL", "GOALOS_LLM_BASE_URL"} {
				t.Setenv(env, "")
			}
			cfg, err := config.Load(writeTempConfig(t, tt.yaml))
			if err == nil {
				t.Fatal("非法配置必须返回错误")
			}
			if cfg != nil {
				t.Fatalf("配置错误不得回退或泄漏默认配置继续启动: %+v", cfg)
			}
		})
	}
}

func TestConfig_ReloadRejectsPlanningProviderWithoutTools(t *testing.T) {
	path := writeTempConfig(t, validBaseConfig)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("valid config must load: %v", err)
	}
	if cfg.LLM.Tools == nil || !*cfg.LLM.Tools {
		t.Fatal("loadYAML 必须保留 llm.tools: true，不能因字段复制遗漏而误判能力未知")
	}
	bad := writeTempConfig(t, `llm:
  provider: ollama
  model: qwen3.8
  tools: false
`)
	if err := cfg.Reload(bad); err == nil {
		t.Fatal("Reload 必须拒绝显式无工具能力的 Align/Analyze/Plan Provider")
	}
}
