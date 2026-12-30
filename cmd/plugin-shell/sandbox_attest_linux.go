//go:build linux

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// sandboxAttestation Linux 沙箱承载自证：
// (1) daemon bwrap 包裹器经 --setenv 注入 GOALOS_PLUGIN_SANDBOX=bwrap；
// (2) 内核 /proc/self/uid_map 显示非初始用户命名空间映射（长度 < 4294967295，宿主初始 userns 恒为全范围 4294967295）。
// 两项同时满足才允许执行 shell——直接裸跑 plugin-shell 二进制绝不通过自证。
func sandboxAttestation() (string, bool, string) {
	if os.Getenv("GOALOS_PLUGIN_SANDBOX") != "bwrap" {
		return "bwrap", false, "missing bwrap sandbox marker env (plugin not launched by sandboxed Execute)"
	}
	data, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return "bwrap", false, "cannot read /proc/self/uid_map: " + err.Error()
	}
	span, perr := parseUIDMapRangeLength(string(data))
	if perr != nil {
		return "bwrap", false, "parse uid_map failed: " + perr.Error()
	}
	if span == 0 || span >= 4294967295 {
		return "bwrap", false, fmt.Sprintf("uid_map span=%d indicates initial (non-bwrap) user namespace", span)
	}
	return "bwrap", true, "bwrap userns active"
}

func parseUIDMapRangeLength(content string) (uint64, error) {
	line := content
	if i := strings.IndexByte(content, '\n'); i >= 0 {
		line = content[:i]
	}
	fields := strings.Split(strings.TrimSpace(line), " ")
	vals := make([]string, 0, 3)
	for _, f := range fields {
		if f != "" {
			vals = append(vals, f)
		}
	}
	if len(vals) != 3 {
		return 0, fmt.Errorf("unexpected uid_map format: %q", line)
	}
	return strconv.ParseUint(vals[2], 10, 64)
}
