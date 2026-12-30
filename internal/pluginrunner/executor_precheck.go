// executor_precheck.go — 插件沙箱预检/敏感密钥路径/有界缓冲纯辅助函数（round41）。
//
// 本文件不调用 exec、不做平台专属 syscall——纯逻辑跨平台单测覆盖。
// 负证纪律（R-1666 与 round41 强制约束）：
//   - 拒绝必须 code>0（正常非零退出；0=未拒、负数=基础设施/exec 失败均不算拒绝）
//     且输出含数字 PROBE-ERRNO=<n> 且 n>0 且不属于 forbiddenErrnos（如 ENOENT=2/路径不存在=3）。
//   - 正证写必须 code==0 且数字 errno==0，并由调用方核对宿主机文件真实落盘。
package pluginrunner

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

const (
	// maxStderrTailBytes 插件 stderr 诊断捕获上限（stderr 永不与 HMAC stdout 合流）。
	maxStderrTailBytes = 32 * 1024
)

// safeBuffer 并发安全的有界字节缓冲（超限继续丢弃后续字节，防管道写满阻塞子进程）。
type safeBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newSafeBuffer(limit int) *safeBuffer {
	if limit <= 0 {
		limit = maxStderrTailBytes
	}
	return &safeBuffer{limit: limit}
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	remain := b.limit - b.buf.Len()
	if remain > 0 {
		if len(p) > remain {
			b.buf.Write(p[:remain])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if n > 0 {
		b.truncated = true
	}
	// 返回完整 len(p)——表示写入方已成功消费字节（丢弃超限部分而非短写阻塞子进程）。
	return n, nil
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if b.truncated {
		s += "\n[stderr truncated]"
	}
	return s
}

// parseProbeErrno 解析 PROBE-ERRNO=<int> 行（纯数字解析，不依赖本地化文本）。
func parseProbeErrno(out string) (int, bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		val, found := strings.CutPrefix(line, "PROBE-ERRNO=")
		if !found {
			continue
		}
		// 探针可能同行附注（PROBE-ERRNO=-2 usage: ...）——取首 token 必须为完整纯整数（拒绝 tok[0] 字节级截断，也不用 strings.Fields）。
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}
		end := len(val)
		for i := 0; i < len(val); i++ {
			switch val[i] {
			case ' ', '\t', '\r', '\n':
				end = i
				i = len(val)
			}
		}
		n, err := strconv.Atoi(val[:end])
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// checkDenialProbeResult 严格拒绝判定：code>0 + 数字 errno>0 + 非文件缺失类 errno。
func checkDenialProbeResult(code int, out string, forbiddenErrnos []int) (int, error) {
	if code <= 0 {
		return 0, fmt.Errorf("denial probe 要求正常非零退出 code>0，实际 code=%d（code==0=边界未拒，code<0=执行/基础设施失败）; out=%q", code, out)
	}
	errno, ok := parseProbeErrno(out)
	if !ok {
		return 0, fmt.Errorf("denial probe 缺少数字 PROBE-ERRNO 证据（可能 exec 失败/未运行探针）: code=%d out=%q", code, out)
	}
	if errno <= 0 {
		return errno, fmt.Errorf("denial probe errno 非正整数（0=操作成功泄漏，负数=合成/未知错误而非 OS 拒绝）: errno=%d out=%q", errno, out)
	}
	for _, f := range forbiddenErrnos {
		if errno == f {
			return errno, fmt.Errorf("denial probe errno=%d 属文件/路径不存在族——file-missing 不得计为沙箱拒绝: out=%q", errno, out)
		}
	}
	return errno, nil
}

// checkPositiveProbeResult 正证写成功判定：code==0 且数字 errno==0。
func checkPositiveProbeResult(code int, out string) error {
	if code != 0 {
		return fmt.Errorf("正证探针退出码非 0: code=%d out=%q", code, out)
	}
	errno, ok := parseProbeErrno(out)
	if !ok || errno != 0 {
		return fmt.Errorf("正证探针缺 PROBE-ERRNO=0 数字证据: ok=%v errno=%d out=%q", ok, errno, out)
	}
	return nil
}

// randomNonceHex 生成预检随机 nonce（16B crypto/rand）。
func randomNonceHex() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("precheck nonce crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// expandHomePath 展开 ~/ 前缀并把相对路径锚定到 home。
func expandHomePath(p, home string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		p = filepath.Join(home, p[2:])
	} else if !filepath.IsAbs(p) {
		p = filepath.Join(home, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return filepath.Clean(abs)
}

// configuredKeyPath 从 <home>/.goalos/config/daemon.yaml 读取 secrets.key_path（不读取密钥内容）。
func configuredKeyPath(home string) string {
	cfgPath := filepath.Join(home, ".goalos", "config", "daemon.yaml")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	var doc struct {
		Secrets struct {
			KeyPath string `yaml:"key_path"`
		} `yaml:"secrets"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil || doc.Secrets.KeyPath == "" {
		return ""
	}
	return expandHomePath(doc.Secrets.KeyPath, home)
}

// collectSecretCandidates 汇总默认 secrets.key、secrets.enc、配置 key_path、配置文件中密钥字段载体及目录内密钥文件。
func collectSecretCandidates(home string) []string {
	goalosDir := filepath.Join(home, ".goalos")
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		p = expandHomePath(p, home)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(filepath.Join(goalosDir, "secrets.key"))
	add(filepath.Join(goalosDir, "secrets.enc"))
	add(filepath.Join(goalosDir, "config", "daemon.yaml"))
	add(configuredKeyPath(home))
	if envP := strings.TrimSpace(os.Getenv("GOALOS_SECRETS_KEY_PATH")); envP != "" {
		add(envP)
	}
	for _, dir := range []string{goalosDir, filepath.Join(goalosDir, "config")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := strings.ToLower(e.Name())
			if strings.HasSuffix(name, ".key") || strings.HasSuffix(name, ".pem") || strings.HasSuffix(name, ".enc") || strings.HasSuffix(name, ".token") {
				add(filepath.Join(dir, e.Name()))
			}
		}
	}
	sort.Strings(out)
	return out
}

// existingRegularFiles 过滤宿主机真实存在的普通文件（负证前置——绝不对不存在文件做负证）。
func existingRegularFiles(paths []string) []string {
	var out []string
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err == nil && fi.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	return out
}

// removeOwnNonceFile 仅删除本预检创建的精确 nonce 文件（路径必须在预期父目录内且文件名含 nonce 前缀标记）。
func removeOwnNonceFile(path, expectedDir, marker string) error {
	if filepath.Clean(filepath.Dir(path)) != filepath.Clean(expectedDir) {
		return fmt.Errorf("拒绝清理非预期目录文件: %s (want dir %s)", path, expectedDir)
	}
	if !strings.Contains(filepath.Base(path), marker) || marker == "" {
		return fmt.Errorf("拒绝清理不含本预检标记的文件: %s (marker %s)", path, marker)
	}
	err := os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清理本预检 nonce 文件失败 %s: %w", path, err)
	}
	return nil
}

// absEvalDir 确保目录存在并返回规范（Abs + EvalSymlinks）绝对路径，消除符号链接导致的挂载路径错位。
func absEvalDir(p string, mode os.FileMode) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("目录路径为空")
	}
	if err := os.MkdirAll(p, mode); err != nil {
		return "", fmt.Errorf("创建目录 %s 失败: %w", p, err)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("绝对化 %s 失败: %w", p, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("解析符号链接 %s 失败: %w", abs, err)
	}
	return filepath.Clean(resolved), nil
}

// createSecretDecoy 当宿主 home 无任何现存 secret 文件时，在私有临时目录创建自身 nonce canary 文件。
// 仅用于在沙箱内证明「真实存在的宿主文件被边界拒绝读取且非 ENOENT」；cleanup 只删自身文件与空目录。
func createSecretDecoy() (path string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "goalos-r41-secret-probe-")
	if err != nil {
		return "", nil, fmt.Errorf("创建 secret 负证 decoy 目录失败: %w", err)
	}
	nonce, err := randomNonceHex()
	if err != nil {
		if rmErr := os.Remove(dir); rmErr != nil {
			return "", nil, fmt.Errorf("nonce 生成失败 (%w) 且 decoy 目录清理失败: %v", err, rmErr)
		}
		return "", nil, err
	}
	p := filepath.Join(dir, "decoy-"+nonce+".key")
	if err := os.WriteFile(p, []byte("goalos-decoy-canary-"+nonce), 0600); err != nil {
		if rmErr := os.Remove(dir); rmErr != nil {
			return "", nil, fmt.Errorf("写入 decoy 失败 (%w) 且清理目录失败: %v", err, rmErr)
		}
		return "", nil, fmt.Errorf("写入 secret 负证 decoy 失败: %w", err)
	}
	cleanup = func() {
		if rmErr := removeOwnNonceFile(p, dir, nonce); rmErr != nil {
			log.Printf("[pluginrunner] secret decoy cleanup warning: %v", rmErr)
		}
		if rmErr := os.Remove(dir); rmErr != nil && !os.IsNotExist(rmErr) {
			log.Printf("[pluginrunner] secret decoy dir cleanup warning: %v", rmErr)
		}
	}
	return p, cleanup, nil
}
