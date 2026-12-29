// Package config 实现 GoalOS 配置系统。
// 优先级：环境变量 > daemon.yaml > 默认值。
// 修改 daemon.yaml 后发送 SIGHUP 热加载。
//
// 设计依据：05 架构文档 §10、附录 B.6、R176、R203、R-361。
package config

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// CanonicalVersion 是项目权威版本号（R-361）。
// 所有输出版本号的代码必须引用此常量。
// 版本同步纪律（任务 8.5——会议 #237 Linus）：开发中=目标版本号；
// tag 一致性校验=scripts/check-version-sync.sh（tag CI 窗口比对 GITHUB_REF_NAME
// 与常量，不一致即红——本常量曾经 0.1.3 滞后三个版本无人发现，机制化防复发）。
const CanonicalVersion = "0.3.5"

// Config 是 GoalOS 完整配置。
type Config struct {
	mu       sync.RWMutex
	reloadMu sync.Mutex

	Daemon   DaemonConfig   `yaml:"daemon"`
	LLM      LLMConfig      `yaml:"llm"`
	MultiLLM MultiLLMConfig `yaml:"multi_llm"`
	Policy   PolicyConfig   `yaml:"policy"`
	Guard    GuardConfig    `yaml:"guard"`   // Guard LLM 前置审查配置（R-1340）
	Secrets  SecretsConfig  `yaml:"secrets"` // 主密钥文件配置（R-1387——secrets.key 唯一主密钥文件）
	Persona  string         `yaml:"persona"` // "concise"|"warm"|"minimal"
}

// SecretsConfig 是主密钥文件配置（R-1387——secrets.key 唯一主密钥文件，0600）。
// secrets.enc 仅作一次性导入源——导入后删除，不得作为主密钥载体（R-1387 演进关系）。
type SecretsConfig struct {
	// KeyPath 主密钥文件路径（唯一主密钥载体）。默认 ~/.goalos/secrets.key
	KeyPath string `yaml:"key_path"`
}

// GuardConfig 是 Guard LLM 前置审查配置（R-1340——金丝雀扫描预算载体）。
type GuardConfig struct {
	// ScanBudgetBytesPerSession 金丝雀扫描预算（字节/会话——R-1340 键）。
	// 预算耗尽=fail-closed guard_budget_exhausted + SecurityIncident 去重（R-1382）；
	// 预算耗尽后原始字节哈希匹配继续命中（depth=0 不降级）。
	ScanBudgetBytesPerSession int `yaml:"scan_budget_bytes_per_session"` // 默认 1048576（1MB）
}

// DaemonConfig 是 Daemon 运行时配置。
type DaemonConfig struct {
	Port            int           `yaml:"port"`             // HTTP 端口。默认 18920
	AutonomyLevel   string        `yaml:"autonomy_level"`   // "observe"|"suggest"|"approve"|"autonomous"。默认 "approve"
	IdleTimeout     time.Duration `yaml:"idle_timeout"`     // 空闲超时后退出。默认 5m
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"` // 优雅关闭超时。默认 5s
	// SocketPath 是 UDS 治理通道路径（R-1322/R-1378）——审批族端点 UDS-only，
	// 治理面不得暴露于 TCP。默认 "~/.goalos/run/daemon.sock"
	SocketPath string `yaml:"socket_path"`
	// TrustLAN 管理员显式信任局域网（R-1643-2 Kees 修正——data_sharing 免除=loopback 恒免/
	// LAN 仅此开关免除；默认 false=LAN 仍触发审查——LAN 可经网关代理出境）。
	TrustLAN bool `yaml:"trust_lan"`
	// TrustedWorkloads 名单登记工作负载（05 §X.6.3 R-1508/R-1549——人工审核名单；
	// T0 信任=本机管理员显式登记白名单的管理员信任决策，非发行者密码学认证——R-1619）。
	// 启动校验四规则（R-1549-3）：hex 格式非法/ISO8601 非法/条目重复→拒绝启动。
	TrustedWorkloads []TrustedWorkloadEntry `yaml:"trusted_workloads"`
}

