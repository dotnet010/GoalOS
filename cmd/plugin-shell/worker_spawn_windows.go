//go:build windows

package main

import (
	"syscall"

	"golang.org/x/sys/windows"
)

func workerSpawnSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
