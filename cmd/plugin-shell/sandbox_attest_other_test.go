//go:build !linux && !windows

package main

import "testing"

func TestSandboxAttestation_ForgedMarkerNeverAllowsBareShell(t *testing.T) {
	t.Setenv("GOALOS_PLUGIN_SANDBOX", "seatbelt")
	kind, ok, detail := sandboxAttestation()
	if ok {
		t.Fatalf("伪造环境 marker 不得通过沙箱自证：kind=%q detail=%q", kind, detail)
	}
	if kind == "" || detail == "" {
		t.Fatalf("拒绝结果必须保留平台与原因：kind=%q detail=%q", kind, detail)
	}
}