// TrustedWorkloadEntry trusted_workloads 名单条目（05 §X.6.3）。
type TrustedWorkloadEntry struct {
	PublisherKey string `yaml:"publisher_key"` // 64 字符小写 hex——身份标签/审计分组（v0.3.1 不验签）
	ArtifactHash string `yaml:"artifact_hash"` // 64 字符小写 hex——运行时验证值（SHA-256 静态比对）
	ExpiresAt    string `yaml:"expires_at"`    // ISO8601 可空（空=永不过期）
}

// MultiLLMConfig 是多模型验证配置（v0.1.0）。
type MultiLLMConfig struct {
	Enabled   bool               `yaml:"enabled"`
	Providers []MultiLLMProvider `yaml:"providers"`
}

// MultiLLMProvider 是多模型验证的单个 Provider 配置。
type MultiLLMProvider struct {
	Name       string   `yaml:"name"`
	Model      string   `yaml:"model"`
	APIKey     string   `yaml:"api_key"`
	BaseURL    string   `yaml:"base_url"`
	AllowedFor []string `yaml:"allowed_for"`
	MaxTokens  int      `yaml:"max_tokens"` // [FIXED] 新增：模型上下文长度，默认 8192
	// Tools 在该 Provider 被选作 GoalAgent 的 Plan fallback 时必须显式为 true。
	Tools *bool `yaml:"tools"`
	// ForcePublicZone 强制公网域标记（R-1643——防内网代理透明穿透公网绕过 data_sharing
	// 审查：如 Clash/vLLM 网关。LAN 端点配此开关=按公网对待）。
	ForcePublicZone bool `yaml:"force_public_zone"`
}

// PolicyConfig 是运行时策略配置（v0.1.0）。
type PolicyConfig struct {
	ApprovalTimeout      int     `yaml:"approval_timeout"`       // 审批超时秒数。默认 300
	TokenTTL             int     `yaml:"token_ttl"`              // 行动令牌有效期秒数（R-1059）。默认 300
	TokenBudget          int     `yaml:"token_budget"`           // 单 Goal Token 上限。默认 1_000_000
	TokenWarning         float64 `yaml:"token_warning"`          // 预算警告阈值。默认 0.8
	AutoFixMax           int     `yaml:"auto_fix_max"`           // 自修正最大次数。默认 3
	FlowDegradeThreshold int     `yaml:"flow_degrade_threshold"` // Flow 降级触发次数。默认 3
	GoalAnchorInterval   int     `yaml:"goal_anchor_interval"`   // GoalAnchor 检查间隔。默认 20
	RecoveryRetryMax     int     `yaml:"recovery_retry_max"`     // Recovery 重试最大次数。默认 3
}

// LLMConfig 是 LLM Provider 配置。
type LLMConfig struct {
	Provider  string `yaml:"provider"`    // "anthropic"|"openai"|"ollama"。默认 "anthropic"
	Model     string `yaml:"model"`       // 模型名
	APIKeyEnv string `yaml:"api_key_env"` // API Key 环境变量名。默认 "ANTHROPIC_API_KEY"
	APIKey    string `yaml:"api_key"`     // v0.1.0: 直接配置 API Key（优先级低于环境变量）
	BaseURL   string `yaml:"base_url"`    // API 基础 URL。Cloud 和 Ollama 均可配置
	MaxTokens int    `yaml:"max_tokens"`  // 最大 Token 数。默认 16384
	// Tools 显式声明模型支持标准 tool calling。真实 GoalAgent 必须显式为 true；
	// nil=能力未知，与 false 一样拒绝启动，不能等首次 Align/Analyze/Plan 才失败。
	Tools       *bool         `yaml:"tools"`
	Temperature float32       `yaml:"temperature"`  // LLM 温度参数。0~2，默认 0.3
	Timeout     time.Duration `yaml:"timeout"`      // 请求超时。默认 120s
	PlanTimeout time.Duration `yaml:"plan_timeout"` // Plan 阶段超时。默认 600s
	// ForcePublicZone 强制公网域标记（R-1643——同上，主 LLM 段）。
	ForcePublicZone bool `yaml:"force_public_zone"`
}

