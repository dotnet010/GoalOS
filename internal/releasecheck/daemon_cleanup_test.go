package releasecheck_test

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestManagedDaemonStopHelperProcess(t *testing.T) {
	if os.Getenv("GOALOS_RELEASE_CLEANUP_HELPER") != "1" {
		return
	}
	select {}
}

// TestManagedDaemonStop_BoundedAndReportsTimeout — layer: unit, lane: routine。
// 初版用反射兼容旧无返回值签名，直接证明旧 stop 在 done 不关闭时永久阻塞。
func TestManagedDaemonStop_BoundedAndReportsTimeout(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestManagedDaemonStopHelperProcess$")
	cmd.Env = append(os.Environ(), "GOALOS_RELEASE_CLEANUP_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	logFile, err := os.Create(t.TempDir() + "/daemon.log")
	if err != nil {
		t.Fatal(err)
	}
	dp := &managedDaemon{cmd: cmd, done: make(chan struct{}), logFile: logFile}
	returned := make(chan error, 1)
	go func() { returned <- dp.stopWithTimeout(25 * time.Millisecond) }()
	select {
	case err := <-returned:
		if err == nil {
			t.Fatal("进程回收未完成时 stop 必须返回错误")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("managedDaemon.stop 等待 done 无界，超过指定回收预算仍未返回")
	}
	if err := dp.stopWithTimeout(time.Second); err == nil {
		t.Fatal("重复 cleanup 必须返回首次回收错误")
	}
}
