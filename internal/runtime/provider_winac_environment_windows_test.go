//go:build windows

package runtime

import (
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func winACTestEnvironmentBlock(t *testing.T, entries ...string) []uint16 {
	t.Helper()
	var block []uint16
	for _, entry := range entries {
		encoded, err := windows.UTF16FromString(entry)
		if err != nil {
			t.Fatal(err)
		}
		block = append(block, encoded...)
	}
	return append(block, 0)
}

// TestWinACEnvironmentBlockWithCoverage — layer: contract, lane: routine。
func TestWinACEnvironmentBlockWithCoverage(t *testing.T) {
	const (
		parentCover = `C:\parent-coverage-must-not-cross`
		sandboxTmp  = `C:\sandbox\tmp`
	)
	t.Setenv("GOALOS_SECRET_KEY", "native-env-secret-must-not-cross")
	input := winACTestEnvironmentBlock(t,
		`Zulu=last`,
		`ProgramFiles(x86)=C:\Program Files (x86)`,
		`Path2=second`,
		`gOcOvErDiR=`+parentCover,
		`=C:=C:\native-pseudo`,
		`ProgramFiles=C:\Program Files`,
		`Path=C:\Windows\System32`,
		`SystemRoot=C:\Windows`,
	)
	block, err := winACEnvironmentBlockWithCoverage(unsafe.Pointer(&input[0]), sandboxTmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(block) < 2 || block[len(block)-1] != 0 || block[len(block)-2] != 0 {
		t.Fatal("构造结果缺少双 NUL 终止")
	}
	entries, err := decodeWinACEnvironmentBlock(unsafe.Pointer(&block[0]))
	if err != nil {
		t.Fatal(err)
	}
	// 独立精确顺序断言：名称互为前缀时短名称必须在前；=C: 原生伪变量按名称保留在前。
	expected := []string{
		`=C:=C:\native-pseudo`,
		`GOCOVERDIR=` + sandboxTmp,
		`Path=C:\Windows\System32`,
		`Path2=second`,
		`ProgramFiles=C:\Program Files`,
		`ProgramFiles(x86)=C:\Program Files (x86)`,
		`SystemRoot=C:\Windows`,
		`Zulu=last`,
	}
	if strings.Join(entries, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("环境块未按 Windows 不区分大小写变量名排序:\n实际=%q\n期望=%q", entries, expected)
	}
	coverageCount := 0
	seen := map[string]string{}
	for _, entry := range entries {
		key, value, _ := strings.Cut(entry, "=")
		seen[key] = value
		if strings.EqualFold(key, "GOCOVERDIR") {
			coverageCount++
			if value != sandboxTmp {
				t.Fatalf("coverage 目录不是沙箱 tmp: %q", value)
			}
		}
		if strings.Contains(entry, parentCover) || strings.Contains(entry, "native-env-secret-must-not-cross") {
			t.Fatalf("父 coverage 或 secret 被透传: %q", entry)
		}
	}
	if coverageCount != 1 || seen["Path"] != `C:\Windows\System32` || seen["SystemRoot"] != `C:\Windows` || seen["Zulu"] != "last" {
		t.Fatalf("原生环境条目未被精确保留/替换: %v", entries)
	}
}
