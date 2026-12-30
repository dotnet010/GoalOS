// Package pluginrunner — Plugin 发现与加载机制。
// 扫描 ~/.goalos/plugins/ 目录。读取 plugin.json manifest。验证签名。
// 发现结果缓存到内存。Plugin 按需启动。
//
// v0.3.0 fix (M2): Ed25519 非对称签名替代 SHA256 hash。
// 设计依据：08 沙箱规范 §8.3、R-197。
package pluginrunner

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// PluginManifest 是 plugin.json 的结构。
type PluginManifest struct {
	Name                 string   `json:"name"`
	Type                 string   `json:"type"` // "capability"|"agent"|"channel"
	Version              string   `json:"version"`
	Signature            string   `json:"signature"`             // hex: Ed25519签名
	PublicKey            string   `json:"public_key,omitempty"`  // base64: Ed25519公钥（v0.3.0）
	Binary               string   `json:"binary"`                // 可执行文件路径（相对于 manifest 目录）
	DeclaredCapabilities []string `json:"declared_capabilities"` // 声明提供的 Capability
	Description          string   `json:"description"`
	// NetworkAllowlist 网络出站白名单（08 §8.2 示例字段——端点族=签发决策行 3L/3P
	// 网域分流的生产者数据源（R-1645-2——D-2 断点闭合：此前有消费者零生产者））
	NetworkAllowlist []string `json:"network_allowlist,omitempty"`
}

// DiscoveredPlugin 是已发现的 Plugin。
type DiscoveredPlugin struct {
	Manifest   PluginManifest
	BinaryPath string // 可执行文件的绝对路径
	PluginDir  string // Plugin 目录
}

// FindManifestByAction 按 actionType 查插件 manifest 只读视图（R-1645-2——
// scheduler 生产者接线用：target_endpoints 数据源=network_allowlist；
// 未命中/无白名单=空集（调用方按公网保守——fail-closed 语义不变）。
func (d *PluginDiscovery) FindManifestByAction(actionType string) *PluginManifest {
	p := d.Find(actionType)
	if p == nil {
		return nil
	}
	return &p.Manifest
}

// Discover 扫描 pluginsDir 下所有子目录，读取 plugin.json，验证签名。
// v0.3.0: Ed25519 公钥签名验证优先，SHA256 兼容降级。
// 签名不匹配的 Plugin 被跳过并记录安全事件。不启动子进程——仅发现。
func Discover(pluginsDir string) ([]DiscoveredPlugin, error) {
	var plugins []DiscoveredPlugin

	for _, typ := range []string{"capability", "agent", "channel"} {
		typeDir := filepath.Join(pluginsDir, typ)
		entries, err := os.ReadDir(typeDir)
		if err != nil {
			continue
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			pluginDir := filepath.Join(typeDir, entry.Name())
			manifestPath := filepath.Join(pluginDir, "plugin.json")

			data, err := os.ReadFile(manifestPath)
			if err != nil {
				continue
			}

			var manifest PluginManifest
			if err := json.Unmarshal(data, &manifest); err != nil {
				continue
			}

			if manifest.Name == "" || manifest.Type == "" || manifest.Binary == "" {
				continue
			}

			binaryPath, err := ResolveBinary(pluginDir, manifest.Binary)
			if err != nil {
				log.Printf("[PluginRunner] binary rejected for %s: %v", manifest.Name, err)
				continue
			}

			// v0.3.0: 签名验证——Ed25519 优先，SHA256 hash 兼容降级
			if manifest.Signature == "" {
				log.Printf("[PluginRunner] SECURITY: empty signature for %s — plugin rejected", manifest.Name)
				continue
			}
			if err := verifySignature(binaryPath, manifest.Signature, manifest.PublicKey); err != nil {
				log.Printf("[PluginRunner] SECURITY: signature verification failed for %s: %v", manifest.Name, err)
				continue
			}

			plugins = append(plugins, DiscoveredPlugin{
				Manifest:   manifest,
				BinaryPath: binaryPath,
				PluginDir:  pluginDir,
			})
		}
	}

	return plugins, nil
}

// ResolveBinary 按当前宿主 GOOS 解析 manifest.binary 对应的插件二进制绝对/相对路径。
// Windows：manifest 逻辑 binary 保持无后缀，解析到 .exe（若 binary 已带 .exe 不重复追加），
// 绝不回落无后缀同名诱饵文件；非 Windows：仅解析裸名，不回落 .exe 兄弟文件。
// 要求 binary 满足 filepath.IsLocal 不逃逸出 pluginDir，且目标存在并为常规文件（IsRegular）。
func ResolveBinary(pluginDir, binary string) (string, error) {
	return ResolveBinaryForGOOS(pluginDir, binary, runtime.GOOS)
}

