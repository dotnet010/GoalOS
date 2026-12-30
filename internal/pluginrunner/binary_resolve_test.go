package pluginrunner_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/pluginrunner"
)

// layer: unit, lane: routine — ResolveBinary / ResolveBinaryForGOOS / VerifySignature 规则矩阵。

func TestResolveBinaryForGOOS_Matrix(t *testing.T) {
	t.Run("windows resolves .exe and never extensionless bait", func(t *testing.T) {
		dir := t.TempDir()
		exeFile := filepath.Join(dir, "plugin-shell.exe")
		if err := os.WriteFile(exeFile, []byte("real-exe"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin-shell"), []byte("bait"), 0755); err != nil {
			t.Fatal(err)
		}
		got, err := pluginrunner.ResolveBinaryForGOOS(dir, "./plugin-shell", "windows")
		if err != nil {
			t.Fatalf("ResolveBinaryForGOOS: %v", err)
		}
		if got != exeFile {
			t.Errorf("got %s, want %s", got, exeFile)
		}
	})

	t.Run("windows missing .exe returns fs.ErrNotExist instead of bait fallback", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "plugin-shell"), []byte("bait-only"), 0755); err != nil {
			t.Fatal(err)
		}
		got, err := pluginrunner.ResolveBinaryForGOOS(dir, "./plugin-shell", "windows")
		if err == nil || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected fs.ErrNotExist for missing .exe despite bait, got path=%s err=%v", got, err)
		}
	})

	t.Run("windows binary already ending in .exe is not double suffixed", func(t *testing.T) {
		dir := t.TempDir()
		exeFile := filepath.Join(dir, "plugin-shell.exe")
		if err := os.WriteFile(exeFile, []byte("exe-bytes"), 0755); err != nil {
			t.Fatal(err)
		}
		got, err := pluginrunner.ResolveBinaryForGOOS(dir, "./plugin-shell.exe", "windows")
		if err != nil {
			t.Fatalf("ResolveBinaryForGOOS(plugin-shell.exe): %v", err)
		}
		if got != exeFile || strings.HasSuffix(strings.ToLower(got), ".exe.exe") {
			t.Errorf("resolved %s, want exact %s without duplicate suffix", got, exeFile)
		}
	})

	t.Run("non-windows uses bare name and never .exe fallback", func(t *testing.T) {
		for _, goos := range []string{"linux", "darwin"} {
			dir := t.TempDir()
			bareFile := filepath.Join(dir, "plugin-shell")
			if err := os.WriteFile(bareFile, []byte("bare-bytes"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "plugin-shell.exe"), []byte("exe-decoy"), 0755); err != nil {
				t.Fatal(err)
			}
			got, err := pluginrunner.ResolveBinaryForGOOS(dir, "./plugin-shell", goos)
			if err != nil || got != bareFile {
				t.Errorf("%s bare resolve got=%s err=%v, want %s", goos, got, err, bareFile)
			}

			dir2 := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir2, "plugin-shell.exe"), []byte("only-exe"), 0755); err != nil {
				t.Fatal(err)
			}
			if _, err := pluginrunner.ResolveBinaryForGOOS(dir2, "./plugin-shell", goos); err == nil || !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s must not fall back to .exe-only file, got err=%v", goos, err)
			}
		}
	})

	t.Run("IsLocal rejects absolute parent traversal volume and empty", func(t *testing.T) {
		base := t.TempDir()
		pluginDir := filepath.Join(base, "plugin")
		if err := os.MkdirAll(pluginDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "outside-bin"), []byte("outside"), 0755); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"", ".", "..", "../outside-bin", "../../outside-bin", "..\\outside-bin", "/abs-bin", "C:/windows/system32/cmd.exe"} {
			if got, err := pluginrunner.ResolveBinaryForGOOS(pluginDir, bad, "windows"); err == nil || !strings.Contains(err.Error(), "not local") {
				t.Errorf("unsafe binary %q windows target expected not local error, got path=%s err=%v", bad, got, err)
			}
			if got, err := pluginrunner.ResolveBinaryForGOOS(pluginDir, bad, "linux"); err == nil || !strings.Contains(err.Error(), "not local") {
				t.Errorf("unsafe binary %q linux target expected not local error, got path=%s err=%v", bad, got, err)
			}
		}
	})

	t.Run("regular file required (directory rejected)", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "plugin-shell.exe"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "plugin-shell"), 0755); err != nil {
			t.Fatal(err)
		}
		if got, err := pluginrunner.ResolveBinaryForGOOS(dir, "./plugin-shell", "windows"); err == nil {
			t.Errorf("directory accepted as windows binary: %s", got)
		}
		if got, err := pluginrunner.ResolveBinaryForGOOS(dir, "./plugin-shell", "linux"); err == nil {
			t.Errorf("directory accepted as linux binary: %s", got)
		}
	})

	t.Run("ResolveBinary host wrapper matches runtime.GOOS", func(t *testing.T) {
		dir := t.TempDir()
		bare := filepath.Join(dir, "plugin-shell")
		if err := os.WriteFile(bare, []byte("bare"), 0755); err != nil {
			t.Fatal(err)
		}
		exeName := "plugin-shell.exe"
		if err := os.WriteFile(filepath.Join(dir, exeName), []byte("exe"), 0755); err != nil {
			t.Fatal(err)
		}
		got, err := pluginrunner.ResolveBinary(dir, "./plugin-shell")
		if err != nil {
			t.Fatalf("ResolveBinary on host: %v", err)
		}
		if runtime.GOOS == "windows" && got != filepath.Join(dir, "plugin-shell.exe") {
			t.Errorf("host windows ResolveBinary got %s", got)
		}
		if runtime.GOOS != "windows" && got != bare {
			t.Errorf("host non-windows ResolveBinary got %s", got)
		}
	})
}

func TestVerifySignature_SharedContract(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "bin")
	data := []byte("signed-payload-bytes")
	if err := os.WriteFile(binPath, data, 0755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sumSig := "sha256:" + hex.EncodeToString(sum[:])
	if err := pluginrunner.VerifySignature(binPath, sumSig, ""); err != nil {
		t.Errorf("valid sha256 signature rejected: %v", err)
	}
	if err := pluginrunner.VerifySignature(binPath, "sha256:0000000000000000000000000000000000000000000000000000000000000000", ""); err == nil {
		t.Error("mismatched sha256 signature accepted")
	}
	if err := pluginrunner.VerifySignature(binPath, "garbage-format", ""); err == nil {
		t.Error("unsupported signature format accepted")
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSig := "ed25519:" + hex.EncodeToString(ed25519.Sign(priv, data))
	if err := pluginrunner.VerifySignature(binPath, edSig, base64.RawURLEncoding.EncodeToString(pub)); err != nil {
		t.Errorf("valid ed25519 signature rejected: %v", err)
	}
	if err := pluginrunner.VerifySignature(binPath, edSig, base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize))); err == nil {
		t.Error("wrong ed25519 public key accepted")
	}
}
