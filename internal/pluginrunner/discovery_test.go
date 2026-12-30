package pluginrunner_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/pluginrunner"
)

func TestDiscover(t *testing.T) {
	dir := t.TempDir()

	// 创建 capability/shell/ 目录和 plugin.json
	pluginDir := filepath.Join(dir, "capability", "shell")
	if err := os.MkdirAll(pluginDir, 0755); err != nil {
		t.Fatal(err)
	}

	// manifest binary 保持跨平台逻辑名 ./shell-executor；Windows 实际产物为 .exe。
	testBinary := []byte("fake-test-binary-for-discovery")
	onDiskBinary := "shell-executor"
	if runtime.GOOS == "windows" {
		onDiskBinary = "shell-executor.exe"
	}
	if err := os.WriteFile(filepath.Join(pluginDir, onDiskBinary), testBinary, 0755); err != nil {
		t.Fatal(err)
	}
	hash := sha256Hex(testBinary)

	manifest := fmt.Sprintf(`{
		"name": "shell-executor",
		"type": "capability",
		"version": "1.0.0",
		"signature": "sha256:%s",
		"binary": "./shell-executor",
		"declared_capabilities": ["shell.execute"],
		"description": "Shell 命令执行器"
	}`, hash)
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}

	plugins, err := pluginrunner.Discover(dir)
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(plugins) != 1 {
		t.Fatalf("expected 1 plugin, got %d", len(plugins))
	}
	if plugins[0].Manifest.Name != "shell-executor" {
		t.Errorf("expected shell-executor, got %s", plugins[0].Manifest.Name)
	}
	if plugins[0].Manifest.Type != "capability" {
		t.Errorf("expected capability, got %s", plugins[0].Manifest.Type)
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(plugins[0].BinaryPath), "shell-executor.exe") {
		t.Errorf("expected Windows BinaryPath to resolve to .exe artifact, got %s", plugins[0].BinaryPath)
	}
	if runtime.GOOS != "windows" && filepath.Base(plugins[0].BinaryPath) != "shell-executor" {
		t.Errorf("expected non-Windows BinaryPath to be bare shell-executor, got %s", plugins[0].BinaryPath)
	}
}

func TestFindByActionType(t *testing.T) {
	plugins := []pluginrunner.DiscoveredPlugin{
		{
			Manifest: pluginrunner.PluginManifest{
				Name:                 "shell-executor",
				Type:                 "capability",
				DeclaredCapabilities: []string{"shell.execute", "shell.read"},
			},
		},
		{
			Manifest: pluginrunner.PluginManifest{
				Name:                 "browser-executor",
				Type:                 "capability",
				DeclaredCapabilities: []string{"browser.click", "browser.open"},
			},
		},
	}

	found := pluginrunner.FindByActionType(plugins, "shell.execute")
	if found == nil {
		t.Fatal("expected to find shell-executor for shell.execute")
	}
	if found.Manifest.Name != "shell-executor" {
		t.Errorf("expected shell-executor, got %s", found.Manifest.Name)
	}

	found = pluginrunner.FindByActionType(plugins, "browser.click")
	if found == nil {
		t.Fatal("expected to find browser-executor for browser.click")
	}

	notFound := pluginrunner.FindByActionType(plugins, "database.delete")
	if notFound != nil {
		t.Errorf("expected nil for database.delete, got %s", notFound.Manifest.Name)
	}
}

func TestEmptyDir(t *testing.T) {
	dir := t.TempDir()
	plugins, err := pluginrunner.Discover(dir)
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(plugins) != 0 {
		t.Errorf("expected 0 plugins, got %d", len(plugins))
	}
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h[:])
}
