//go:build darwin

package sandbox_test

import (
	"context"
	"errors"
	"testing"

	"github.com/goalos/goalos/internal/sandbox"
)

// TestSandbox_DarwinSkeletonReturnsCanonicalNotImplemented — layer: contract, lane: routine。
func TestSandbox_DarwinSkeletonReturnsCanonicalNotImplemented(t *testing.T) {
	_, err := (&sandbox.DarwinBackend{}).Execute(context.Background(), &sandbox.CommandSpec{Path: "/bin/true"}, i4Profile(t))
	if !errors.Is(err, sandbox.ErrNotImplemented) {
		t.Fatalf("Darwin 骨架后端必须返回统一 ErrNotImplemented: %v", err)
	}
}