// Default 返回默认配置。
func Default() *Config {
	return &Config{
		Daemon: DaemonConfig{
			Port:            18920,
			AutonomyLevel:   "approve", // 默认 approve——安全优先（需用户确认计划）
			IdleTimeout:     5 * time.Minute,
			ShutdownTimeout: 5 * time.Second,
			// R-1322 权威路径：UDS 治理通道 ~/.goalos/run/daemon.sock
			SocketPath: "~/.goalos/run/daemon.sock",
		},
		LLM: LLMConfig{
			Provider:    "anthropic",
			Model:       "claude-sonnet-4-6",
			APIKeyEnv:   "ANTHROPIC_API_KEY",
			BaseURL:     "", // 空表示使用默认 API 端点
			MaxTokens:   16384,
			Temperature: 0.3,
			Timeout:     120 * time.Second,
			PlanTimeout: 600 * time.Second,
		},
		Policy: PolicyConfig{
			ApprovalTimeout: 300, TokenTTL: 300, TokenBudget: 1_000_000, TokenWarning: 0.8,
			AutoFixMax: 3, FlowDegradeThreshold: 3, GoalAnchorInterval: 20, RecoveryRetryMax: 3,
		},
		// R-1387: 主密钥唯一文件 secrets.key（0600）——secrets.enc 仅一次性导入源
		Secrets: SecretsConfig{
			KeyPath: "~/.goalos/secrets.key",
		},
		// R-1340: guard 配置键——扫描预算默认 1048576（1MB/会话）
		Guard: GuardConfig{
			ScanBudgetBytesPerSession: 1048576,
		},
		Persona: "concise",
	}
}

// Load 加载配置。优先级：环境变量 > 文件 > 默认值。
func Load(path string) (*Config, error) {
	cfg := Default()

	// 尝试读取配置文件
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			if err := loadYAML(path, cfg); err != nil {
				return nil, fmt.Errorf("config: 加载 %s 失败: %w", path, err)
			}
		}
	}

	// 环境变量覆盖
	applyEnv(cfg)

	// R-1060: 启动路径强制校验（D-8——Validate 曾是死代码）。
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config: 校验失败: %w", err)
	}
	return cfg, nil
}

// applyEnv 从环境变量覆盖配置。
func applyEnv(cfg *Config) {
	if v := os.Getenv("GOALOS_PORT"); v != "" {
		fmt.Sscanf(v, "%d", &cfg.Daemon.Port)
	}
	if v := os.Getenv("GOALOS_AUTONOMY"); v != "" {
		cfg.Daemon.AutonomyLevel = v
	}
	if v := os.Getenv("GOALOS_PERSONA"); v != "" {
		cfg.Persona = v
	}
	if v := os.Getenv("GOALOS_LLM_PROVIDER"); v != "" {
		cfg.LLM.Provider = v
	}
	if v := os.Getenv("GOALOS_LLM_MODEL"); v != "" {
		cfg.LLM.Model = v
	}
	if v := os.Getenv("GOALOS_LLM_BASE_URL"); v != "" {
		cfg.LLM.BaseURL = v
	}
	if v := os.Getenv("OLLAMA_BASE_URL"); v != "" {
		cfg.LLM.BaseURL = v // Ollama 环境变量覆盖
	}
	if v := os.Getenv("GOALOS_LLM_TEMPERATURE"); v != "" {
		var t float64
		if _, err := fmt.Sscanf(v, "%f", &t); err == nil {
			cfg.LLM.Temperature = float32(t)
		}
	}
}

