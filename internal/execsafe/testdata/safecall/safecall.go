// Package safecall 提供扫描器契约测试使用的普通包级 Call 正例。
package safecall

// Call 不启动进程，也不调用任何 native API。
func Call() {}

// Start 是不启动进程的包级函数正例。
func Start() {}

// Run 是不运行外部命令的包级函数正例。
func Run() {}

// Output 仅提供同名包级函数正例。
func Output() {}

// CombinedOutput 仅提供同名包级函数正例。
func CombinedOutput() {}
