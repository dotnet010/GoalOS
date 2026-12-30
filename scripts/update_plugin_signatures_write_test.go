package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// layer: unit, lane: routine — 写入失败与空/非普通二进制 fail-closed（故障注入确定性覆盖，非 root 也可复现）。

func TestUpdatePluginSignatures_WriteFailureNeverSilent(t *testing.T) {
	t.Run("first write failure leaves all manifests byte-identical and returns error", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		d1 := filepath.Join(root, "capability", "p1")
		d2 := filepath.Join(root, "capability", "p2")
		m1, orig1 := writeSignerManifest(t, d1, "./bin1")
		m2, orig2 := writeSignerManifest(t, d2, "./bin2")
		if err := os.WriteFile(filepath.Join(d1, "bin1"), []byte("bytes1"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d2, "bin2"), []byte("bytes2"), 0755); err != nil {
			t.Fatal(err)
		}

		origWriter := writeManifestFile
		writeManifestFile = func(string, []byte, os.FileMode) error {
			return errors.New("injected write disk full")
		}
		t.Cleanup(func() { writeManifestFile = origWriter })

		err := updateSignatures(root, "linux")
		if err == nil {
			t.Fatal("updateSignatures must return error when write fails")
		}
		if !strings.Contains(err.Error(), "injected write disk full") {
			t.Errorf("write failure error should preserve cause, got: %v", err)
		}
		after1, rerr1 := os.ReadFile(m1)
		after2, rerr2 := os.ReadFile(m2)
		if rerr1 != nil || rerr2 != nil || string(after1) != string(orig1) || string(after2) != string(orig2) {
			t.Fatal("manifests must remain unchanged when write fails before any write succeeds")
		}
	})

	t.Run("second write failure still returns non-nil error (partial write reported)", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		d1 := filepath.Join(root, "capability", "p1")
		d2 := filepath.Join(root, "capability", "p2")
		m1, _ := writeSignerManifest(t, d1, "./bin1")
		m2, orig2 := writeSignerManifest(t, d2, "./bin2")
		if err := os.WriteFile(filepath.Join(d1, "bin1"), []byte("bytes1"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d2, "bin2"), []byte("bytes2"), 0755); err != nil {
			t.Fatal(err)
		}
		origWriter := writeManifestFile
		writeManifestFile = func(p string, data []byte, mode os.FileMode) error {
			if filepath.Clean(p) == filepath.Clean(m2) {
				return errors.New("injected second write permission denied")
			}
			return origWriter(p, data, mode)
		}
		t.Cleanup(func() { writeManifestFile = origWriter })

		err := updateSignatures(root, "linux")
		if err == nil {
			t.Fatal("partial write failure must return non-nil error, never exit 0")
		}
		if !strings.Contains(err.Error(), "injected second write permission denied") || !strings.Contains(err.Error(), "1/2") {
			t.Errorf("partial write error must report cause and written/total counts, got: %v", err)
		}
		after1, rerr1 := os.ReadFile(m1)
		if rerr1 != nil || !strings.Contains(string(after1), sha256String([]byte("bytes1"))) {
			t.Errorf("first manifest should be updated to real signature before second write failure, got %q (err=%v)", after1, rerr1)
		}
		after2, rerr := os.ReadFile(m2)
		if rerr != nil || string(after2) != string(orig2) {
			t.Errorf("failed second manifest must not be corrupted (err=%v)", rerr)
		}
	})
}

func TestUpdatePluginSignatures_RejectsNonRegularAndEmptyBinary(t *testing.T) {
	t.Run("directory named as binary rejected", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		d := filepath.Join(root, "capability", "dirbin")
		writeSignerManifest(t, d, "./bindir")
		if err := os.MkdirAll(filepath.Join(d, "bindir"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := updateSignatures(root, "linux"); err == nil {
			t.Fatal("directory binary must fail closed (regular file required)")
		}
	})

	t.Run("zero byte binary rejected as invalid signature input", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plugins")
		d := filepath.Join(root, "capability", "emptybin")
		writeSignerManifest(t, d, "./empty")
		if err := os.WriteFile(filepath.Join(d, "empty"), nil, 0755); err != nil {
			t.Fatal(err)
		}
		if err := updateSignatures(root, "linux"); err == nil {
			t.Fatal("empty binary must fail closed")
		}
	})
}
