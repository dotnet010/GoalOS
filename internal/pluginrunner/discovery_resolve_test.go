package pluginrunner_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/pluginrunner"
)

// layer: contract, lane: routine（进程内文件夹具 + Discover，无外部进程/管理员/网络）。

func writeDiscoveryFixture(t *testing.T, root, typ, dirName, manifestBinary string, sigData []byte) string {
	t.Helper()
	dir := filepath.Join(root, typ, dirName)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir fixture: %v", err)
	}
	sum := sha256.Sum256(sigData)
	manifest := map[string]any{
		"name":                  dirName,
		"type":                  typ,
		"version":               "1.0.0",
		"signature":             "sha256:" + hex.EncodeToString(sum[:]),
		"binary":                manifestBinary,
		"declared_capabilities": []string{"shell.execute"},
		"description":           "discovery resolution fixture",
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), data, 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return dir
}

func TestDiscover_PlatformBinaryResolution(t *testing.T) {
	exeBytes := []byte("windows-plugin-exe-payload")
	baitBytes := []byte("extensionless-bait-payload")
	bareBytes := []byte("linux-bare-plugin-payload")

	t.Run("windows logical extensionless binary discovers real .exe", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("host Discover uses runtime.GOOS=.exe semantics only on Windows")
		}
		root := t.TempDir()
		dir := writeDiscoveryFixture(t, root, "capability", "shell-executor", "./plugin-shell", exeBytes)
		if err := os.WriteFile(filepath.Join(dir, "plugin-shell.exe"), exeBytes, 0755); err != nil {
			t.Fatal(err)
		}
		plugins, err := pluginrunner.Discover(root)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if len(plugins) != 1 {
			t.Fatalf("expected 1 discovered plugin on Windows when plugin-shell.exe exists and manifest binary is extensionless, got %d", len(plugins))
		}
		if !strings.HasSuffix(strings.ToLower(plugins[0].BinaryPath), "plugin-shell.exe") {
			t.Errorf("discovered BinaryPath must be the .exe binary, got %s", plugins[0].BinaryPath)
		}
	})

	t.Run("windows never falls back to extensionless bait", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows bait semantics asserted on Windows host")
		}
		root := t.TempDir()
		// Manifest signature matches the extensionless bait bytes — if loader falls back to bait it accepts.
		dir := writeDiscoveryFixture(t, root, "capability", "shell-executor", "./plugin-shell", baitBytes)
		if err := os.WriteFile(filepath.Join(dir, "plugin-shell"), baitBytes, 0755); err != nil {
			t.Fatal(err)
		}
		plugins, err := pluginrunner.Discover(root)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if len(plugins) != 0 {
			t.Fatalf("Windows loader must NOT fall back to extensionless bait; discovered %d plugins (path=%s)", len(plugins), plugins[0].BinaryPath)
		}
	})

	t.Run("non-windows uses bare binary and never .exe sibling", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("non-Windows bare semantics asserted on non-Windows host")
		}
		root := t.TempDir()
		dir := writeDiscoveryFixture(t, root, "capability", "shell-executor", "./plugin-shell", bareBytes)
		if err := os.WriteFile(filepath.Join(dir, "plugin-shell"), bareBytes, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin-shell.exe"), exeBytes, 0755); err != nil {
			t.Fatal(err)
		}
		plugins, err := pluginrunner.Discover(root)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if len(plugins) != 1 || plugins[0].BinaryPath != filepath.Join(dir, "plugin-shell") {
			t.Fatalf("non-Windows must resolve bare plugin-shell, got %+v", plugins)
		}

		onlyExeRoot := t.TempDir()
		onlyDir := writeDiscoveryFixture(t, onlyExeRoot, "capability", "shell-executor", "./plugin-shell", exeBytes)
		if err := os.WriteFile(filepath.Join(onlyDir, "plugin-shell.exe"), exeBytes, 0755); err != nil {
			t.Fatal(err)
		}
		onlyExePlugins, err := pluginrunner.Discover(onlyExeRoot)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if len(onlyExePlugins) != 0 {
			t.Fatalf("non-Windows must not load .exe-only binary, got %d", len(onlyExePlugins))
		}
	})
}

func TestDiscover_RejectsEscapingBinaryAndNonRegularFile(t *testing.T) {
	data := []byte("payload-for-path-safety")
	root := t.TempDir()
	outsideDir := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outsideDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "payload"), data, 0755); err != nil {
		t.Fatal(err)
	}
	// Relative path from root/capability/escaping to outsideDir/payload via filepath.Rel.
	escDir := writeDiscoveryFixture(t, root, "capability", "escaping", "placeholder", data)
	rel, err := filepath.Rel(escDir, filepath.Join(outsideDir, "payload"))
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(escDir, "plugin.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["binary"] = rel
	updated, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, updated, 0644); err != nil {
		t.Fatal(err)
	}

	dirAsBin := writeDiscoveryFixture(t, root, "capability", "dir-binary", "./payload-dir", data)
	if err := os.Mkdir(filepath.Join(dirAsBin, "payload-dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirAsBin, "payload-dir", "inner"), data, 0644); err != nil {
		t.Fatal(err)
	}

	plugins, err := pluginrunner.Discover(root)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	for _, p := range plugins {
		if p.Manifest.Name == "escaping" || p.Manifest.Name == "dir-binary" {
			t.Errorf("unsafe or non-regular plugin binary accepted: name=%s path=%s (%s)",
				p.Manifest.Name, p.BinaryPath, fmt.Sprint(p.Manifest.Binary))
		}
	}
}
