//go:build darwin

package main

import "syscall"

func workerSpawnSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