// loadYAML 从 YAML 文件加载配置，将文件值合并到 cfg 上（文件值覆盖默认值）。
func loadYAML(path string, cfg *Config) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// 解析到临时结构，防止零值覆盖 cfg 已有默认值
	var fileCfg Config
	if err := yaml.Unmarshal(data, &fileCfg); err != nil {
		return fmt.Errorf("yaml parse: %w", err)
	}
	// 仅覆盖非零值字段
	if fileCfg.Daemon.Port != 0 {
		cfg.Daemon.Port = fileCfg.Daemon.Port
	}
	if fileCfg.Daemon.AutonomyLevel != "" {
		cfg.Daemon.AutonomyLevel = fileCfg.Daemon.AutonomyLevel
	}
	if fileCfg.Daemon.IdleTimeout != 0 {
		cfg.Daemon.IdleTimeout = fileCfg.Daemon.IdleTimeout
	}
	if fileCfg.Daemon.ShutdownTimeout != 0 {
		cfg.Daemon.ShutdownTimeout = fileCfg.Daemon.ShutdownTimeout
	}
	if fileCfg.Daemon.SocketPath != "" {
		cfg.Daemon.SocketPath = fileCfg.Daemon.SocketPath
	}
	// 启动期绑定/安全字段必须进入候选，随后由 reload 的需重启闸拒绝热改。
	cfg.Daemon.TrustLAN = fileCfg.Daemon.TrustLAN
	cfg.Daemon.TrustedWorkloads = append([]TrustedWorkloadEntry(nil), fileCfg.Daemon.TrustedWorkloads...)
	cfg.LLM.ForcePublicZone = fileCfg.LLM.ForcePublicZone
	if fileCfg.Guard.ScanBudgetBytesPerSession != 0 {
		cfg.Guard.ScanBudgetBytesPerSession = fileCfg.Guard.ScanBudgetBytesPerSession
	}
	if fileCfg.Secrets.KeyPath != "" {
		cfg.Secrets.KeyPath = fileCfg.Secrets.KeyPath
	}
	if fileCfg.LLM.Provider != "" {
		cfg.LLM.Provider = fileCfg.LLM.Provider
	}
	if fileCfg.LLM.Model != "" {
		cfg.LLM.Model = fileCfg.LLM.Model
	}
	if fileCfg.LLM.APIKeyEnv != "" {
		cfg.LLM.APIKeyEnv = fileCfg.LLM.APIKeyEnv
	}
	if fileCfg.LLM.APIKey != "" {
		cfg.LLM.APIKey = fileCfg.LLM.APIKey
	}
	if fileCfg.LLM.MaxTokens != 0 {
		cfg.LLM.MaxTokens = fileCfg.LLM.MaxTokens
	}
	if fileCfg.LLM.Temperature != 0 {
		cfg.LLM.Temperature = fileCfg.LLM.Temperature
	}
	if fileCfg.LLM.BaseURL != "" {
		cfg.LLM.BaseURL = fileCfg.LLM.BaseURL
	}
	if fileCfg.LLM.Tools != nil {
		cfg.LLM.Tools = fileCfg.LLM.Tools
	}
	if fileCfg.LLM.Timeout != 0 {
		cfg.LLM.Timeout = fileCfg.LLM.Timeout
	}
	if fileCfg.LLM.PlanTimeout != 0 {
		cfg.LLM.PlanTimeout = fileCfg.LLM.PlanTimeout
	}
	// R-1060 (D-9): Policy 段曾整段嵌在 PlanTimeout 的 if 块内——
	// PlanTimeout 未显式配置时 Policy 全部静默丢弃（含负值不生效的假象）。
	// 已提升到函数级，与 LLM 段并列。
	if fileCfg.Policy.ApprovalTimeout != 0 {
		cfg.Policy.ApprovalTimeout = fileCfg.Policy.ApprovalTimeout
	}
	if fileCfg.Policy.TokenTTL != 0 {
		cfg.Policy.TokenTTL = fileCfg.Policy.TokenTTL
	}
	if fileCfg.Policy.TokenBudget != 0 {
		cfg.Policy.TokenBudget = fileCfg.Policy.TokenBudget
	}
	if fileCfg.Policy.TokenWarning != 0 {
		cfg.Policy.TokenWarning = fileCfg.Policy.TokenWarning
	}
	if fileCfg.Policy.AutoFixMax != 0 {
		cfg.Policy.AutoFixMax = fileCfg.Policy.AutoFixMax
	}
	if fileCfg.Policy.FlowDegradeThreshold != 0 {
		cfg.Policy.FlowDegradeThreshold = fileCfg.Policy.FlowDegradeThreshold
	}
	if fileCfg.Policy.GoalAnchorInterval != 0 {
		cfg.Policy.GoalAnchorInterval = fileCfg.Policy.GoalAnchorInterval
	}
	if fileCfg.Policy.RecoveryRetryMax != 0 {
		cfg.Policy.RecoveryRetryMax = fileCfg.Policy.RecoveryRetryMax
	}
	// R-836: MultiLLM 配置复制——之前遗漏导致始终 disabled
	cfg.MultiLLM.Enabled = fileCfg.MultiLLM.Enabled
	cfg.MultiLLM.Providers = fileCfg.MultiLLM.Providers
	log.Printf("[Config] MultiLLM loaded: enabled=%v providers=%d", cfg.MultiLLM.Enabled, len(cfg.MultiLLM.Providers))
	if fileCfg.Persona != "" {
		cfg.Persona = fileCfg.Persona
	}
	return nil
}

