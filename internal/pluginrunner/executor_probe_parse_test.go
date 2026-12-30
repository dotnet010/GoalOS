//go:build linux || windows

package pluginrunner

import "os"

// probeErrnoFromOutput 解析探针数字 errno 证据行（PROBE-ERRNO=<n>）——与生产 parseProbeErrno 同一解析规则。
func probeErrnoFromOutput(out string) (int, bool) {
	return parseProbeErrno(out)
}

// copyExecutableFile 把可执行二进制复制到已挂载/已授权目录（Linux bwrap ws / Windows WinAC ws staging 共用）。
func copyExecutableFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o755)
}
