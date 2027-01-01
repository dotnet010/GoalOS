// update_plugin_signatures.go — CI 插件签名更新工具（跨平台、fail-closed）。
//
// 动机: docker-publish 的 bash+jq 步骤在 Linux 可用；Windows 每日构建的
// PowerShell 等价实现静默失效。统一为 go run 工具（仅依赖标准库，任意工作目录可运行）。
//
// 行为: 支持 -root（默认 bin/plugins，避免改写源清单）与 -goos（默认宿主 runtime.GOOS）。遍历全部插件类型
// （capability/agent/channel）与候选插件目录，先全量读取/解析 manifest 并按目标 GOOS 解析
// 最终二进制（Windows 用 .exe 且不回落扩展名诱饵；非 Windows 用裸名；IsLocal 且常规文件），
// 计算产物实际 SHA-256 回写 signature（保留 binary 等其余 manifest 字段不变）。
// 任一 manifest/读取/解析/缺失二进制/写入/签名问题 → 非零退出，绝不静默接受部分成功；
// 校验阶段有任何错误时不写入任何 manifest。
package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// writeManifestFile 写入钩子（测试可注入写入错误验证 fail-closed；生产恒为 os.WriteFile）。
var writeManifestFile = os.WriteFile

type signatureUpdateItem struct {
	manifestPath string
	content      []byte
	signature    string
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "update_plugin_signatures: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fset := flag.NewFlagSet("update_plugin_signatures", flag.ContinueOnError)
	root := fset.String("root", "bin/plugins", "signed artifact plugins root directory or plugin type directory")
	goos := fset.String("goos", runtime.GOOS, "target GOOS for binary resolution (windows resolves .exe)")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if fset.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fset.Args())
	}
	if *goos == "" {
		return fmt.Errorf("-goos must not be empty")
	}
	return updateSignatures(*root, *goos)
}

func isPluginTypeDirName(name string) bool {
	switch name {
	case "capability", "agent", "channel":
		return true
	default:
		return false
	}
}

// collectSignerPluginDirs 枚举全部插件类型下的插件子目录，并兼容直接以类型目录（如 plugins/capability）
// 作为 -root 的用法。任何已知类型子目录或候选插件子目录都是候选对象（缺失 plugin.json 视为错误而非跳过）。
func collectSignerPluginDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read root directory: %w", err)
	}
	seen := map[string]bool{}
	var dirs []string
	add := func(p string) {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			dirs = append(dirs, clean)
		}
	}
	var typeReadErrs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if isPluginTypeDirName(e.Name()) {
			typeDir := filepath.Join(root, e.Name())
			subEntries, subErr := os.ReadDir(typeDir)
			if subErr != nil {
				typeReadErrs = append(typeReadErrs, fmt.Sprintf("read plugin type dir %s: %v", typeDir, subErr))
				continue
			}
			for _, se := range subEntries {
				if se.IsDir() {
					add(filepath.Join(typeDir, se.Name()))
				}
			}
			continue
		}
		add(filepath.Join(root, e.Name()))
	}
	sort.Strings(dirs)
	if len(typeReadErrs) > 0 {
		return dirs, fmt.Errorf("plugin type directory read failure: %s", strings.Join(typeReadErrs, "; "))
	}
	return dirs, nil
}

// resolveSignerBinary 按目标 GOOS 解析插件二进制：Windows 仅找 .exe（不重复追加、不回落裸名诱饵）；
// 非 Windows 仅找裸名（不回落 .exe）。要求路径 local 不逃逸且目标为常规文件。
func resolveSignerBinary(pluginDir, binary, goos string) (string, error) {
	if binary == "" {
		return "", fmt.Errorf("binary field is empty")
	}
	if goos == "" {
		return "", fmt.Errorf("target goos is empty for binary resolution")
	}
	normSlash := strings.ReplaceAll(binary, "\\", "/")
	cleanSlash := path.Clean(normSlash)
	if cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") || !filepath.IsLocal(filepath.FromSlash(cleanSlash)) {
		return "", fmt.Errorf("binary path is not local: %q", binary)
	}
	if len(cleanSlash) >= 2 && cleanSlash[1] == ':' {
		return "", fmt.Errorf("binary path has volume prefix (not local): %q", binary)
	}
	cleanBin := filepath.FromSlash(cleanSlash)
	if goos == "windows" && !strings.HasSuffix(strings.ToLower(cleanBin), ".exe") {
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
		return "", fmt.Errorf("binary stat failed: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("binary is not a regular file: %s", candidate)
	}
	return candidate, nil
}