// cloneUnlocked 深拷贝配置数据，互斥锁保持零值且不与原对象共享切片/指针。
// 调用方必须已经持有 cfg.mu 的读锁或写锁。
func (cfg *Config) cloneUnlocked() *Config {
	clone := &Config{
		Daemon:   cfg.Daemon,
		LLM:      cfg.LLM,
		MultiLLM: cfg.MultiLLM,
		Policy:   cfg.Policy,
		Guard:    cfg.Guard,
		Secrets:  cfg.Secrets,
		Persona:  cfg.Persona,
	}
	clone.Daemon.TrustedWorkloads = append([]TrustedWorkloadEntry(nil), cfg.Daemon.TrustedWorkloads...)
	if cfg.LLM.Tools != nil {
		tools := *cfg.LLM.Tools
		clone.LLM.Tools = &tools
	}
	clone.MultiLLM.Providers = make([]MultiLLMProvider, len(cfg.MultiLLM.Providers))
	for i, provider := range cfg.MultiLLM.Providers {
		clone.MultiLLM.Providers[i] = provider
		clone.MultiLLM.Providers[i].AllowedFor = append([]string(nil), provider.AllowedFor...)
		if provider.Tools != nil {
			tools := *provider.Tools
			clone.MultiLLM.Providers[i].Tools = &tools
		}
	}
	return clone
}

// Snapshot 返回与后续 Reload 提交无关的配置深拷贝。
func (cfg *Config) Snapshot() *Config {
	cfg.mu.RLock()
	defer cfg.mu.RUnlock()
	return cfg.cloneUnlocked()
}

// SetMultiLLMEnabled 串行化运行时开关写入，避免与 Reload 提交竞争。
func (cfg *Config) SetMultiLLMEnabled(enabled bool) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	cfg.MultiLLM.Enabled = enabled
}

// commitUnlocked 提交已校验候选；不得复制候选互斥锁。
func (cfg *Config) commitUnlocked(candidate *Config) {
	cfg.Daemon = candidate.Daemon
	cfg.LLM = candidate.LLM
	cfg.MultiLLM = candidate.MultiLLM
	cfg.Policy = candidate.Policy
	cfg.Guard = candidate.Guard
	cfg.Secrets = candidate.Secrets
	cfg.Persona = candidate.Persona
}

