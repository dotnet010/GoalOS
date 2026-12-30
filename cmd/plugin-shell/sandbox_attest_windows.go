//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// WinNT.h TOKEN_INFORMATION_CLASS: TokenLogonSid=28, TokenIsAppContainer=29（x/sys 未命名常量，显式常量+注释锚定）。
const tokenIsAppContainerInfoClass uint32 = 29

// sandboxAttestation Windows 内核级自证：当前进程令牌 TokenIsAppContainer != 0（AppContainer token）。
// 由 daemon WinAC Provider 内拉起即天然成立；在宿主机直接运行 plugin-shell 二进制时 TokenIsAppContainer=0 -> 拒绝执行 shell。
func sandboxAttestation() (string, bool, string) {
	tok := windows.GetCurrentProcessToken()
	var val uint32
	var outLen uint32
	err := windows.GetTokenInformation(tok, tokenIsAppContainerInfoClass, (*byte)(unsafe.Pointer(&val)), uint32(unsafe.Sizeof(val)), &outLen)
	if err != nil {
		return "winac", false, "GetTokenInformation(TokenIsAppContainer) failed: " + err.Error()
	}
	if val == 0 {
		return "winac", false, "process token is not AppContainer (TokenIsAppContainer=0)"
	}
	return "winac", true, "AppContainer token verified (TokenIsAppContainer=1)"
}
