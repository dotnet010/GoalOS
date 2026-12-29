package test_pyramid

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// TestPyramidCLI 是 test_pyramid_cli testpyramid 子命令入口（供 scripts/check_test_pyramid.sh 薄封装调用）。
// 用法：
//
//	testpyramid check [-root <dir>] [-goos <goos，默认宿主 runtime.GOOS>] [-skip-regex | -routine-log <path>]
//
// -skip-regex 模式在完整机检通过后才向 stdout 输出唯一一行适用该 GOOS 的注册 specialized 排除正则；
// 无适用 specialized 时输出 ^$（不匹配任何非空测试名，绝不输出会让 -skip 全跳过的裸空正则）；失败时 stdout 为空。
func TestPyramidCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(stderr, "usage: test_pyramid_cli testpyramid check [-root dir] [-goos goos] [-skip-regex | -routine-log path]")
		return 2
	}
	fs := flag.NewFlagSet("testpyramid", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "repository root directory")
	goos := fs.String("goos", runtime.GOOS, "target GOOS for skip regex / routine log set (default: host runtime.GOOS)")
	skipRegex := fs.Bool("skip-regex", false, "print registry-derived specialized skip regex only (after full validation)")
	routineLog := fs.String("routine-log", "", "verify a routine prototype go test -v log file against registry expected PASS set")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 || (*skipRegex && *routineLog != "") {
		fmt.Fprintln(stderr, "testpyramid: conflicting or unexpected arguments")
		return 2
	}

	if err := ValidateAll(*root); err != nil {
		fmt.Fprintf(stderr, "check_test_pyramid FAILED: %v\n", err)
		return 1
	}
	reg, err := LoadRegistry(filepath.Join(*root, filepath.FromSlash(RegistryRelPath)))
	if err != nil {
		fmt.Fprintf(stderr, "check_test_pyramid FAILED loading registry: %v\n", err)
		return 1
	}

	switch {
	case *skipRegex:
		re, err := SpecializedSkipRegex(reg, *goos)
		if err != nil {
			fmt.Fprintf(stderr, "SpecializedSkipRegex failed: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, re)
		return 0
	case *routineLog != "":
		data, err := os.ReadFile(*routineLog)
		if err != nil {
			fmt.Fprintf(stderr, "read routine log %s: %v\n", *routineLog, err)
			return 1
		}
		if err := VerifyRoutinePrototypeLog(reg, *goos, data); err != nil {
			fmt.Fprintf(stderr, "routine prototype log verification FAILED (%s): %v\n", *routineLog, err)
			return 1
		}
		fmt.Fprintf(stdout, "test_pyramid routine log OK (%s): exact expected non-specialized PASS set, zero SKIP/FAIL, duration <=30.0s\n", *routineLog)
		return 0
	default:
		fmt.Fprintln(stdout, "test_pyramid PASSED: prototype registry matches AST tests, no specialized leakage into routine lanes, windows-daily manual s266-characterization job contract intact")
		return 0
	}
}

// S266VerifyCLI 是 test_pyramid_cli s266verify 子命令入口（供 scripts/run_s266_specialized.sh 调用）。
func S266VerifyCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("s266verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mode := fs.String("mode", "", "characterize | hypothesis")
	logPath := fs.String("log", "", "go test -v output log path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *logPath == "" || (*mode != "characterize" && *mode != "hypothesis") {
		fmt.Fprintln(stderr, "usage: test_pyramid_cli s266verify -mode characterize|hypothesis -log <file>")
		return 2
	}
	data, err := os.ReadFile(*logPath)
	if err != nil {
		fmt.Fprintf(stderr, "s266verify: read log failed: %v\n", err)
		return 1
	}

	if *mode == "characterize" {
		class, err := VerifyS266CharacterizationLog(data)
		if err != nil {
			fmt.Fprintf(stderr, "s266verify characterize FAILED: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "S266_CHARACTERIZATION_VERDICT=%s\n", class.Outcome)
		fmt.Fprintf(stdout, "S266_CHARACTERIZATION_ERRNO=%d\n", class.Errno)
		fmt.Fprintf(stdout, "S266_CHARACTERIZATION_HYPOTHESIS=%s\n", class.Hypothesis)
		if class.Outcome == S266OutcomeAvailable {
			fmt.Fprintln(stdout, "S266_CHARACTERIZATION_NOTE=classification only: characterization executed and classified available in this runner context. NOT a release gate and NOT proof for all Windows contexts.")
		} else {
			fmt.Fprintln(stdout, "S266_CHARACTERIZATION_NOTE=classification only: characterization executed and classified unavailable errno=127 in this runner context. This is NOT zero-privilege success; zero-privilege hypothesis is REFUTED_IN_THIS_CONTEXT.")
		}
		return 0
	}

	if err := VerifyS266HypothesisLog(data); err != nil {
		fmt.Fprintf(stderr, "s266verify hypothesis FAILED: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "S266_HYPOTHESIS_VERDICT=strict_zero_privilege_hypothesis_pass_in_this_context")
	fmt.Fprintln(stdout, "S266_HYPOTHESIS_NOTE=TestWinLogonZeroPrivilege actually executed and passed A/B/C hard assertions with numeric errno evidence; scope is this runner context only.")
	return 0
}
