// Package execsafe 收口受限沙箱内部 Go 进程的 os/exec 启动边界。
package execsafe

import (
	"errors"
	"io"
	"os/exec"
	"strings"
)

// Start 在真正的 cmd.Start 前仅为 nil stdio 提供非文件替代品，避免受限 token
// 因 os/exec 的默认行为去打开 NUL 或 /dev/null。
//
// 调用者必须已经完成 StdinPipe/StdoutPipe/显式文件配置；本函数不覆盖这些配置，
// 不修改 SysProcAttr/WaitDelay，也不接管 Wait、管道关闭或进程树清理。
// nil 输出经 io.Discard 使用 os/exec 的复制 goroutine；调用方仍须保证其生命周期
// 不允许失控后代无限持有输出管道。当前仅用于已审计并登记合同测试的受限入口。
func Start(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("execsafe: nil command")
	}
	if cmd.Stdin == nil {
		cmd.Stdin = strings.NewReader("")
	}
	if cmd.Stdout == nil {
		cmd.Stdout = io.Discard
	}
	if cmd.Stderr == nil {
		cmd.Stderr = io.Discard
	}
	// 原样返回启动错误，不包装，保留调用方既有错误分类与用户可见诊断。
	return cmd.Start()
}
