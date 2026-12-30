package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// layer: unit, lane: routine（零管理员/零账户/零 live 外部依赖；仅临时目录与子进程 go run）。

func signerTestGoBin() string {
	if p, err := exec.LookPath("go"); err == nil && p != "" {
		return p
	}
	return "go"
}

func runSignerCLI(t *testing.T, cwd string, args ...string) (string, error) {
	t.Helper()
	scriptPath, err := filepath.Abs("update_plugin_signatures.go")
	if err != nil {
		t.Fatalf("abs script path: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmdArgs := append([]string{"run", scriptPath}, args...)
	cmd := exec.CommandContext(ctx, signerTestGoBin(), cmdArgs...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, runErr := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("signer timed out: %v\n%s", ctx.Err(), out)
	}
	return string(out), runErr
}

func writeSignerManifest(t *testing.T, dir string, binaryField string) (string, []byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	m := map[string]any{
		"name":                  filepath.Base(dir),
		"type":                  filepath.Base(filepath.Dir(dir)),
		"version":               "1.0.0",
		"binary":                binaryField,
		"signature":             "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		"declared_capabilities": []string{"shell.execute"},
		"description":           "signer fixture",
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	p := filepath.Join(dir, "plugin.json")
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return p, data
}

func sha256String(data []byte) string {
	return "sha256:" + hexLower(sha256.Sum256(data))
}

func hexLower(sum [32]byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 64)
	for i, b := range sum {
		out[i*2] = digits[b>>4]
		out[i*2+1] = digits[b&0x0f]
	}
	return string(out)
}

func readSignerManifest(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest %s: %v", path, err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("parse manifest %s: %v", path, err)
	}
	return m
}

func TestUpdatePluginSignatures_RootGoosAndTypes(t *testing.T) {
	t.Run("windows signs exact exe bytes across capability agent channel and keeps logical binary", func(t *testing.T) {
		tmp := t.TempDir()
		root := filepath.Join(tmp, "stage", "plugins")
		cwd := filepath.Join(tmp, "caller-cwd")
		// Decoy under caller cwd proves -root is honored rather than hardcoded cwd/plugins/capability.
		decoyManifest, decoyOrig := writeSignerManifest(t, filepath.Join(cwd, "plugins", "capability", "decoy"), "./decoy-bin")
		if err := os.WriteFile(filepath.Join(cwd, "plugins", "capability", "decoy", "decoy-bin.exe"), []byte("decoy-exe"), 0755); err != nil {
			t.Fatalf("write decoy bin: %v", err)
		}

		shellDir := filepath.Join(root, "capability", "shell-executor")
		shellManifest, _ := writeSignerManifest(t, shellDir, "./plugin-shell")
		shellBytes := []byte("real-windows-shell-exe-bytes")
		if err := os.WriteFile(filepath.Join(shellDir, "plugin-shell.exe"), shellBytes, 0755); err != nil {
			t.Fatal(err)
		}
		// Extensionless bait must never be hashed or accepted as target binary.
		if err := os.WriteFile(filepath.Join(shellDir, "plugin-shell"), []byte("extensionless-bait-bytes"), 0755); err != nil {
			t.Fatal(err)
		}

		agentDir := filepath.Join(root, "agent", "researcher")
		agentManifest, _ := writeSignerManifest(t, agentDir, "./plugin-researcher")
		agentBytes := []byte("agent-exe-final-bytes")
		if err := os.WriteFile(filepath.Join(agentDir, "plugin-researcher.exe"), agentBytes, 0755); err != nil {
			t.Fatal(err)
		}

		channelDir := filepath.Join(root, "channel", "bridge")
		channelManifest, _ := writeSignerManifest(t, channelDir, "./plugin-bridge")
		channelBytes := []byte("channel-exe-final-bytes")
		if err := os.WriteFile(filepath.Join(channelDir, "plugin-bridge.exe"), channelBytes, 0755); err != nil {
			t.Fatal(err)
		}

		out, err := runSignerCLI(t, cwd, "-root", root, "-goos", "windows")
		if err != nil {
			t.Fatalf("expected exit 0 for valid staged plugins, got %v\n%s", err, out)
		}

		cases := []struct{ path, binField, want string }{
			{shellManifest, "./plugin-shell", sha256String(shellBytes)},
			{agentManifest, "./plugin-researcher", sha256String(agentBytes)},
			{channelManifest, "./plugin-bridge", sha256String(channelBytes)},
		}
		for _, tc := range cases {
			m := readSignerManifest(t, tc.path)
			if m["signature"] != tc.want {
				t.Errorf("%s signature = %v, want %s (exact final .exe bytes, never bait)", tc.path, m["signature"], tc.want)
			}
			if m["binary"] != tc.binField {
				t.Errorf("%s manifest binary was rewritten to %v, want logical %s", tc.path, m["binary"], tc.binField)
			}
			if _, ok := m["declared_capabilities"].([]any); !ok {
				t.Errorf("%s lost declared_capabilities field: %v", tc.path, m["declared_capabilities"])
			}
		}
		if after, readErr := os.ReadFile(decoyManifest); readErr != nil || string(after) != string(decoyOrig) {
			t.Errorf("decoy manifest outside -root was modified (err=%v)", readErr)
		}
	})

	t.Run("windows binary field already ending .exe is not double suffixed", func(t *testing.T) {
		tmp := t.TempDir()
		root := filepath.Join(tmp, "plugins")
		pdir := filepath.Join(root, "capability", "tool")
		manifest, _ := writeSignerManifest(t, pdir, "./custom-tool.exe")
		realBytes := []byte("custom-tool-real-exe")
		if err := os.WriteFile(filepath.Join(pdir, "custom-tool.exe"), realBytes, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "custom-tool.exe.exe"), []byte("double-suffix-bait"), 0755); err != nil {
			t.Fatal(err)
		}
		out, err := runSignerCLI(t, tmp, "-root", root, "-goos", "windows")
		if err != nil {
			t.Fatalf("expected exit 0, got %v\n%s", err, out)
		}
		m := readSignerManifest(t, manifest)
		if m["signature"] != sha256String(realBytes) {
			t.Errorf("signature = %v, want sha256 of custom-tool.exe", m["signature"])
		}
		if m["binary"] != "./custom-tool.exe" {
			t.Errorf("binary field changed: %v", m["binary"])
		}
	})

	t.Run("linux target signs bare binary and ignores sibling .exe", func(t *testing.T) {
		tmp := t.TempDir()
		root := filepath.Join(tmp, "plugins")
		pdir := filepath.Join(root, "capability", "shell-executor")
		manifest, _ := writeSignerManifest(t, pdir, "./plugin-shell")
		bareBytes := []byte("linux-bare-plugin-final-bytes")
		if err := os.WriteFile(filepath.Join(pdir, "plugin-shell"), bareBytes, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "plugin-shell.exe"), []byte("stale-exe-decoy"), 0755); err != nil {
			t.Fatal(err)
		}
		out, err := runSignerCLI(t, tmp, "-root", root, "-goos", "linux")
		if err != nil {
			t.Fatalf("expected exit 0, got %v\n%s", err, out)
		}
		m := readSignerManifest(t, manifest)
		if m["signature"] != sha256String(bareBytes) {
			t.Errorf("linux signature = %v, want bare binary hash", m["signature"])
		}
	})

	t.Run("no-argument host default still signs host plugins from cwd plugins root", func(t *testing.T) {
		tmp := t.TempDir()
		pdir := filepath.Join(tmp, "plugins", "capability", "shell-executor")
		binField := "./plugin-shell"
		onDisk := "plugin-shell"
		if runtime.GOOS == "windows" {
			onDisk += ".exe"
		}
		manifest, _ := writeSignerManifest(t, pdir, binField)
		binBytes := []byte("host-default-plugin-bytes")
		if err := os.WriteFile(filepath.Join(pdir, onDisk), binBytes, 0755); err != nil {
			t.Fatal(err)
		}
		out, err := runSignerCLI(t, tmp)
		if err != nil {
			t.Fatalf("no-arg signer must keep working for host plugins, got %v\n%s", err, out)
		}
		m := readSignerManifest(t, manifest)
		if m["signature"] != sha256String(binBytes) {
			t.Errorf("no-arg host signature = %v, want %s", m["signature"], sha256String(binBytes))
		}
	})
}

