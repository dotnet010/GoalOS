//go:build !windows

package main

import "os/exec"

// buildShellCommand Unix shell 固定使用 sh -c，整条命令字符串不经 strings.Fields 拆分。
func buildShellCommand(command string) *exec.Cmd {
	return exec.Command("sh", "-c", command)
}
