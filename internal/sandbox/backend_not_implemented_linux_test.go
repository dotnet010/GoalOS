//go:build linux && !xinchuang

package sandbox_test

import (
	"context"
	"errors"
	"testing"

	"github.com/goalos/goalos/internal/sandbox"
)

type skeletonBackend interface {
	Execute(context.Context, *sandbox.CommandSpec, sandbox.CompiledProfile) (*sandbox.Result, error)
}

// TestSandbox_SkeletonBackends_ReturnCanonicalNotImplemented — layer: contract, lane: routine。
func TestSandbox_SkeletonBackends_ReturnCanonicalNotImplemented(t *testing.T) {
	profile := i4Profile(t)
	backends := map[string]skeletonBackend{
		"gvisor": sandbox.NewGVisorBackend(),
		"linux":  &sandbox.LinuxBackend{},
		"mxc":    &sandbox.MXCBackend{},
	}
	for name, backend := range backends {
		_, err := backend.Execute(context.Background(), &sandbox.CommandSpec{Path: "/bin/true"}, profile)
		if !errors.Is(err, sandbox.ErrNotImplemented) {
			t.Errorf("%s 骨架后端必须返回统一 ErrNotImplemented，实际=%v", name, err)
		}
	}
}