// ResolveBinaryForGOOS 与 ResolveBinary 规则一致，但显式指定目标 GOOS（供跨目标发布校验/打包复用同一规则）。
func ResolveBinaryForGOOS(pluginDir, binary, targetGOOS string) (string, error) {
	if targetGOOS == "" {
		return "", fmt.Errorf("target goos is empty")
	}
	if binary == "" {
		return "", fmt.Errorf("binary path is not local (empty): %q", binary)
	}
	cleanSlash := path.Clean(strings.ReplaceAll(binary, "\\", "/"))
	if cleanSlash == "." || cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") || strings.HasPrefix(cleanSlash, "/") {
		return "", fmt.Errorf("binary path is not local: %q", binary)
	}
	if !filepath.IsLocal(filepath.FromSlash(cleanSlash)) || (len(cleanSlash) >= 2 && cleanSlash[1] == ':') {
		return "", fmt.Errorf("binary path is not local: %q", binary)
	}
	cleanBin := filepath.FromSlash(cleanSlash)
	if targetGOOS == "windows" && !strings.HasSuffix(strings.ToLower(cleanBin), ".exe") {
		cleanBin += ".exe"
	}
	candidate := filepath.Join(pluginDir, cleanBin)
	rel, err := filepath.Rel(pluginDir, candidate)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("binary path is not local to plugin dir: %q", binary)
	}
	info, err := os.Stat(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("binary not found: %s (%w)", candidate, err)
		}
		return "", fmt.Errorf("stat binary %s: %w", candidate, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("binary is not a regular file: %s", candidate)
	}
	return candidate, nil
}

// VerifySignature 校验二进制签名（Ed25519 公钥签名优先，SHA256 兼容降级），供 healthcheck / releasecheck 复用同一规则。
func VerifySignature(binaryPath, expected string, publicKey string) error {
	return verifySignature(binaryPath, expected, publicKey)
}

// verifySignature 验证 binary 文件的签名。
// v0.3.0 fix (M2): Ed25519 公钥签名优先（非对称、不可伪造）。
// publicKey 为空时降级到 SHA256 hash 验证（向后兼容旧 Plugin）。
func verifySignature(binaryPath, expected string, publicKey string) error {
	data, err := os.ReadFile(binaryPath)
	if err != nil {
		return fmt.Errorf("read binary: %w", err)
	}

	// Ed25519: 公钥签名验证
	if publicKey != "" {
		sigHex := strings.TrimPrefix(expected, "ed25519:")
		sig, sigErr := hex.DecodeString(sigHex)
		pub, pubErr := base64.RawURLEncoding.DecodeString(publicKey)
		if sigErr == nil && pubErr == nil && len(pub) == ed25519.PublicKeySize {
			if ed25519.Verify(pub, data, sig) {
				return nil
			}
			return fmt.Errorf("ed25519 signature mismatch")
		}
	}

	// SHA256 兼容降级：对旧 Plugin 仍支持 hash 验证
	if strings.HasPrefix(expected, "sha256:") {
		hash := sha256.Sum256(data)
		actual := "sha256:" + hex.EncodeToString(hash[:])
		if actual != expected {
			return fmt.Errorf("sha256 hash mismatch: expected %s", expected)
		}
		return nil
	}

	return fmt.Errorf("unsupported signature format: must be ed25519:<hex> or sha256:<hex>")
}

// GenerateEd25519KeyPair 生成 Ed25519 密钥对（供 Plugin 开发者使用）。
// 返回 (hex编码私钥, base64编码公钥)。
func GenerateEd25519KeyPair() (string, string, error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return "", "", fmt.Errorf("ed25519 keygen: %w", err)
	}
	return hex.EncodeToString(priv), base64.RawURLEncoding.EncodeToString(pub), nil
}

// SignWithEd25519 对二进制数据签名（供 Plugin 开发者使用）。
func SignWithEd25519(privKeyHex string, data []byte) (string, error) {
	privBytes, err := hex.DecodeString(privKeyHex)
	if err != nil {
		return "", fmt.Errorf("decode private key: %w", err)
	}
	if len(privBytes) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("invalid Ed25519 private key size: %d", len(privBytes))
	}
	sig := ed25519.Sign(privBytes, data)
	return "ed25519:" + hex.EncodeToString(sig), nil
}

// FindByCapability 在已发现的 Plugin 中查找提供指定 capability 的 Plugin。
func FindByCapability(plugins []DiscoveredPlugin, capability string) *DiscoveredPlugin {
	for _, p := range plugins {
		for _, c := range p.Manifest.DeclaredCapabilities {
			if c == capability {
				return &p
			}
		}
	}
	return nil
}

// FindByActionType 根据 Action 类型查找匹配的 Plugin。
// ActionType 格式为 "resource.action"（如 "shell.execute"）。
func FindByActionType(plugins []DiscoveredPlugin, actionType string) *DiscoveredPlugin {
	parts := strings.SplitN(actionType, ".", 2)
	resource := parts[0]

	for _, p := range plugins {
		for _, c := range p.Manifest.DeclaredCapabilities {
			if strings.HasPrefix(c, resource+".") {
				return &p
			}
		}
	}
	return nil
}

// PluginDiscovery 是 Plugin 发现器的封装。
type PluginDiscovery struct {
	pluginsDir string
	cache      []DiscoveredPlugin
}

// NewPluginDiscovery 创建 Plugin 发现器。
func NewPluginDiscovery(pluginsDir string) *PluginDiscovery {
	return &PluginDiscovery{pluginsDir: pluginsDir}
}

// Refresh 重新扫描插件目录并更新缓存。
func (pd *PluginDiscovery) Refresh() error {
	plugins, err := Discover(pd.pluginsDir)
	if err != nil {
		return fmt.Errorf("discovery: 扫描失败: %w", err)
	}
	pd.cache = plugins
	return nil
}

// Find 在缓存中查找匹配 actionType 的 Plugin。
func (pd *PluginDiscovery) Find(actionType string) *DiscoveredPlugin {
	return FindByActionType(pd.cache, actionType)
}

// List 返回所有已发现的 Plugin。
func (pd *PluginDiscovery) List() []DiscoveredPlugin {
	return pd.cache
}