func equalTrustedWorkloads(a, b []TrustedWorkloadEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// restartRequiredFields 列出只能由进程重启安全生效的字段。
// 启动期绑定/安全字段不得只改配置快照就返回成功。
func restartRequiredFields(current, candidate *Config) []string {
	fields := make([]string, 0, 8)
	if current.Daemon.Port != candidate.Daemon.Port {
		fields = append(fields, "daemon.port")
	}
	if current.Daemon.SocketPath != candidate.Daemon.SocketPath {
		fields = append(fields, "daemon.socket_path")
	}
	if current.Daemon.TrustLAN != candidate.Daemon.TrustLAN {
		fields = append(fields, "daemon.trust_lan")
	}
	if !equalTrustedWorkloads(current.Daemon.TrustedWorkloads, candidate.Daemon.TrustedWorkloads) {
		fields = append(fields, "daemon.trusted_workloads")
	}
	if current.Secrets.KeyPath != candidate.Secrets.KeyPath {
		fields = append(fields, "secrets.key_path")
	}
	return fields
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// survivingProviderAllowedForChanged 先抵消 Name 与 AllowedFor 完全相同的
// provider，再检查同名剩余项是否两侧同时存在。纯增删和纯重排不属于修改既有
// provider 的 AllowedFor；同名剩余项两侧同时存在则必有 surviving provider 被编辑。
func survivingProviderAllowedForChanged(current, candidate []MultiLLMProvider) bool {
	matchedCurrent := make([]bool, len(current))
	matchedCandidate := make([]bool, len(candidate))
	for i := range current {
		for j := range candidate {
			if matchedCandidate[j] || current[i].Name != candidate[j].Name {
				continue
			}
			if equalStringSlices(current[i].AllowedFor, candidate[j].AllowedFor) {
				matchedCurrent[i] = true
				matchedCandidate[j] = true
				break
			}
		}
	}
	remainingCurrent := make(map[string]int)
	for i := range current {
		if !matchedCurrent[i] {
			remainingCurrent[current[i].Name]++
		}
	}
	remainingCandidate := make(map[string]int)
	for j := range candidate {
		if !matchedCandidate[j] {
			remainingCandidate[candidate[j].Name]++
		}
	}
	for name, n := range remainingCurrent {
		if n > 0 && remainingCandidate[name] > 0 {
			return true
		}
	}
	return false
}

// unsupportedReloadFields 是当前没有热生效消费者的字段；不得误称重启即可生效。
func unsupportedReloadFields(current, candidate *Config) []string {
	fields := make([]string, 0, 10)
	if current.Daemon.IdleTimeout != candidate.Daemon.IdleTimeout {
		fields = append(fields, "daemon.idle_timeout")
	}
	if current.LLM.ForcePublicZone != candidate.LLM.ForcePublicZone {
		fields = append(fields, "llm.force_public_zone")
	}
	if current.LLM.Timeout != candidate.LLM.Timeout {
		fields = append(fields, "llm.timeout")
	}
	if current.LLM.Temperature != candidate.LLM.Temperature {
		fields = append(fields, "llm.temperature")
	}
	if current.Guard.ScanBudgetBytesPerSession != candidate.Guard.ScanBudgetBytesPerSession {
		fields = append(fields, "guard.scan_budget_bytes_per_session")
	}
	if current.Persona != candidate.Persona {
		fields = append(fields, "persona")
	}
	if current.Policy.TokenBudget != candidate.Policy.TokenBudget {
		fields = append(fields, "policy.token_budget")
	}
	if current.Policy.TokenWarning != candidate.Policy.TokenWarning {
		fields = append(fields, "policy.token_warning")
	}
	if current.Policy.AutoFixMax != candidate.Policy.AutoFixMax {
		fields = append(fields, "policy.auto_fix_max")
	}
	if current.Policy.FlowDegradeThreshold != candidate.Policy.FlowDegradeThreshold {
		fields = append(fields, "policy.flow_degrade_threshold")
	}
	if current.Policy.GoalAnchorInterval != candidate.Policy.GoalAnchorInterval {
		fields = append(fields, "policy.goal_anchor_interval")
	}
	if current.Policy.RecoveryRetryMax != candidate.Policy.RecoveryRetryMax {
		fields = append(fields, "policy.recovery_retry_max")
	}
	if survivingProviderAllowedForChanged(current.MultiLLM.Providers, candidate.MultiLLM.Providers) {
		fields = append(fields, "multi_llm.providers.allowed_for")
	}
	return fields
}

// Reload 热加载配置——候选先解析/校验，成功后才提交；失败不得污染 live config。
func (cfg *Config) Reload(path string) error {
	if path == "" {
		return fmt.Errorf("config: no path for reload")
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("config: stat reload %s: %w", path, err)
	}

	cfg.reloadMu.Lock()
	defer cfg.reloadMu.Unlock()
	// 重载必须等价于用新 YAML 重启：从默认配置重建，而不是把已删除的
	// YAML 键从上一代 live 状态继续带入。运行期开关只影响当前进程，不得成为候选底稿。
	candidate := Default()

	if err := loadYAML(path, candidate); err != nil {
		return fmt.Errorf("config: reload failed: %w", err)
	}
	applyEnv(candidate)
	// 先按新 YAML/环境验证完整候选，非法端口不得被当前监听值掩盖。
	if err := candidate.Validate(); err != nil {
		return fmt.Errorf("config: reload 校验失败: %w", err)
	}

	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	restartFields := restartRequiredFields(cfg, candidate)
	unsupportedFields := unsupportedReloadFields(cfg, candidate)
	if len(restartFields) > 0 || len(unsupportedFields) > 0 {
		parts := make([]string, 0, 2)
		if len(restartFields) > 0 {
			parts = append(parts, "需重启才生效字段: "+strings.Join(restartFields, ", "))
		}
		if len(unsupportedFields) > 0 {
			parts = append(parts, "当前不支持热重载字段: "+strings.Join(unsupportedFields, ", "))
		}
		return fmt.Errorf("config: reload 拒绝: %s", strings.Join(parts, "；"))
	}
	cfg.commitUnlocked(candidate)
	return nil
}

// Validate 校验配置合法性。不合法拒绝，给出具体错误信息（v0.1.0）。
// R-1060: 三条加载路径（Load/LoadTest 经 Load/Reload）全部强制调用本函数——
// 修复 D-8（Validate 曾是死代码）+ D-7（Reload 不过校验）。
// 校验语义对照 AWS STS MaxSessionDuration：非法值在"签发时刻"（加载路径）失败，而非运行时。
func (cfg *Config) Validate() error {
	cfg.mu.RLock()
	defer cfg.mu.RUnlock()
	if cfg.Daemon.Port < 1 || cfg.Daemon.Port > 65535 {
		return fmt.Errorf("daemon.port 必须在 1-65535，当前: %d", cfg.Daemon.Port)
	}
	validAutonomy := map[string]bool{"observe": true, "suggest": true, "approve": true, "autonomous": true}
	if !validAutonomy[cfg.Daemon.AutonomyLevel] {
		return fmt.Errorf("daemon.autonomy_level 无效值 '%s'。有效: observe|suggest|approve|autonomous", cfg.Daemon.AutonomyLevel)
	}
	if cfg.LLM.Provider == "" {
		return fmt.Errorf("llm.provider 不能为空")
	}
	if cfg.LLM.Model == "" {
		return fmt.Errorf("llm.model 不能为空")
	}
	if cfg.LLM.BaseURL != "" && !strings.HasPrefix(cfg.LLM.BaseURL, "http") {
		return fmt.Errorf("llm.base_url 必须以 http:// 或 https:// 开头，当前: %s", cfg.LLM.BaseURL)
	}
	if err := cfg.ValidatePlanningToolCapabilities(); err != nil {
		return err
	}
	// R-1060 (D-3): 负值穿透 = AfterFunc 立即触发 = 审批全线秒拒（拒绝服务）。
	// 合并语义保证默认值已应用（文件 0 值=未设置→默认），此处只拦显式非法值。
	if cfg.Policy.ApprovalTimeout <= 0 {
		return fmt.Errorf("policy.approval_timeout 必须为正整数，当前: %d", cfg.Policy.ApprovalTimeout)
	}
	// R-1059: token_ttl 为行动令牌执行窗口，非法值 fail-closed。
	if cfg.Policy.TokenTTL <= 0 {
		return fmt.Errorf("policy.token_ttl 必须为正整数，当前: %d", cfg.Policy.TokenTTL)
	}
	// trusted_workloads 启动校验四规则（R-1549-3——名单登记工作负载）：
	// hex 格式非法/expires_at 非法 ISO8601/条目重复（同 publisher_key+artifact_hash）→拒绝启动。
	if err := validateTrustedWorkloads(cfg.Daemon.TrustedWorkloads); err != nil {
		return err
	}
	return nil
}

// ValidatePlanningToolCapabilities 校验所有会进入 Align/Analyze/Plan 的真实 Provider。
// 默认 StubAgent 不发 LLM 请求，故无 BaseURL 且非 Ollama 时不强求能力声明。
func (cfg *Config) ValidatePlanningToolCapabilities() error {
	usesRealGoalAgent := cfg.LLM.Provider == "ollama" || os.Getenv("OLLAMA_MODEL") != "" ||
		cfg.LLM.BaseURL != "" || os.Getenv("GOALOS_LLM_BASE_URL") != ""
	if usesRealGoalAgent && (cfg.LLM.Tools == nil || !*cfg.LLM.Tools) {
		return fmt.Errorf("llm.tools 必须显式为 true：%s/%s 将用于 Align/Analyze/Plan，能力未知或不支持工具时禁止启动", cfg.LLM.Provider, cfg.LLM.Model)
	}
	// cmd/goalos 在 Providers[1] 存在时无条件把它安装为 GoalAgent fallback。
	if len(cfg.MultiLLM.Providers) > 1 {
		fallback := cfg.MultiLLM.Providers[1]
		if fallback.Tools == nil || !*fallback.Tools {
			return fmt.Errorf("multi_llm.providers[1].tools 必须显式为 true：%s/%s 是 Plan fallback，能力未知或不支持工具时禁止启动", fallback.Name, fallback.Model)
		}
	}
	return nil
}

// validateTrustedWorkloads R-1549 启动校验四规则（fail-closed）。
func validateTrustedWorkloads(list []TrustedWorkloadEntry) error {
	seen := map[string]bool{}
	for i, w := range list {
		if !isLowerHex64(w.PublisherKey) {
			return fmt.Errorf("trusted_workloads[%d].publisher_key 必须为 64 字符小写 hex（当前 %d 字符）", i, len(w.PublisherKey))
		}
		if !isLowerHex64(w.ArtifactHash) {
			return fmt.Errorf("trusted_workloads[%d].artifact_hash 必须为 64 字符小写 hex（当前 %d 字符）", i, len(w.ArtifactHash))
		}
		if w.ExpiresAt != "" {
			if _, err := time.Parse(time.RFC3339, w.ExpiresAt); err != nil {
				return fmt.Errorf("trusted_workloads[%d].expires_at 非法 ISO8601: %q", i, w.ExpiresAt)
			}
		}
		key := w.PublisherKey + "/" + w.ArtifactHash
		if seen[key] {
			return fmt.Errorf("trusted_workloads[%d] 条目重复（同 publisher_key+artifact_hash）", i)
		}
		seen[key] = true
	}
	return nil
}

// isLowerHex64 校验 64 字符小写 hex（32 字节编码）。
func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// WriteDefault 写入带注释的默认配置文件（v0.1.0 首次启动自动生成）。

// LoadTest 加载测试配置（优先 daemon.test.yaml，回退 daemon.yaml）。
// 测试配置可含真实 API Key——.gitignore 已保护，不会提交到 Git。
func LoadTest(configDir string) (*Config, error) {
	testPath := configDir + "/daemon.test.yaml"
	if _, err := os.Stat(testPath); err == nil {
		return Load(testPath)
	}
	return Load(configDir + "/daemon.yaml")
}
func WriteDefault(path string) error {
	defaults := Default()
	defaultYAML := fmt.Sprintf(`# GoalOS 配置文件 — 首次启动自动生成
# 修改后保存，然后执行: curl -X POST http://localhost:18920/api/system/reload

daemon:
  port: %d               # HTTP 端口
  autonomy_level: %s    # observe|suggest|approve|autonomous

llm:
  provider: %s           # LLM 供应商: openai|anthropic|ollama
  model: %s             # 模型名称
  api_key: %q                # API Key。直接填写或留空使用环境变量
  base_url: %q               # API 地址。空=使用默认端点。示例: https://api.openai.com/v1
  max_tokens: %d
  # tools: true            # 使用 base_url 或 Ollama 时必须取消注释并显式声明
  temperature: %v
  timeout: %s
  plan_timeout: %s

policy:
  approval_timeout: %d        # 审批超时秒数
  token_ttl: %d               # 行动令牌有效期秒数（R-1059）
  token_budget: %d            # 单 Goal Token 上限
  token_warning: %v           # 预算警告阈值
  auto_fix_max: %d            # 自修正最大次数
  flow_degrade_threshold: %d  # Flow 降级触发
  goal_anchor_interval: %d    # GoalAnchor 检查间隔
  recovery_retry_max: %d      # Recovery 重试最大

persona: %s                   # concise|warm|minimal
`,
		defaults.Daemon.Port,
		defaults.Daemon.AutonomyLevel,
		defaults.LLM.Provider,
		defaults.LLM.Model,
		defaults.LLM.APIKey,
		defaults.LLM.BaseURL,
		defaults.LLM.MaxTokens,
		defaults.LLM.Temperature,
		defaults.LLM.Timeout,
		defaults.LLM.PlanTimeout,
		defaults.Policy.ApprovalTimeout,
		defaults.Policy.TokenTTL,
		defaults.Policy.TokenBudget,
		defaults.Policy.TokenWarning,
		defaults.Policy.AutoFixMax,
		defaults.Policy.FlowDegradeThreshold,
		defaults.Policy.GoalAnchorInterval,
		defaults.Policy.RecoveryRetryMax,
		defaults.Persona,
	)
	return os.WriteFile(path, []byte(defaultYAML), 0600)
}
