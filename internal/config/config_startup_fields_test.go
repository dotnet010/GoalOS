package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goalos/goalos/internal/config"
)

func TestLoad_StartupFieldsFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	body := "daemon:\n" +
		"  socket_path: ~/.goalos/run/custom.sock\n" +
		"  trust_lan: true\n" +
		"  trusted_workloads:\n" +
		"    - publisher_key: " + strings.Repeat("a", 64) + "\n" +
		"      artifact_hash: " + strings.Repeat("b", 64) + "\n" +
		"llm:\n  force_public_zone: true\n" +
		"guard:\n  scan_budget_bytes_per_session: 2\n" +
		"secrets:\n  key_path: ~/.goalos/custom.key\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load startup fields: %v", err)
	}
	if cfg.Daemon.SocketPath != "~/.goalos/run/custom.sock" {
		t.Errorf("socket_path = %q", cfg.Daemon.SocketPath)
	}
	if !cfg.Daemon.TrustLAN {
		t.Error("trust_lan was not loaded from YAML")
	}
	if len(cfg.Daemon.TrustedWorkloads) != 1 || cfg.Daemon.TrustedWorkloads[0].PublisherKey != strings.Repeat("a", 64) || cfg.Daemon.TrustedWorkloads[0].ArtifactHash != strings.Repeat("b", 64) {
		t.Errorf("trusted_workloads = %#v", cfg.Daemon.TrustedWorkloads)
	}
	if !cfg.LLM.ForcePublicZone {
		t.Error("llm.force_public_zone was not loaded from YAML")
	}
	if cfg.Guard.ScanBudgetBytesPerSession != 2 {
		t.Errorf("scan budget = %d, want 2", cfg.Guard.ScanBudgetBytesPerSession)
	}
	if cfg.Secrets.KeyPath != "~/.goalos/custom.key" {
		t.Errorf("secrets.key_path = %q", cfg.Secrets.KeyPath)
	}
}