func TestUpdatePluginSignatures_FailClosed(t *testing.T) {
	cases := []struct {
		name        string
		goos        string
		wantErr     string
		removeGood  bool
		setup       func(t *testing.T, root string)
	}{
		{
			name:    "windows missing .exe must not fall back to extensionless bait",
			goos:    "windows",
			wantErr: "binary",
			setup: func(t *testing.T, root string) {
				pdir := filepath.Join(root, "capability", "missing-exe")
				writeSignerManifest(t, pdir, "./plugin-shell")
				if err := os.WriteFile(filepath.Join(pdir, "plugin-shell"), []byte("bait"), 0755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "linux missing bare binary must not fall back to .exe",
			goos:    "linux",
			wantErr: "binary",
			setup: func(t *testing.T, root string) {
				pdir := filepath.Join(root, "capability", "missing-bare")
				writeSignerManifest(t, pdir, "./plugin-shell")
				if err := os.WriteFile(filepath.Join(pdir, "plugin-shell.exe"), []byte("exe-only"), 0755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "manifest corrupt json",
			goos:    "linux",
			wantErr: "manifest parse failed",
			setup: func(t *testing.T, root string) {
				pdir := filepath.Join(root, "capability", "corrupt")
				if err := os.MkdirAll(pdir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(pdir, "plugin.json"), []byte("{not-json"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(pdir, "plugin-shell"), []byte("bin"), 0755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "manifest missing binary field",
			goos:    "linux",
			wantErr: "missing binary",
			setup: func(t *testing.T, root string) {
				pdir := filepath.Join(root, "capability", "nobinfield")
				writeSignerManifest(t, pdir, "")
			},
		},
		{
			name:    "manifest unreadable path is a directory",
			goos:    "linux",
			wantErr: "manifest read failed",
			setup: func(t *testing.T, root string) {
				pdir := filepath.Join(root, "capability", "manifest-dir")
				if err := os.MkdirAll(filepath.Join(pdir, "plugin.json"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(pdir, "plugin-shell"), []byte("bin"), 0755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "binary path escapes plugin dir",
			goos:    "linux",
			wantErr: "not local",
			setup: func(t *testing.T, root string) {
				outside := filepath.Join(root, "capability", "escape-bin")
				if err := os.MkdirAll(filepath.Dir(outside), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(outside, []byte("outside-bytes"), 0755); err != nil {
					t.Fatal(err)
				}
				pdir := filepath.Join(root, "capability", "traversal")
				writeSignerManifest(t, pdir, "../escape-bin")
			},
		},
		{
			name:       "zero plugins in root",
			goos:       "linux",
			wantErr:    "no plugin",
			removeGood: true,
			setup: func(t *testing.T, root string) {
				if err := os.MkdirAll(filepath.Join(root, "capability"), 0755); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			root := filepath.Join(tmp, "plugins")
			goodDir := filepath.Join(root, "capability", "aaa-valid-good")
			goodManifest, goodOrig := writeSignerManifest(t, goodDir, "./good-bin")
			goodOnDisk := "good-bin"
			if tc.goos == "windows" {
				goodOnDisk += ".exe"
			}
			if err := os.WriteFile(filepath.Join(goodDir, goodOnDisk), []byte("good-binary-bytes"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(root, 0755); err != nil {
				t.Fatal(err)
			}
			if tc.removeGood {
				if err := os.RemoveAll(root); err != nil {
					t.Fatal(err)
				}
			}
			tc.setup(t, root)

			out, err := runSignerCLI(t, tmp, "-root", root, "-goos", tc.goos)
			if err == nil {
				t.Fatalf("expected non-zero exit (fail closed), got exit 0\n%s", out)
			}
			if !strings.Contains(out, tc.wantErr) {
				t.Errorf("failure output missing specific reason %q:\n%s", tc.wantErr, out)
			}
			after, readErr := os.ReadFile(goodManifest)
			if !tc.removeGood && (readErr != nil || string(after) != string(goodOrig)) {
				t.Errorf("partial success mutated valid manifest despite overall failure (readErr=%v)\n%s", readErr, string(after))
			}
			if tc.removeGood && readErr == nil {
				t.Errorf("manifest removed to simulate zero-plugin root unexpectedly recreated: %s", string(after))
			}
		})
	}

	t.Run("nonexistent root fails closed", func(t *testing.T) {
		tmp := t.TempDir()
		out, err := runSignerCLI(t, tmp, "-root", filepath.Join(tmp, "does-not-exist"), "-goos", "linux")
		if err == nil {
			t.Fatalf("expected non-zero exit for nonexistent root\n%s", out)
		}
		if !strings.Contains(out, "root") {
			t.Errorf("expected root-specific error, got:\n%s", out)
		}
	})

	t.Run("empty -goos fails closed", func(t *testing.T) {
		tmp := t.TempDir()
		out, err := runSignerCLI(t, tmp, "-root", tmp, "-goos", "")
		if err == nil {
			t.Fatalf("expected non-zero exit for empty -goos\n%s", out)
		}
		if !strings.Contains(out, "-goos") {
			t.Errorf("expected -goos-specific error, got:\n%s", out)
		}
	})
}

func TestUpdatePluginSignatures_ErrorsMentionReason(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "plugins")
	pdir := filepath.Join(root, "capability", "miss")
	writeSignerManifest(t, pdir, "./absent-bin")
	out, err := runSignerCLI(t, tmp, "-root", root, "-goos", "linux")
	if err == nil {
		t.Fatalf("expected failure, got 0\n%s", out)
	}
	if !strings.Contains(out, "absent-bin") && !strings.Contains(out, "binary") {
		t.Errorf("error output should explain binary failure reason, got:\n%s", out)
	}
}
