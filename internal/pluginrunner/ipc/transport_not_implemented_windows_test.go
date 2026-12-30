//go:build windows

package ipc

import (
	"context"
	"errors"
	"testing"
)

// TestWindowsTransport_DialPipeReturnsCanonicalNotImplemented — layer: contract, lane: routine。
func TestWindowsTransport_DialPipeReturnsCanonicalNotImplemented(t *testing.T) {
	transport, err := DialPipe(context.Background(), `\\.\pipe\goalos-test-not-implemented`)
	if transport != nil || !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("Windows 骨架传输必须返回统一 ErrNotImplemented: transport=%v err=%v", transport, err)
	}
}