func updateSignatures(root, goos string) error {
	if root == "" {
		return fmt.Errorf("-root must not be empty")
	}
	if goos == "" {
		return fmt.Errorf("-goos must not be empty")
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("root directory %s: %w", root, err)
	}
	if !rootInfo.IsDir() {
		return fmt.Errorf("root path is not a directory: %s", root)
	}

	dirs, dirErr := collectSignerPluginDirs(root)
	if len(dirs) == 0 && dirErr == nil {
		return fmt.Errorf("no plugin manifests found under root %s", root)
	}

	problems := []string{}
	if dirErr != nil {
		problems = append(problems, dirErr.Error())
	}

	// Phase 1: 全量读取、解析、二进制解析与签名校验——有任何问题不写入任何 manifest。
	items := make([]signatureUpdateItem, 0, len(dirs))
	for _, dir := range dirs {
		manifestPath := filepath.Join(dir, "plugin.json")
		data, readErr := os.ReadFile(manifestPath)
		if readErr != nil {
			problems = append(problems, fmt.Sprintf("%s: manifest read failed: %v", manifestPath, readErr))
			continue
		}
		m := map[string]any{}
		if parseErr := json.Unmarshal(data, &m); parseErr != nil || m == nil {
			problems = append(problems, fmt.Sprintf("%s: manifest parse failed: %v (must be JSON object)", manifestPath, parseErr))
			continue
		}
		binaryField, ok := m["binary"].(string)
		if !ok || binaryField == "" {
			problems = append(problems, fmt.Sprintf("%s: missing binary field (or non-string/empty)", manifestPath))
			continue
		}
		binPath, binErr := resolveSignerBinary(dir, binaryField, goos)
		if binErr != nil {
			problems = append(problems, fmt.Sprintf("%s: binary resolution failed for %q (goos=%s): %v", manifestPath, binaryField, goos, binErr))
			continue
		}
		binData, binReadErr := os.ReadFile(binPath)
		if binReadErr != nil {
			problems = append(problems, fmt.Sprintf("%s: binary read failed %s: %v", manifestPath, binPath, binReadErr))
			continue
		}
		if len(binData) == 0 {
			problems = append(problems, fmt.Sprintf("%s: binary is empty (refuse to sign empty artifact): %s", manifestPath, binPath))
			continue
		}
		sig := fmt.Sprintf("sha256:%x", sha256.Sum256(binData))
		m["signature"] = sig
		out, marshalErr := json.MarshalIndent(m, "", "  ")
		if marshalErr != nil {
			problems = append(problems, fmt.Sprintf("%s: manifest serialize failed: %v", manifestPath, marshalErr))
			continue
		}
		items = append(items, signatureUpdateItem{manifestPath: manifestPath, content: out, signature: sig})
	}

	if len(problems) > 0 {
		return fmt.Errorf("%d plugin signature error(s); validation failed, no manifests written:\n%s",
			len(problems), strings.Join(problems, "\n"))
	}
	if len(items) == 0 {
		return fmt.Errorf("no plugin manifests updated under root %s", root)
	}

	// Phase 2: 写入全部已验证 manifest；任何写入失败汇总并非零退出，绝不静默成功。
	writeErrs := []string{}
	updated := 0
	for _, item := range items {
		if writeErr := writeManifestFile(item.manifestPath, item.content, 0644); writeErr != nil {
			writeErrs = append(writeErrs, fmt.Sprintf("%s: write failed: %v", item.manifestPath, writeErr))
			continue
		}
		updated++
		fmt.Printf("Updated %s -> %s\n", item.manifestPath, item.signature)
	}
	if len(writeErrs) > 0 || updated != len(items) {
		return fmt.Errorf("plugin signature write incomplete (%d/%d written; write failures=%d):\n%s",
			updated, len(items), len(writeErrs), strings.Join(writeErrs, "\n"))
	}
	return nil
}
