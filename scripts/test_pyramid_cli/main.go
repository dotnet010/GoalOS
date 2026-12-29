// test_pyramid_cli——Test Pyramid 机检与 S-266 结果核验的原生 Go CLI 入口（薄 main，逻辑在 internal/test_pyramid）。
//
// 独立成单独 main 包的原因：既有 scripts/toolcheck 会被 check-resolution-selftest.sh 复制到只含
// scripts/toolcheck 与 yaml.v3 的最小沙箱仓库构建（不含 internal/），故 toolcheck 不引入 internal 依赖。
// 本 CLI 仅在真实仓库根由 scripts/check_test_pyramid.sh 与 scripts/run_s266_specialized.sh 构建调用。
package main

import (
	"fmt"
	"os"

	"github.com/goalos/goalos/internal/test_pyramid"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: test_pyramid_cli <testpyramid|s266verify> ...")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "testpyramid":
		os.Exit(test_pyramid.TestPyramidCLI(os.Args[2:], os.Stdout, os.Stderr))
	case "s266verify":
		os.Exit(test_pyramid.S266VerifyCLI(os.Args[2:], os.Stdout, os.Stderr))
	default:
		fmt.Fprintln(os.Stderr, "unknown subcommand:", os.Args[1])
		os.Exit(2)
	}
}
