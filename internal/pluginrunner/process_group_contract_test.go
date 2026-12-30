package pluginrunner

import (
	"bytes"
	"os"
	"testing"
)

// TestLinuxProcessGroupSignalsUseLifecycleOwner — layer: contract, lane: routine。
// 数值 PGID 只能在 proctree 的回收前生命周期锁内使用；生产预检与测试清理均不得绕过。
func TestLinuxProcessGroupSignalsUseLifecycleOwner(t *testing.T) {
	for _, name := range []string{"executor_linux.go", "../../cmd/plugin-shell/sandbox_linux_test.go"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("syscall.Kill(-cmd.Process.Pid")) {
			t.Errorf("%s 仍绕过 proctree 直接发送数值 PGID 信号，存在回收后复用误杀窗口", name)
		}
		if !bytes.Contains(data, []byte("proctree.NewLinuxGroup")) {
			t.Errorf("%s 未使用共享 proctree 生命周期所有者，禁止仅靠删除清理逻辑通过契约", name)
		}
	}
}
