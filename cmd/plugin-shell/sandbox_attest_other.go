//go:build !linux && !windows

package main

import "runtime"

// sandboxAttestation 非 Linux/Windows 没有已实现的内核级沙箱自证。
// 环境变量只是外层标记，任何调用者都可伪造，绝不能作为 bare-shell 放行依据。
func sandboxAttestation() (string, bool, string) {
	return runtime.GOOS, false, "kernel-verified sandbox attestation unavailable; shell execution disabled"
}
