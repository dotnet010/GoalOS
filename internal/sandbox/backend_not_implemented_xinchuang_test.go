//go:build linux && xinchuang

package sandbox_test

import (
	"context"
	"errors"
	"testing"

	"github.com/goalos/goalos/internal/sandbox"
)

// TestSandbox_XinchuangSkeletonReturnsCanonicalNotImplemented — layer: contract, lane: routine。
func TestSandbox_XinchuangSkeletonReturnsCanonicalNotImplemented(t *testing.T) {
	_, err := (&sandbox.XinchuangBackend{}).Execute(context.Background(), &sandbox.CommandSpec{Path: "/bin/true"}, i4Profile(t))
	if !errors.Is(err, sandbox.ErrNotImplemented) {
		t.Fatalf("信创骨架后端必须返回统一 ErrNotImplemented: %v", err)
	}
}
