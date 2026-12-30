//go:build windows

package runtime

import (
	"fmt"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const winACMaxEnvironmentUTF16 = 1 << 20

// decodeWinACEnvironmentBlock 读取 CreateEnvironmentBlock 返回的双 NUL UTF-16 环境块。
// 有界解析避免异常原生指针导致无界扫描；不读取父进程 os.Environ。
func decodeWinACEnvironmentBlock(envPtr unsafe.Pointer) ([]string, error) {
	if envPtr == nil {
		return nil, fmt.Errorf("nil environment block")
	}
	entries := make([]string, 0, 32)
	offset := 0
	for {
		entry := make([]uint16, 0, 64)
		for {
			if offset >= winACMaxEnvironmentUTF16 {
				return nil, fmt.Errorf("environment block exceeds %d UTF-16 code units", winACMaxEnvironmentUTF16)
			}
			ch := *(*uint16)(unsafe.Add(envPtr, offset*2))
			offset++
			if ch == 0 {
				break
			}
			entry = append(entry, ch)
		}
		if len(entry) == 0 {
			return entries, nil
		}
		entries = append(entries, windows.UTF16ToString(entry))
	}
}

func encodeWinACEnvironmentBlock(entries []string) ([]uint16, error) {
	if len(entries) == 0 {
		return []uint16{0, 0}, nil
	}
	block := make([]uint16, 0, 1024)
	for _, entry := range entries {
		if entry == "" {
			return nil, fmt.Errorf("empty environment entry")
		}
		encoded, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid environment entry: %w", err)
		}
		block = append(block, encoded...)
	}
	block = append(block, 0)
	return block, nil
}

// winACEnvironmentEntryName 返回用于 Windows 环境块排序的变量名。
// 原生 =C:=... 伪变量的名称包含首个等号，但其值分隔符是第二个等号。
func winACEnvironmentEntryName(entry string) string {
	start := 0
	if strings.HasPrefix(entry, "=") {
		start = 1
	}
	if index := strings.IndexByte(entry[start:], '='); index >= 0 {
		return entry[:start+index]
	}
	return entry
}

// winACEnvironmentBlockWithCoverage 仅覆盖 GOCOVERDIR，并指向 WinAC 已有写权限的 tmp。
// 其他条目来自 CreateEnvironmentBlock(bInherit=0)，因此父进程 secret 不会搭车进入。
func winACEnvironmentBlockWithCoverage(envPtr unsafe.Pointer, sandboxTmp string) ([]uint16, error) {
	if sandboxTmp == "" {
		return nil, fmt.Errorf("empty sandbox coverage directory")
	}
	entries, err := decodeWinACEnvironmentBlock(envPtr)
	if err != nil {
		return nil, err
	}
	filtered := make([]string, 0, len(entries)+1)
	for _, entry := range entries {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue && strings.EqualFold(key, "GOCOVERDIR") {
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, "GOCOVERDIR="+sandboxTmp)
	// CreateProcess 的 Unicode 环境块按不区分大小写的变量名排序，不能比较整个 NAME=value。
	// 稳定排序保留异常重名条目的原生相对顺序；正常 CreateEnvironmentBlock 输出不含重名。
	sort.SliceStable(filtered, func(i, j int) bool {
		return strings.ToUpper(winACEnvironmentEntryName(filtered[i])) < strings.ToUpper(winACEnvironmentEntryName(filtered[j]))
	})
	return encodeWinACEnvironmentBlock(filtered)
}
