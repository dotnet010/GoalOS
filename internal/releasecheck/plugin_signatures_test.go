package releasecheck

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// layer: release（金字塔第6层发布就绪）, lane: routine（纯临时目录夹具，无外部依赖）。

func writeRCPlugin(t *testing.T, root, name, binField, onDiskName string, binData []byte) (string, string) {
	t.Helper()
	dir := filepath.Join(root, "capability", name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binData)
	m := map[string]any{
		"name":      name,
		"type":      "capability",
		"version":   "1.0.0",
		"binary":    binField,
		"signature": "sha256:" + hex.EncodeToString(sum[:]),
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mp := filepath.Join(dir, "plugin.json")
	if err := os.WriteFile(mp, data, 0644); err != nil {
		t.Fatal(err)
	}
	if onDiskName != "" {
		if err := os.WriteFile(filepath.Join(dir, onDiskName), binData, 0755); err != nil {
			t.Fatal(err)
		}
	}
	return mp, dir
}

func TestReleaseCheckPluginSignatures_FailClosed(t *testing.T) {
	hostBin := "plugin-shell"
	if runtime.GOOS == "windows" {
		hostBin += ".exe"
	}

	t.Run("valid signed plugin passes", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		writeRCPlugin(t, root, "shell-executor", "./plugin-shell", hostBin, []byte("rc-valid-binary"))
		res := checkPluginSignatures(root)
		if !res.Passed {
			t.Fatalf("valid plugin should pass signature check: %s", res.Detail)
		}
	})

	t.Run("bad signature fails and does not rewrite manifest", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		mp, _ := writeRCPlugin(t, root, "shell-executor", "./plugin-shell", hostBin, []byte("rc-tampered-binary"))
		// Overwrite manifest with wrong signature.
		m := map[string]any{"name": "shell-executor", "type": "capability", "binary": "./plugin-shell",
			"signature": "sha256:2222222222222222222222222222222222222222222222222222222222222222"}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mp, raw, 0644); err != nil {
			t.Fatal(err)
		}
		res := checkPluginSignatures(root)
		if res.Passed || !strings.Contains(res.Detail, "signature mismatch") {
			t.Errorf("expected signature mismatch failure, got %+v", res)
		}
		after, err := os.ReadFile(mp)
		if err != nil || string(after) != string(raw) {
			t.Errorf("releasecheck must never modify plugin.json (err=%v)", err)
		}
	})

	t.Run("missing binary fails with binary not found reason", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		writeRCPlugin(t, root, "shell-executor", "./plugin-shell", "", []byte("unused"))
		res := checkPluginSignatures(root)
		if res.Passed || !strings.Contains(res.Detail, "binary not found") {
			t.Errorf("expected binary not found failure, got %+v", res)
		}
	})

	t.Run("windows resolution does not accept extensionless bait or double suffix", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		mp, dir := writeRCPlugin(t, root, "shell-executor", "./plugin-shell", "", []byte("unused"))
		raw, err := os.ReadFile(mp)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		// Write extensionless bait matching manifest hash.
		bait := []byte("bait-for-releasecheck")
		sum := sha256.Sum256(bait)
		m["signature"] = "sha256:" + hex.EncodeToString(sum[:])
		updated, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mp, updated, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin-shell"), bait, 0755); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			res := checkPluginSignatures(root)
			if res.Passed {
				t.Errorf("releasecheck on Windows must not accept extensionless bait: %+v", res)
			}
		} else {
			res := checkPluginSignatures(root)
			if !res.Passed {
				t.Errorf("releasecheck on non-Windows should accept valid bare binary: %s", res.Detail)
			}
		}
	})

	t.Run("missing name fails with field reason", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		mp, _ := writeRCPlugin(t, root, "shell-executor", "./plugin-shell", hostBin, []byte("signed-binary"))
		raw, err := os.ReadFile(mp)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "name")
		updated, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mp, updated, 0644); err != nil {
			t.Fatal(err)
		}
		res := checkPluginSignatures(root)
		if res.Passed || !strings.Contains(res.Detail, "manifest missing field") || !strings.Contains(res.Detail, `name=""`) {
			t.Errorf("missing name must fail with field reason, got %+v", res)
		}
	})

	t.Run("missing type fails with field reason", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		mp, _ := writeRCPlugin(t, root, "shell-executor", "./plugin-shell", hostBin, []byte("signed-binary"))
		raw, err := os.ReadFile(mp)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "type")
		updated, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mp, updated, 0644); err != nil {
			t.Fatal(err)
		}
		res := checkPluginSignatures(root)
		if res.Passed || !strings.Contains(res.Detail, "manifest missing field") || !strings.Contains(res.Detail, `type=""`) {
			t.Errorf("missing type must fail with field reason, got %+v", res)
		}
	})

	t.Run("corrupt manifest and missing signature and missing binary field fail closed", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		corruptDir := filepath.Join(root, "capability", "corrupt")
		if err := os.MkdirAll(corruptDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(corruptDir, "plugin.json"), []byte("{bad-json"), 0644); err != nil {
			t.Fatal(err)
		}
		writeRCPlugin(t, root, "nosig", "./plugin-shell", hostBin, []byte("b"))
		noSigPath := filepath.Join(root, "capability", "nosig", "plugin.json")
		if err := os.WriteFile(noSigPath, []byte(`{"name":"nosig","binary":"./plugin-shell"}`), 0644); err != nil {
			t.Fatal(err)
		}
		writeRCPlugin(t, root, "nobin", "", hostBin, []byte("c"))

		res := checkPluginSignatures(root)
		if res.Passed {
			t.Fatalf("invalid manifests must fail closed: %+v", res)
		}
		for _, want := range []string{"manifest parse failed", "signature", "binary"} {
			if !strings.Contains(res.Detail, want) {
				t.Errorf("Detail missing reason token %q:\n%s", want, res.Detail)
			}
		}
	})

	t.Run("plugin directory missing plugin.json fails closed", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		writeRCPlugin(t, root, "valid-one", "./plugin-shell", hostBin, []byte("valid-bin"))
		if err := os.MkdirAll(filepath.Join(root, "capability", "orphan-dir"), 0755); err != nil {
			t.Fatal(err)
		}
		res := checkPluginSignatures(root)
		if res.Passed || !strings.Contains(res.Detail, "manifest") {
			t.Errorf("plugin dir without plugin.json must fail with manifest reason, got %+v", res)
		}
	})

	t.Run("zero manifests fails closed", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		if err := os.MkdirAll(filepath.Join(root, "capability"), 0755); err != nil {
			t.Fatal(err)
		}
		res := checkPluginSignatures(root)
		if res.Passed {
			t.Errorf("zero plugin manifests must not pass release signature readiness: %+v", res)
		}
	})
}
