//go:build !windows

package main

import "os/exec"

// buildShellCommand Unix shell 固定使用 /bin/sh -c，整条命令字符串不经 strings.Fields 拆分。
// 绝对路径避免宿主净化 PATH 与 bwrap 私有根之间出现查找语义差异。
func buildShellCommand(command string) *exec.Cmd {
	return exec.Command("/bin/sh", "-c", command)
}
