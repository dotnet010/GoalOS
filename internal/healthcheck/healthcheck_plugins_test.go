package healthcheck

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/config"
	"github.com/goalos/goalos/internal/pluginrunner"
)

// layer: contract, lane: routine（启动自检插件契约：不篡改 manifest、具体失败原因、零有效插件拒绝）。

type hcPluginSpec struct {
	manifestBinary string
	onDiskName     string
	binData        []byte
	skipBinary     bool
	skipManifest   bool
	rawManifest    []byte
	signature      string
	publicKey      string
}

func isolateHealthcheckHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".goalos"), 0755); err != nil {
		t.Fatal(err)
	}
	return home
}

func writeHCPluginFixture(t *testing.T, root, typ, name string, spec hcPluginSpec) string {
	t.Helper()
	dir := filepath.Join(root, typ, name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir plugin fixture: %v", err)
	}
	if !spec.skipManifest {
		var content []byte
		if spec.rawManifest != nil {
			content = spec.rawManifest
		} else {
			sig := spec.signature
			if sig == "" && spec.onDiskName != "" {
				sum := sha256.Sum256(spec.binData)
				sig = "sha256:" + hex.EncodeToString(sum[:])
			}
			m := map[string]any{
				"name":                 name,
				"type":                 typ,
				"version":              "1.0.0",
				"binary":               spec.manifestBinary,
				"signature":            sig,
				"declared_capabilities": []string{"shell.execute"},
			}
			if spec.publicKey != "" {
				m["public_key"] = spec.publicKey
			}
			var err error
			content, err = json.MarshalIndent(m, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin.json"), content, 0644); err != nil {
			t.Fatalf("write plugin.json: %v", err)
		}
	}
	if !spec.skipBinary && spec.onDiskName != "" {
		if err := os.WriteFile(filepath.Join(dir, spec.onDiskName), spec.binData, 0755); err != nil {
			t.Fatalf("write plugin binary: %v", err)
		}
	}
	return dir
}

func pluginResultsOnly(results []Result) []Result {
	var out []Result
	for _, r := range results {
		if strings.HasPrefix(r.Name, "插件") {
			out = append(out, r)
		}
	}
	return out
}

func hasFailedPluginResultWith(results []Result, substr string) bool {
	for _, r := range pluginResultsOnly(results) {
		if !r.Passed && strings.Contains(r.Message, substr) {
			return true
		}
	}
	return false
}

func TestHealthcheck_BadSignatureNeverRewritesManifest(t *testing.T) {
	t.Run("direct path match proves no auto rewrite", func(t *testing.T) {
		isolateHealthcheckHome(t)
		root := filepath.Join(t.TempDir(), "plugins")
		badBin := []byte("tampered-binary-at-direct-manifest-path")
		spec := hcPluginSpec{
			manifestBinary: "./plugin-websearch",
			onDiskName:     "plugin-websearch",
			binData:        badBin,
			signature:      "sha256:3333333333333333333333333333333333333333333333333333333333333333",
		}
		writeHCPluginFixture(t, root, "capability", "websearch", spec)
		if runtime.GOOS == "windows" {
			// Also place the tampered bytes at .exe so fixed Windows resolution checks the same bad signature.
			if err := os.WriteFile(filepath.Join(root, "capability", "websearch", "plugin-websearch.exe"), badBin, 0755); err != nil {
				t.Fatal(err)
			}
		}
		manifestPath := filepath.Join(root, "capability", "websearch", "plugin.json")
		before, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		results := RunAll(config.Default(), root)
		if !hasFailedPluginResultWith(results, "signature mismatch") {
			t.Errorf("expected failed signature mismatch result, got %+v", pluginResultsOnly(results))
		}
		after, readErr := os.ReadFile(manifestPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(before) != string(after) {
			t.Errorf("healthcheck auto-rewrote bad signature in plugin.json (forbidden)")
		}
	})

	for _, layout := range []string{"plugins-root", "type-dir-as-main-passes"} {
		t.Run(layout, func(t *testing.T) {
			isolateHealthcheckHome(t)
			root := filepath.Join(t.TempDir(), "plugins")
			spec := hcPluginSpec{
				manifestBinary: "./plugin-websearch",
				onDiskName:     "plugin-websearch",
				binData:        []byte("tampered-plugin-binary"),
				signature:      "sha256:1111111111111111111111111111111111111111111111111111111111111111",
			}
			if runtime.GOOS == "windows" {
				spec.onDiskName = "plugin-websearch.exe"
			}
			writeHCPluginFixture(t, root, "capability", "websearch", spec)
			manifestPath := filepath.Join(root, "capability", "websearch", "plugin.json")
			before, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}

			scanTarget := root
			if layout == "type-dir-as-main-passes" {
				scanTarget = filepath.Join(root, "capability")
			}

			results := checkPluginSignatures(scanTarget)
			if !hasFailedPluginResultWith(results, "signature mismatch") {
				t.Errorf("expected failed plugin signature result with specific reason 'signature mismatch', got %+v", results)
			}
			for _, r := range results {
				if r.CanAutoFix {
					t.Errorf("signature check must NOT advertise auto-fix rewriting plugin.json: %+v", r)
				}
			}

			cfg := config.Default()
			all := RunAll(cfg, scanTarget)
			if !hasFailedPluginResultWith(all, "signature mismatch") {
				t.Errorf("RunAll must report bad signature failure, got %+v", pluginResultsOnly(all))
			}
			after, readErr := os.ReadFile(manifestPath)
			if readErr != nil {
				t.Fatalf("read manifest after healthcheck: %v", readErr)
			}
			if string(before) != string(after) {
				t.Errorf("healthcheck rewrote plugin.json (forbidden):\nbefore=%s\nafter=%s", before, after)
			}
		})
	}
}

func TestHealthcheck_MissingBinaryAndManifestFailures(t *testing.T) {
	t.Run("missing binary with extensionless bait on windows", func(t *testing.T) {
		isolateHealthcheckHome(t)
		root := filepath.Join(t.TempDir(), "plugins")
		spec := hcPluginSpec{
			manifestBinary: "./plugin-shell",
			onDiskName:     "plugin-shell",
			binData:        []byte("bait-binary-content"),
			skipBinary:     false,
		}
		if runtime.GOOS == "windows" {
			// Only extensionless bait exists; real plugin-shell.exe is missing.
			spec.onDiskName = "plugin-shell"
		} else {
			// Non-Windows missing bare binary: extensionless file IS the real binary, so put .exe only.
			spec.onDiskName = "plugin-shell.exe"
		}
		writeHCPluginFixture(t, root, "capability", "shell-executor", spec)
		results := RunAll(config.Default(), root)
		if !hasFailedPluginResultWith(results, "binary not found") {
			t.Errorf("expected specific binary not found failure, got %+v", pluginResultsOnly(results))
		}
	})

	t.Run("plugin dir without manifest and corrupt manifest and missing fields", func(t *testing.T) {
		isolateHealthcheckHome(t)
		root := filepath.Join(t.TempDir(), "plugins")
		// Candidate plugin directory without plugin.json.
		if err := os.MkdirAll(filepath.Join(root, "capability", "no-manifest"), 0755); err != nil {
			t.Fatal(err)
		}
		writeHCPluginFixture(t, root, "capability", "corrupt", hcPluginSpec{
			manifestBinary: "./plugin-shell", onDiskName: "plugin-shell", binData: []byte("x"),
			rawManifest: []byte("{broken-json"),
		})
		writeHCPluginFixture(t, root, "capability", "no-signature", hcPluginSpec{
			manifestBinary: "./plugin-shell", onDiskName: "plugin-shell", binData: []byte("y"),
			rawManifest: []byte(`{"name":"no-signature","type":"capability","binary":"./plugin-shell"}`),
		})

		results := RunAll(config.Default(), root)
		if !hasFailedPluginResultWith(results, "manifest read failed") {
			t.Errorf("expected manifest read failed reason for missing plugin.json, got %+v", pluginResultsOnly(results))
		}
		if !hasFailedPluginResultWith(results, "manifest parse failed") {
			t.Errorf("expected manifest parse failed reason for corrupt json, got %+v", pluginResultsOnly(results))
		}
		if !hasFailedPluginResultWith(results, "signature") {
			t.Errorf("expected missing signature failure reason, got %+v", pluginResultsOnly(results))
		}
		for _, r := range pluginResultsOnly(results) {
			if !r.Passed && r.CanAutoFix {
				t.Errorf("failed plugin check must not be auto-fixable by rewriting manifest: %+v", r)
			}
		}
	})
}

func TestHealthcheck_ZeroValidPluginsFails(t *testing.T) {
	isolateHealthcheckHome(t)
	t.Run("type directories exist but hold zero plugins", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		for _, typ := range []string{"capability", "agent", "channel"} {
			if err := os.MkdirAll(filepath.Join(root, typ), 0755); err != nil {
				t.Fatal(err)
			}
		}
		// Both a plugins root and main.go's capability path must fail with zero valid plugins.
		for _, target := range []string{root, filepath.Join(root, "capability")} {
			results := RunAll(config.Default(), target)
			if !HasErrors(results) {
				t.Errorf("HasErrors must be true for zero plugins at %s", target)
			}
			if !hasFailedPluginResultWith(results, "未发现插件") && !hasFailedPluginResultWith(results, "zero valid plugins") {
				t.Errorf("expected specific zero-plugins reason at %s, got %+v", target, pluginResultsOnly(results))
			}
		}
	})

	t.Run("candidates exist but none pass signature verification", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		writeHCPluginFixture(t, root, "capability", "bad1", hcPluginSpec{
			manifestBinary: "./b1", onDiskName: "b1", binData: []byte("b1data"), signature: "sha256:deadbeef",
		})
		results := RunAll(config.Default(), root)
		if !HasErrors(results) {
			t.Fatal("HasErrors must be true when zero valid plugins")
		}
		if !hasFailedPluginResultWith(results, "zero valid plugins") {
			t.Errorf("expected zero valid plugins summary reason, got %+v", pluginResultsOnly(results))
		}
	})
}

func TestHealthcheck_ValidPluginsPassAndDiscoverAgrees(t *testing.T) {
	isolateHealthcheckHome(t)
	root := filepath.Join(t.TempDir(), "plugins")

	shellBin := []byte("valid-shell-plugin-binary")
	shellOnDisk := "plugin-shell"
	if runtime.GOOS == "windows" {
		shellOnDisk += ".exe"
	}
	shellManifest := filepath.Join(root, "capability", "shell-executor", "plugin.json")
	writeHCPluginFixture(t, root, "capability", "shell-executor", hcPluginSpec{
		manifestBinary: "./plugin-shell", onDiskName: shellOnDisk, binData: shellBin,
	})

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	webBin := []byte("valid-websearch-plugin-binary")
	webOnDisk := "plugin-websearch"
	if runtime.GOOS == "windows" {
		webOnDisk += ".exe"
	}
	webSig := "ed25519:" + hex.EncodeToString(ed25519.Sign(priv, webBin))
	webManifest := filepath.Join(root, "capability", "websearch", "plugin.json")
	writeHCPluginFixture(t, root, "capability", "websearch", hcPluginSpec{
		manifestBinary: "./plugin-websearch", onDiskName: webOnDisk, binData: webBin,
		signature: webSig, publicKey: base64.RawURLEncoding.EncodeToString(pub),
	})

	shellBefore, _ := os.ReadFile(shellManifest)
	webBefore, _ := os.ReadFile(webManifest)

	cfg := config.Default()
	cfg.LLM.Model = "healthcheck-test-model"
	cfg.LLM.APIKey = "fake-healthcheck-key"
	cfg.LLM.BaseURL = "" // skips external HTTP connectivity; keeps LLM config check passing without network.
	results := RunAll(cfg, root)
	for _, r := range results {
		if !r.Passed {
			t.Errorf("unexpected healthcheck failure on valid plugins: name=%s msg=%s", r.Name, r.Message)
		}
	}

	shellAfter, _ := os.ReadFile(shellManifest)
	webAfter, _ := os.ReadFile(webManifest)
	if string(shellBefore) != string(shellAfter) || string(webBefore) != string(webAfter) {
		t.Fatal("valid manifests must not be modified by healthcheck")
	}

	discovered, err := pluginrunner.Discover(root)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(discovered) != 2 {
		t.Fatalf("expected Discover to agree with 2 valid plugins, got %d", len(discovered))
	}
}
