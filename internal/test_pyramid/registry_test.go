package test_pyramid

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func realRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	for _, rel := range []string{"go.mod", "Makefile", "scripts/test_pyramid_registry.yaml"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("real repo root missing %s: %v", rel, err)
		}
	}
	return root
}

func copyRealPyramidRepo(t *testing.T) string {
	t.Helper()
	src := realRepoRoot(t)
	dst := t.TempDir()
	copyGlob := func(pattern, relDir string) {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatalf("glob %s: %v", pattern, err)
		}
		if len(matches) == 0 {
			t.Fatalf("glob matched zero files: %s", pattern)
		}
		if err := os.MkdirAll(filepath.Join(dst, filepath.FromSlash(relDir)), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", relDir, err)
		}
		for _, m := range matches {
			data, err := os.ReadFile(m)
			if err != nil {
				t.Fatalf("read %s: %v", m, err)
			}
			norm := strings.ReplaceAll(string(data), "\r\n", "\n")
			target := filepath.Join(dst, filepath.FromSlash(relDir), filepath.Base(m))
			if err := os.WriteFile(target, []byte(norm), 0644); err != nil {
				t.Fatalf("write %s: %v", target, err)
			}
		}
	}
	copyGlob(filepath.Join(src, "prototype", "*.go"), "prototype")
	copyGlob(filepath.Join(src, ".github", "workflows", "*.yml"), ".github/workflows")
	for _, rel := range []string{
		"Makefile",
		"scripts/test_pyramid_registry.yaml",
		"scripts/check_test_pyramid.sh",
		"scripts/run_s266_specialized.sh",
	} {
		data, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatalf("mkdir for %s: %v", target, err)
		}
		if err := os.WriteFile(target, []byte(strings.ReplaceAll(string(data), "\r\n", "\n")), 0644); err != nil {
			t.Fatalf("write %s: %v", target, err)
		}
	}
	return dst
}

func readRepoFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatalf("mkdir for %s: %v", target, err)
	}
	if err := os.WriteFile(target, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", target, err)
	}
}

func replaceRepoFile(t *testing.T, root, rel, oldStr, newStr string) {
	t.Helper()
	content := readRepoFile(t, root, rel)
	if !strings.Contains(content, oldStr) {
		t.Fatalf("fixture precondition failed: %s does not contain %q", rel, oldStr)
	}
	content = strings.Replace(content, oldStr, newStr, 1)
	writeRepoFile(t, root, rel, content)
}

func expectValidationFailure(t *testing.T, root, wantSubstr string) {
	t.Helper()
	err := ValidateAll(root)
	if err == nil {
		t.Fatalf("ValidateAll unexpectedly passed (expected failure containing %q)", wantSubstr)
	}
	if wantSubstr != "" && !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("ValidateAll error %q does not contain %q", err.Error(), wantSubstr)
	}
}

func TestPyramidRegistry_RealRepositoryBaselinePasses(t *testing.T) {
	root := realRepoRoot(t)
	if err := ValidateAll(root); err != nil {
		t.Fatalf("real repo ValidateAll failed: %v", err)
	}
	copied := copyRealPyramidRepo(t)
	if err := ValidateAll(copied); err != nil {
		t.Fatalf("copied repo ValidateAll failed: %v", err)
	}
	reg, err := LoadRegistry(filepath.Join(copied, filepath.FromSlash("scripts/test_pyramid_registry.yaml")))
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	disc, err := DiscoverTests(copied, reg.Scope)
	if err != nil {
		t.Fatalf("DiscoverTests: %v", err)
	}
	if len(disc) != len(reg.Tests) {
		t.Fatalf("discovered %d tests but registry has %d entries", len(disc), len(reg.Tests))
	}
}

func TestPyramidSkipRegex_MatchesOnlyRegisteredSpecializedTestsPerOS(t *testing.T) {
	reg, err := LoadRegistry(filepath.Join(realRepoRoot(t), filepath.FromSlash("scripts/test_pyramid_registry.yaml")))
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	winReStr, err := SpecializedSkipRegex(reg, "windows")
	if err != nil {
		t.Fatalf("SpecializedSkipRegex windows: %v", err)
	}
	wantWin := `^(?:TestWinLogonS266Characterization|TestWinLogonZeroPrivilege)$`
	if winReStr != wantWin {
		t.Fatalf("windows skip regex = %q, want %q", winReStr, wantWin)
	}
	winRe := regexp.MustCompile(winReStr)
	linuxReStr, err := SpecializedSkipRegex(reg, "linux")
	if err != nil {
		t.Fatalf("SpecializedSkipRegex linux: %v", err)
	}
	linuxRe := regexp.MustCompile(linuxReStr)

	for _, e := range reg.Tests {
		appliesWin := e.GOOS == "windows" || e.GOOS == "any"
		if appliesWin {
			wantSkipWin := e.Lane == LaneSpecialized
			if got := winRe.MatchString(e.Name); got != wantSkipWin {
				t.Fatalf("windows skip regex MatchString(%s) = %v, want %v (lane=%s)", e.Name, got, wantSkipWin, e.Lane)
			}
		}
		appliesLinux := e.GOOS == "linux" || e.GOOS == "any"
		if appliesLinux && linuxRe.MatchString(e.Name) {
			t.Fatalf("linux skip regex must not exclude non-specialized test %s (lane=%s)", e.Name, e.Lane)
		}
	}
	// Routine windows lane must never skip the non-admin prototype tests.
	for _, name := range []string{
		"TestAppContainer_DependencyLoad", "TestAppContainer_FirstPrinciples",
		"TestAppContainer_DynamicBinary", "TestRuntime_WarmPool_ZeroingCalled",
		"TestSelfRestrictedToken_PrivilegeExemption", "TestModeB_Spike",
	} {
		if winRe.MatchString(name) {
			t.Fatalf("windows skip regex unexpectedly matches %s", name)
		}
	}
}

func TestPyramidRegistry_UnclassifiedTestInCodeFailsClosed(t *testing.T) {
	root := copyRealPyramidRepo(t)
	extra := "//go:build prototype && windows\n\npackage prototype\n\nimport \"testing\"\n\nfunc TestAppContainer_UnregisteredNewProbe(t *testing.T) { t.Fatal(\"unclassified\") }\n"
	writeRepoFile(t, root, "prototype/zz_unregistered_windows_test.go", extra)
	expectValidationFailure(t, root, "unclassified")
}

func TestPyramidRegistry_StaleAndFileMismatchEntriesFailClosed(t *testing.T) {
	t.Run("stale_name", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml",
			"name: TestModeB_Spike", "name: TestModeB_DeletedGhostProbe")
		expectValidationFailure(t, root, "stale")
	})
	t.Run("wrong_file", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml",
			"file: prototype/pool_contract_test.go", "file: prototype/modeb_linux_test.go")
		expectValidationFailure(t, root, "file")
	})
	t.Run("non_ascii_underscore_filename_policy", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		// Hyphenated test file violates the ASCII letters/digits/underscore filename policy.
		content := readRepoFile(t, root, "prototype/pool_contract_test.go")
		writeRepoFile(t, root, "prototype/pool-contract_test.go", content)
		if err := os.Remove(filepath.Join(root, "prototype", "pool_contract_test.go")); err != nil {
			t.Fatalf("remove original file: %v", err)
		}
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml",
			"file: prototype/pool_contract_test.go", "file: prototype/pool-contract_test.go")
		expectValidationFailure(t, root, "file")
	})
}

func TestPyramidRegistry_DuplicateMalformedAndUnknownFieldsFailClosed(t *testing.T) {
	t.Run("duplicate_test_entry", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml",
			"  - name: TestModeB_Spike", "  - name: TestRuntime_WarmPool_ZeroingCalled")
		expectValidationFailure(t, root, "duplicate")
	})
	t.Run("unknown_yaml_key", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml",
			"    lane: specialized", "    lane: specialized\n    lanee: typo")
		expectValidationFailure(t, root, "")
	})
	t.Run("duplicate_yaml_key", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml",
			"    lane: specialized", "    lane: specialized\n    lane: routine")
		expectValidationFailure(t, root, "")
	})
	t.Run("multi_document_yaml", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		regText := readRepoFile(t, root, "scripts/test_pyramid_registry.yaml")
		writeRepoFile(t, root, "scripts/test_pyramid_registry.yaml", regText+"\n---\nversion: 1\nscope: [prototype]\ntests: []\n")
		expectValidationFailure(t, root, "")
	})
	t.Run("malformed_yaml", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		writeRepoFile(t, root, "scripts/test_pyramid_registry.yaml", "version: [\n  bad: ::: [\n")
		expectValidationFailure(t, root, "")
	})
	t.Run("wrong_version_or_empty_tests", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml", "version: 1", "version: 2")
		expectValidationFailure(t, root, "version")
	})
}

func TestPyramidRegistry_InvalidLayerLaneAndScopeCombinationsFail(t *testing.T) {
	cases := []struct {
		name  string
		oldS  string
		newS  string
		subst string
	}{
		{"bad_layer_name", "    layer: integration", "    layer: mystery_layer", "layer"},
		{"bad_lane_name", "    lane: specialized", "    lane: nightly", "lane"},
		{"unit_layer_on_specialized_lane", "    layer: integration\n    lane: specialized", "    layer: unit\n    lane: specialized", "layer"},
		{"bad_goos_value", "    goos: windows", "    goos: solaris", "goos"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyRealPyramidRepo(t)
			replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml", tc.oldS, tc.newS)
			expectValidationFailure(t, root, tc.subst)
		})
	}

	t.Run("scope_without_prototype", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml", "scope: [prototype]", "scope: [other]")
		expectValidationFailure(t, root, "scope")
	})
	t.Run("scope_duplicate_entry", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml", "scope: [prototype]", "scope: [prototype, prototype]")
		expectValidationFailure(t, root, "scope")
	})
	t.Run("goos_build_tag_mismatch", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		// TestModeB_Spike lives in modeb_linux_test.go with prototype && linux tag.
		replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml",
			"    goos: linux", "    goos: windows")
		expectValidationFailure(t, root, "goos")
	})
	t.Run("goos_any_on_windows_only_file", func(t *testing.T) {
		root := copyRealPyramidRepo(t)
		// First windows entry in registry is a windows-only AppContainer test; flip goos to any.
		reg := readRepoFile(t, root, "scripts/test_pyramid_registry.yaml")
		idx := strings.Index(reg, "    goos: windows")
		if idx < 0 {
			t.Fatal("expected windows goos entry in registry")
		}
		reg = reg[:idx] + "    goos: any" + reg[idx+len("    goos: windows"):]
		writeRepoFile(t, root, "scripts/test_pyramid_registry.yaml", reg)
		expectValidationFailure(t, root, "goos")
	})
}

func TestPyramidRegistry_SpecializedWithoutEnvSkipGateRejected(t *testing.T) {
	root := copyRealPyramidRepo(t)
	// Remove t.Skip from TestWinLogonS266Characterization gate block: even with -skip broken, routine runs would execute it.
	replaceRepoFile(t, root, "prototype/winlogon_windows_test.go",
		"t.Skip(\"环境门禁：GOALOS_S266_CHARACTERIZATION=1", "t.Log(\"环境门禁已移除")
	expectValidationFailure(t, root, "gate")
}

func TestPyramidDiscovery_IgnoresNonTestFuncsAndRequiresBuildTags(t *testing.T) {
	root := copyRealPyramidRepo(t)
	writeRepoFile(t, root, "prototype/zz_ast_only_windows_test.go", "//go:build prototype && windows\n\npackage prototype\n\nimport \"testing\"\n\ntype fixtureRecv struct{}\n\nfunc TestMainHelperLike(m *testing.M) {}\nfunc BenchmarkPyramidHelper(b *testing.B) { b.Fatal(\"bench\") }\nfunc Testlowercase(t *testing.T) {}\nfunc (fixtureRecv) TestMethod(t *testing.T) {}\nfunc helperNotTest(t *testing.T) {}\n")
	if err := ValidateAll(root); err != nil {
		t.Fatalf("non-test functions must not require registry entries: %v", err)
	}

	// File missing //go:build constraint must fail closed in prototype scope.
	writeRepoFile(t, root, "prototype/zz_untagged_test.go", "package prototype\nimport \"testing\"\nfunc TestUntagged(t *testing.T) {}\n")
	expectValidationFailure(t, root, "go:build")
}

func TestPyramidLanes_SpecializedLeakIntoRoutineLanesRejected(t *testing.T) {
	cases := []struct {
		name string
		rel  string
		oldS string
		newS string
	}{
		{"windows_daily_sets_spike_env", ".github/workflows/windows-daily.yml", "          CI: \"true\"\n        shell: bash\n        run: |\n          log_file=prototype-dependency-load.log",
			"          CI: \"true\"\n          GOALOS_S266_SPIKE: \"1\"\n        shell: bash\n        run: |\n          log_file=prototype-dependency-load.log"},
		{"windows_daily_sets_characterization_env", ".github/workflows/windows-daily.yml",
			"          for i in 1 2 3 4 5; do", "          export GOALOS_S266_CHARACTERIZATION=1\n          for i in 1 2 3 4 5; do"},
		{"windows_daily_inline_spike_assignment", ".github/workflows/windows-daily.yml",
			"          for i in 1 2 3 4 5; do", "          GOALOS_S266_SPIKE=1 go test ./prototype/\n          for i in 1 2 3 4 5; do"},
		{"docker_publish_sets_spike_env", ".github/workflows/docker-publish.yml",
			"      - name: Vet\n        run: go vet ./...", "      - name: Vet\n        env:\n          GOALOS_S266_SPIKE: \"1\"\n        run: go vet ./..."},
		{"makefile_mentions_s266_env", "Makefile",
			"ci: lint build", "ci: lint build # GOALOS_S266_SPIKE"},
		{"makefile_ci_missing_pyramid_gate", "Makefile",
			"\t@bash scripts/check_test_pyramid.sh || exit 1\n", ""},
		{"windows_daily_drops_skip_flag", ".github/workflows/windows-daily.yml",
			`-skip "$skip_re"`, ""},
		{"windows_daily_hardcodes_partial_skip", ".github/workflows/windows-daily.yml",
			`skip_re=$(bash scripts/check_test_pyramid.sh --skip-regex)`, `skip_re='^(?:TestWinLogonZeroPrivilege)$'`},
		{"windows_daily_requires_winlogon_pass", ".github/workflows/windows-daily.yml",
			`grep -q -- '--- PASS: TestAppContainer_DependencyLoad' "$log_file"`,
			`grep -q -- '--- PASS: TestAppContainer_DependencyLoad' "$log_file"` + "\n            grep -q -- '--- PASS: TestWinLogonZeroPrivilege' \"$log_file\""},
		{"windows_daily_drops_skip_grep", ".github/workflows/windows-daily.yml",
			`grep -q -- '--- SKIP:' "$log_file"`, `grep -q -- '--- NONEXISTENT_MARKER:' "$log_file"`},
		{"windows_daily_reduces_run_count", ".github/workflows/windows-daily.yml",
			"for i in 1 2 3 4 5; do", "for i in 1; do"},
		{"windows_daily_increases_budget", ".github/workflows/windows-daily.yml",
			`value+0 <= 30.0`, `value+0 <= 60.0`},
		{"windows_daily_drops_routine_log_check", ".github/workflows/windows-daily.yml",
			`bash scripts/check_test_pyramid.sh --routine-log "$log_file"`, `true`},
		{"makefile_race_hardcodes_specialized_name", "Makefile",
			"-tags prototype", "-tags prototype -run TestWinLogonZeroPrivilege"},
		{"makefile_race_sets_spike_env", "Makefile",
			"-tags prototype", "GOALOS_S266_SPIKE=1 go test -tags prototype"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyRealPyramidRepo(t)
			replaceRepoFile(t, root, tc.rel, tc.oldS, tc.newS)
			expectValidationFailure(t, root, "")
		})
	}
}

// canonicalS266JobBlock 是与 windows-daily.yml 中手动专项 job 契约一致的标准 YAML 块（2 空格缩进 job 键）。
const canonicalS266JobBlock = `  s266-characterization:
    if: ${{ github.event_name == 'workflow_dispatch' }}
    runs-on: windows-latest
    timeout-minutes: 15
    permissions:
      contents: read
    steps:
      - name: Checkout
        uses: actions/checkout@v7
        with:
          persist-credentials: false

      - name: Verify checkout SHA matches GITHUB_SHA
        shell: bash
        run: |
          actual=$(git rev-parse HEAD)
          echo "dispatch_ref=${GITHUB_REF} workflow_run_sha=${GITHUB_SHA} checkout_head=$actual"
          if [ "$actual" != "$GITHUB_SHA" ]; then
            echo "::error::checked out HEAD ($actual) does not match GITHUB_SHA ($GITHUB_SHA)" >&2
            exit 1
          fi

      - name: Set up Go
        uses: actions/setup-go@v6
        with:
          go-version-file: go.mod

      - name: Test Pyramid design gate
        shell: bash
        run: bash scripts/check_test_pyramid.sh

      - name: Run S-266 characterization (classify available vs known-unavailable 127)
        shell: bash
        env:
          S266_LOG_DIR: tmp/s266_specialized
        run: bash scripts/run_s266_specialized.sh characterize
`

// canonicalRacePrototypeRecipeLine 是不带前导制表符的 race prototype 标准配方行。
const canonicalRacePrototypeRecipeLine = `@skip_re=$$(bash scripts/check_test_pyramid.sh --skip-regex) || { echo "make race: check_test_pyramid.sh --skip-regex failed" >&2; exit 1; }; set -- $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype; if [ -n "$$skip_re" ]; then set -- "$$@" -skip "$$skip_re"; fi; go test "$$@" ./prototype/`

// writeWindowsDailySpecializedJobFixture 在临时副本中移除独立 S-266 workflow，并把 windows-daily.yml
// 的 s266-characterization job 替换为 jobBlock（若原文件尚无该 job 则追加到 jobs 末尾）。
func writeWindowsDailySpecializedJobFixture(t *testing.T, root, jobBlock string) {
	t.Helper()
	legacy := filepath.Join(root, ".github", "workflows", "s266_winlogon_specialized.yml")
	if err := os.Remove(legacy); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove legacy standalone workflow in fixture: %v", err)
	}
	wfRel := ".github/workflows/windows-daily.yml"
	content := strings.ReplaceAll(readRepoFile(t, root, wfRel), "\r\n", "\n")
	if idx := strings.Index(content, "\n  s266-characterization:\n"); idx >= 0 {
		content = content[:idx+1]
	} else {
		content = strings.TrimRight(content, "\n") + "\n"
	}
	writeRepoFile(t, root, wfRel, content+jobBlock)
}

func replaceSpecializedJobBlock(t *testing.T, oldS, newS string) string {
	t.Helper()
	if strings.Count(canonicalS266JobBlock, oldS) != 1 {
		t.Fatalf("job block fixture old string %q must occur exactly once, count=%d", oldS, strings.Count(canonicalS266JobBlock, oldS))
	}
	return strings.Replace(canonicalS266JobBlock, oldS, newS, 1)
}

func TestPyramidLanes_WindowsDailyManualSpecializedJobPositiveModel(t *testing.T) {
	root := copyRealPyramidRepo(t)
	// 先断言旧模型缺陷：独立文件存在且 windows-daily 无 s266-characterization job 时本测试基线夹具显式构造新模型。
	writeWindowsDailySpecializedJobFixture(t, root, canonicalS266JobBlock)
	if err := ValidateAll(root); err != nil {
		t.Fatalf("valid manual-job model on windows-daily.yml without standalone workflow must pass ValidateAll: %v", err)
	}

	// 真实仓库基线也必须满足新模型：独立文件已删除、windows-daily.yml 内含合法 s266-characterization job。
	realRoot := realRepoRoot(t)
	if _, err := os.Stat(filepath.Join(realRoot, ".github", "workflows", "s266_winlogon_specialized.yml")); !os.IsNotExist(err) {
		t.Fatalf("standalone .github/workflows/s266_winlogon_specialized.yml must be deleted from real repo, stat err=%v", err)
	}
	if err := ValidateAll(realRoot); err != nil {
		t.Fatalf("real repo ValidateAll failed: %v", err)
	}
}

func TestPyramidLanes_StandaloneSpecializedWorkflowReturnRejected(t *testing.T) {
	legacyWF := `name: S266 Standalone

on:
  workflow_dispatch:
    inputs:
      target_sha:
        required: true
        type: string

permissions:
  contents: read

jobs:
  s266-specialized:
    runs-on: windows-latest
    timeout-minutes: 15
    steps:
      - uses: actions/checkout@v7
        with:
          ref: ${{ inputs.target_sha }}
          persist-credentials: false
      - name: Design gate
        shell: bash
        run: bash scripts/check_test_pyramid.sh
      - name: Characterize
        shell: bash
        run: bash scripts/run_s266_specialized.sh characterize
`
	cases := []struct {
		name  string
		write func(t *testing.T, root string)
	}{
		{"legacy_filename_restored_runner_free_content", func(t *testing.T, root string) {
			// 仅文件名即禁止：即使内容完全不调用 runner/不写测试名/不设 env，也不得存在该独立文件。
			w := "name: Placeholder at legacy S266 path\non:\n  workflow_dispatch:\njobs:\n  placeholder:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo placeholder\n"
			writeRepoFile(t, root, ".github/workflows/s266_winlogon_specialized.yml", w)
		}},
		{"legacy_filename_restored", func(t *testing.T, root string) {
			writeRepoFile(t, root, ".github/workflows/s266_winlogon_specialized.yml", legacyWF)
		}},
		{"renamed_standalone_workflow_using_runner", func(t *testing.T, root string) {
			w := "name: Renamed S266\non:\n  workflow_dispatch:\npermissions:\n  contents: read\njobs:\n  s266-renamed:\n    runs-on: windows-latest\n    timeout-minutes: 15\n    steps:\n      - uses: actions/checkout@v7\n        with:\n          persist-credentials: false\n      - name: Characterize\n        shell: bash\n        run: bash scripts/run_s266_specialized.sh characterize\n"
			writeRepoFile(t, root, ".github/workflows/winlogon_manual.yml", w)
		}},
		{"renamed_standalone_workflow_inline_env_gate", func(t *testing.T, root string) {
			w := "name: Inline S266\non:\n  workflow_dispatch:\njobs:\n  inline-s266:\n    runs-on: windows-latest\n    steps:\n      - shell: bash\n        run: GOALOS_S266_CHARACTERIZATION=1 go test -tags prototype -run Probe ./prototype/\n"
			writeRepoFile(t, root, ".github/workflows/inline_s266.yml", w)
		}},
		{"renamed_standalone_workflow_hardcodes_test_name", func(t *testing.T, root string) {
			w := "name: Hardcode S266\non:\n  workflow_dispatch:\njobs:\n  hard-s266:\n    runs-on: windows-latest\n    steps:\n      - shell: bash\n        run: go test -tags prototype -run '^TestWinLogonS266Characterization$' ./prototype/\n"
			writeRepoFile(t, root, ".github/workflows/hardcode_s266.yml", w)
		}},
		{"other_existing_workflow_invokes_runner", func(t *testing.T, root string) {
			replaceRepoFile(t, root, ".github/workflows/docker-publish.yml",
				"          bash scripts/check_test_pyramid.sh\n", "          bash scripts/run_s266_specialized.sh characterize\n")
		}},
		{"job_s266_characterization_outside_windows_daily", func(t *testing.T, root string) {
			w := "name: Other S266 job\non:\n  workflow_dispatch:\njobs:\n" + canonicalS266JobBlock
			writeRepoFile(t, root, ".github/workflows/other_s266_job.yml", w)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyRealPyramidRepo(t)
			writeWindowsDailySpecializedJobFixture(t, root, canonicalS266JobBlock)
			if err := ValidateAll(root); err != nil {
				t.Fatalf("positive control fixture must pass before mutation: %v", err)
			}
			tc.write(t, root)
			expectValidationFailure(t, root, "")
		})
	}
}

func TestPyramidLanes_SpecializedWorkflowContractFailClosed(t *testing.T) {
	wdRel := ".github/workflows/windows-daily.yml"
	type mutation struct {
		name     string
		jobOld   string
		jobNew   string
		wfOld    string
		wfNew    string
		mutateWF func(t *testing.T, root string)
	}
	cases := []mutation{
		{name: "job_if_removed", jobOld: "    if: ${{ github.event_name == 'workflow_dispatch' }}\n", jobNew: ""},
		{name: "job_if_push_or_dispatch", jobOld: "if: ${{ github.event_name == 'workflow_dispatch' }}", jobNew: "if: ${{ github.event_name == 'workflow_dispatch' || github.event_name == 'push' }}"},
		{name: "job_if_without_expression_braces", jobOld: "if: ${{ github.event_name == 'workflow_dispatch' }}", jobNew: "if: github.event_name == 'workflow_dispatch'"},
		{name: "job_id_renamed", jobOld: "  s266-characterization:\n", jobNew: "  s266-specialized:\n"},
		{name: "job_runs_on_not_windows_latest", jobOld: "    runs-on: windows-latest\n", jobNew: "    runs-on: ubuntu-latest\n"},
		{name: "job_timeout_increased", jobOld: "    timeout-minutes: 15\n", jobNew: "    timeout-minutes: 30\n"},
		{name: "job_timeout_missing", jobOld: "    timeout-minutes: 15\n", jobNew: ""},
		{name: "job_permissions_removed", jobOld: "    permissions:\n      contents: read\n", jobNew: ""},
		{name: "job_permissions_write", jobOld: "      contents: read\n", jobNew: "      contents: write\n"},
		{name: "job_permissions_extra_write_scope", jobOld: "      contents: read\n", jobNew: "      contents: read\n      packages: write\n"},
		{name: "job_continue_on_error", jobOld: "    timeout-minutes: 15\n", jobNew: "    timeout-minutes: 15\n    continue-on-error: true\n"},
		{name: "job_needs_added", jobOld: "    timeout-minutes: 15\n", jobNew: "    timeout-minutes: 15\n    needs: windows-build-test\n"},
		{name: "checkout_persist_credentials_true", jobOld: "          persist-credentials: false\n", jobNew: "          persist-credentials: true\n"},
		{name: "checkout_persist_credentials_removed", jobOld: "          persist-credentials: false\n", jobNew: ""},
		{name: "checkout_ref_pinned_to_branch", jobOld: "          persist-credentials: false\n", jobNew: "          persist-credentials: false\n          ref: main\n"},
		{name: "sha_verify_short_head_instead_of_exact", jobOld: "actual=$(git rev-parse HEAD)", jobNew: "actual=$(git rev-parse --short HEAD)"},
		{name: "sha_verify_comparator_inverted", jobOld: `if [ "$actual" != "$GITHUB_SHA" ]`, jobNew: `if [ "$actual" = "$GITHUB_SHA" ]`},
		{name: "sha_verify_compares_to_non_github_sha", jobOld: `if [ "$actual" != "$GITHUB_SHA" ]`, jobNew: `if [ "$actual" != "0000000000000000000000000000000000000000" ]`},
		{name: "sha_verify_mismatch_does_not_exit", jobOld: "            exit 1\n", jobNew: "            echo mismatch-ignored\n"},
		{name: "sha_verify_dispatch_log_removed", jobOld: "          echo \"dispatch_ref=${GITHUB_REF} workflow_run_sha=${GITHUB_SHA} checkout_head=$actual\"\n", jobNew: ""},
		{name: "sha_verify_env_override_attempt", jobOld: "      - name: Verify checkout SHA matches GITHUB_SHA\n", jobNew: "      - name: Verify checkout SHA matches GITHUB_SHA\n        env:\n          GITHUB_SHA: bogus\n"},
		{name: "setup_go_not_from_go_mod", jobOld: "          go-version-file: go.mod\n", jobNew: "          go-version-file: go.sum\n"},
		{name: "setup_go_step_removed", jobOld: "      - name: Set up Go\n        uses: actions/setup-go@v6\n        with:\n          go-version-file: go.mod\n\n", jobNew: ""},
		{name: "design_gate_command_replaced", jobOld: "        run: bash scripts/check_test_pyramid.sh\n", jobNew: "        run: echo design-gate-skipped\n"},
		{name: "design_gate_step_conditional_if", jobOld: "      - name: Test Pyramid design gate\n", jobNew: "      - name: Test Pyramid design gate\n        if: false\n"},
		{name: "characterize_step_conditional_on_event", jobOld: "      - name: Run S-266 characterization (classify available vs known-unavailable 127)\n", jobNew: "      - name: Run S-266 characterization (classify available vs known-unavailable 127)\n        if: ${{ github.event_name == 'push' }}\n"},
		{name: "characterize_step_condition_false", jobOld: "      - name: Run S-266 characterization (classify available vs known-unavailable 127)\n", jobNew: "      - name: Run S-266 characterization (classify available vs known-unavailable 127)\n        if: false\n"},
		{name: "characterize_continue_on_error_step", jobOld: "      - name: Run S-266 characterization (classify available vs known-unavailable 127)\n", jobNew: "      - name: Run S-266 characterization (classify available vs known-unavailable 127)\n        continue-on-error: true\n"},
		{name: "characterize_swallows_failure", jobOld: "        run: bash scripts/run_s266_specialized.sh characterize\n", jobNew: "        run: bash scripts/run_s266_specialized.sh characterize || true\n"},
		{name: "characterize_inline_go_test", jobOld: "        run: bash scripts/run_s266_specialized.sh characterize\n", jobNew: "        run: go test -tags prototype ./prototype/\n"},
		{name: "characterize_replaced_by_hypothesis_run", jobOld: "        run: bash scripts/run_s266_specialized.sh characterize\n", jobNew: "        run: bash scripts/run_s266_specialized.sh hypothesis\n"},
		{name: "hypothesis_step_appended", jobOld: "        run: bash scripts/run_s266_specialized.sh characterize\n", jobNew: "        run: bash scripts/run_s266_specialized.sh characterize\n\n      - name: Optional original hypothesis\n        shell: bash\n        run: bash scripts/run_s266_specialized.sh hypothesis\n"},
		{name: "optional_hypothesis_step_with_input_if", jobOld: "        run: bash scripts/run_s266_specialized.sh characterize\n", jobNew: "        run: bash scripts/run_s266_specialized.sh characterize\n\n      - name: Optional original hypothesis\n        if: ${{ inputs.run_original_hypothesis }}\n        shell: bash\n        run: bash scripts/run_s266_specialized.sh hypothesis\n"},
		{name: "extra_step_appended", jobOld: "        run: bash scripts/run_s266_specialized.sh characterize\n", jobNew: "        run: bash scripts/run_s266_specialized.sh characterize\n\n      - name: Extra step\n        run: echo extra\n"},
		{name: "step_env_sets_specialized_gate", jobOld: "          S266_LOG_DIR: tmp/s266_specialized\n", jobNew: "          S266_LOG_DIR: tmp/s266_specialized\n          GOALOS_S266_CHARACTERIZATION: \"1\"\n"},

		// workflow 级触发器与例行 job 边界。
		{wfOld: "  push:\n", wfNew: "  pull_request:\n", name: "push_trigger_removed"},
		{wfOld: "  schedule:\n", wfNew: "  schedule_disabled_for_test:\n", name: "schedule_trigger_removed"},
		{wfOld: "  workflow_dispatch:\n", wfNew: "  workflow_dispatch_disabled_for_test:\n", name: "workflow_dispatch_trigger_removed"},
		{wfOld: "  workflow_dispatch:\n", wfNew: "  workflow_dispatch:\n    inputs:\n      target_sha:\n        required: true\n        type: string\n", name: "workflow_dispatch_target_sha_input_added"},
		{wfOld: "  workflow_dispatch:\n", wfNew: "  workflow_dispatch:\n    inputs:\n      run_original_hypothesis:\n        type: boolean\n        default: false\n", name: "run_original_hypothesis_input_restored"},
		{wfOld: "jobs:\n  windows-build-test:\n", wfNew: "jobs:\n  windows-build-test:\n    if: ${{ github.event_name == 'workflow_dispatch' }}\n", name: "routine_job_made_dispatch_only"},
		{wfOld: "  windows-build-test:\n", wfNew: "  windows-build-test:\n    needs: s266-characterization\n", name: "routine_job_needs_specialized_job"},
		{mutateWF: func(t *testing.T, root string) {
			replaceRepoFile(t, root, wdRel, "      - name: Vet\n        run: go vet ./...\n",
				"      - name: Vet\n        run: go vet ./...\n\n      - name: Sneaky specialized\n        shell: bash\n        run: bash scripts/run_s266_specialized.sh characterize\n")
		}, name: "routine_job_invokes_specialized_runner"},
		{mutateWF: func(t *testing.T, root string) {
			writeRepoFile(t, root, wdRel, strings.TrimRight(readRepoFile(t, root, wdRel), "\n")+"\n"+strings.Replace(canonicalS266JobBlock, "  s266-characterization:", "  second-s266-characterization:", 1))
		}, name: "second_specialized_job_added"},
		{mutateWF: func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, ".github", "workflows", "windows-daily.yml")); err != nil {
				t.Fatalf("remove windows-daily.yml: %v", err)
			}
		}, name: "windows_daily_workflow_missing"},
	}

	positiveRoot := copyRealPyramidRepo(t)
	writeWindowsDailySpecializedJobFixture(t, positiveRoot, canonicalS266JobBlock)
	if err := ValidateAll(positiveRoot); err != nil {
		t.Fatalf("positive control for job mutation table must pass ValidateAll before applying mutations: %v", err)
	}
	positiveWFBytes := readRepoFile(t, positiveRoot, wdRel)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyRealPyramidRepo(t)
			jobBlock := canonicalS266JobBlock
			if tc.jobOld != "" {
				jobBlock = replaceSpecializedJobBlock(t, tc.jobOld, tc.jobNew)
			}
			writeWindowsDailySpecializedJobFixture(t, root, jobBlock)
			if tc.wfOld != "" {
				replaceRepoFile(t, root, wdRel, tc.wfOld, tc.wfNew)
			}
			if tc.mutateWF != nil {
				tc.mutateWF(t, root)
			}
			afterWFBytes, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(wdRel)))
			if readErr == nil && string(afterWFBytes) == positiveWFBytes {
				t.Fatalf("mutation %s did not change windows-daily.yml fixture", tc.name)
			}
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatalf("read mutated windows-daily.yml: %v", readErr)
			}
			err := ValidateAll(root)
			if err == nil {
				t.Fatalf("ValidateAll unexpectedly passed mutated job/workflow model for %s", tc.name)
			}
			t.Logf("mutation rejected as expected: %v", err)
		})
	}
}

func setMakefileRacePrototypeRecipe(t *testing.T, root, recipeLine string) {
	t.Helper()
	data := strings.ReplaceAll(readRepoFile(t, root, "Makefile"), "\r\n", "\n")
	lines := strings.Split(data, "\n")
	inRace := false
	replaced := false
	for i, line := range lines {
		if !inRace {
			if line == "race:" || strings.HasPrefix(line, "race: ") {
				inRace = true
			}
			continue
		}
		if strings.HasPrefix(line, "\t") {
			if strings.Contains(line, "./prototype/") {
				if replaced {
					t.Fatalf("fixture race target has multiple prototype recipe lines")
				}
				lines[i] = "\t" + recipeLine
				replaced = true
			}
			continue
		}
		if strings.TrimSpace(line) != "" {
			break
		}
	}
	if !replaced {
		t.Fatalf("fixture Makefile race prototype recipe line not found")
	}
	writeRepoFile(t, root, "Makefile", strings.Join(lines, "\n"))
}

func TestPyramidMakefile_RacePrototypeRecipeExclusionContract(t *testing.T) {
	root := copyRealPyramidRepo(t)
	setMakefileRacePrototypeRecipe(t, root, canonicalRacePrototypeRecipeLine)
	if err := ValidateAll(root); err != nil {
		t.Fatalf("canonical Makefile race prototype recipe must pass ValidateAll: %v", err)
	}

	realMk := readRepoFile(t, realRepoRoot(t), "Makefile")
	realRecipe := makefileTargetRecipe(strings.ReplaceAll(realMk, "\r\n", "\n"), "race")
	if !strings.Contains(realRecipe, "\t"+canonicalRacePrototypeRecipeLine+"\n") {
		t.Fatalf("real Makefile race prototype recipe does not match canonical registry-derived conditional -skip line:\n%s", realRecipe)
	}

	cases := []struct {
		name string
		line string
	}{
		{"original_line_without_skip", "go test $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype ./prototype/"},
		{"parse_time_shell_skip_regex", "@skip_re=$(shell bash scripts/check_test_pyramid.sh --skip-regex); go test $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype -skip \"$$skip_re\" ./prototype/"},
		{"command_substitution_without_fail_closed_guard", `@skip_re=$$(bash scripts/check_test_pyramid.sh --skip-regex); set -- $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype; if [ -n "$$skip_re" ]; then set -- "$$@" -skip "$$skip_re"; fi; go test "$$@" ./prototype/`},
		{"checker_failure_swallowed_with_or_true", `@skip_re=$$(bash scripts/check_test_pyramid.sh --skip-regex || true); set -- $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype; if [ -n "$$skip_re" ]; then set -- "$$@" -skip "$$skip_re"; fi; go test "$$@" ./prototype/`},
		{"unconditional_skip_empty_string_risk", `@skip_re=$$(bash scripts/check_test_pyramid.sh --skip-regex) || { echo fail >&2; exit 1; }; set -- $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype -skip "$$skip_re"; go test "$$@" ./prototype/`},
		{"skip_flag_dropped_from_conditional", `@skip_re=$$(bash scripts/check_test_pyramid.sh --skip-regex) || { echo "make race: check_test_pyramid.sh --skip-regex failed" >&2; exit 1; }; set -- $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype; if [ -n "$$skip_re" ]; then set -- "$$@" -count=1; fi; go test "$$@" ./prototype/`},
		{"hardcoded_partial_skip_regex", `@skip_re='^(?:TestWinLogonZeroPrivilege)$'; set -- $(RACE_PACKAGE_FLAGS) -count=1 -timeout 60s -tags prototype; if [ -n "$$skip_re" ]; then set -- "$$@" -skip "$$skip_re"; fi; go test "$$@" ./prototype/`},
		{"timeout_increased_to_120s", strings.Replace(canonicalRacePrototypeRecipeLine, "-timeout 60s", "-timeout 120s", 1)},
		{"timeout_increased_to_180s", strings.Replace(canonicalRacePrototypeRecipeLine, "-timeout 60s", "-timeout 180s", 1)},
		{"race_package_flags_dropped", strings.Replace(canonicalRacePrototypeRecipeLine, "$(RACE_PACKAGE_FLAGS) ", "", 1)},
		{"count_1_dropped", strings.Replace(canonicalRacePrototypeRecipeLine, "-count=1 ", "", 1)},
		{"run_filter_added", strings.Replace(canonicalRacePrototypeRecipeLine, "go test", "go test -run TestAppContainer_DependencyLoad", 1)},
		{"hardcoded_specialized_test_name_in_recipe", strings.Replace(canonicalRacePrototypeRecipeLine, "go test", "go test -skip TestWinLogonZeroPrivilege", 1)},
		{"specialized_env_set_in_race_recipe", strings.Replace(canonicalRacePrototypeRecipeLine, "set --", "GOALOS_S266_SPIKE=1; set --", 1)},
		{"wrong_package_path", strings.Replace(canonicalRacePrototypeRecipeLine, "./prototype/", "./internal/...", 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyRealPyramidRepo(t)
			writeWindowsDailySpecializedJobFixture(t, root, canonicalS266JobBlock)
			setMakefileRacePrototypeRecipe(t, root, tc.line)
			expectValidationFailure(t, root, "")
		})
	}
}

// runMakefileRacePrototypeRecipe 用真实 make -n 展开 race 配方行，并在真实 bash 中执行该展开行；
// 通过 bash 函数桩截获 go（记录 NUL 分隔的真实 argv）与可选截获 check_test_pyramid.sh。
func runMakefileRacePrototypeRecipe(t *testing.T, makeArgs []string, envExtra []string) (int, []string, string) {
	t.Helper()
	root := realRepoRoot(t)
	mkCmd := exec.Command("make", makeArgs...)
	mkCmd.Dir = root
	mkOut, err := mkCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make %v failed: %v\n%s", makeArgs, err, string(mkOut))
	}
	var recipeLine string
	for _, raw := range strings.Split(strings.ReplaceAll(string(mkOut), "\r\n", "\n"), "\n") {
		if strings.Contains(raw, "./prototype/") && !strings.HasPrefix(strings.TrimSpace(raw), "echo ") {
			recipeLine = strings.TrimSpace(raw)
		}
	}
	if recipeLine == "" || strings.Contains(recipeLine, "\n") {
		t.Fatalf("could not extract single prototype recipe command from make -n output:\n%s", string(mkOut))
	}

	harness := `
go() {
  if [ -n "${STUB_GO_ARGS_FILE:-}" ]; then
    printf '%s\0' "$@" > "$STUB_GO_ARGS_FILE"
  fi
  return "${STUB_GO_RC:-0}"
}
bash() {
  if [ "${STUB_BASH_PASSTHRU:-}" = "1" ]; then
    command bash "$@"
    return $?
  fi
  if [ "${1:-}" = "scripts/check_test_pyramid.sh" ] && [ "${2:-}" = "--skip-regex" ]; then
    if [ -n "${STUB_SKIP_STDOUT_SET:-}" ]; then
      printf '%s\n' "${STUB_SKIP_STDOUT:-}"
    fi
    return "${STUB_SKIP_RC:-0}"
  fi
  command bash "$@"
}
`
	argsFile := filepath.Join(t.TempDir(), "go_args.bin")
	script := harness + "\n" + recipeLine + "\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "STUB_GO_ARGS_FILE="+argsFile)
	cmd.Env = append(cmd.Env, envExtra...)
	out, runErr := cmd.CombinedOutput()
	rc := 0
	if runErr != nil {
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			rc = exitErr.ExitCode()
		} else {
			t.Fatalf("bash recipe execution failed to start: %v", runErr)
		}
	}

	var args []string
	if raw, err := os.ReadFile(argsFile); err == nil {
		parts := strings.Split(string(raw), "\x00")
		args = parts[:len(parts)-1]
	} else if !os.IsNotExist(err) {
		t.Fatalf("read stub go argv file: %v", err)
	}
	return rc, args, string(out)
}

func TestPyramidMakefile_RacePrototypeRecipeShellBehavior(t *testing.T) {
	reg, err := LoadRegistry(filepath.Join(realRepoRoot(t), filepath.FromSlash("scripts/test_pyramid_registry.yaml")))
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	winSkip, err := SpecializedSkipRegex(reg, "windows")
	if err != nil {
		t.Fatalf("SpecializedSkipRegex windows: %v", err)
	}
	linuxSkip, err := SpecializedSkipRegex(reg, "linux")
	if err != nil {
		t.Fatalf("SpecializedSkipRegex linux: %v", err)
	}
	if winSkip != `^(?:TestWinLogonS266Characterization|TestWinLogonZeroPrivilege)$` {
		t.Fatalf("windows skip regex = %q", winSkip)
	}

	t.Run("windows_race_excludes_both_specialized_with_p1_and_60s", func(t *testing.T) {
		rc, args, out := runMakefileRacePrototypeRecipe(t, []string{"-n", "race", "RACE_PACKAGE_FLAGS=-p 1"}, []string{
			"STUB_SKIP_STDOUT_SET=1", "STUB_SKIP_STDOUT=" + winSkip, "STUB_SKIP_RC=0",
		})
		if rc != 0 {
			t.Fatalf("recipe exit=%d out=%s", rc, out)
		}
		want := []string{"test", "-p", "1", "-count=1", "-timeout", "60s", "-tags", "prototype", "-skip", winSkip, "./prototype/"}
		if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("go argv mismatch:\n got=%q\nwant=%q", args, want)
		}
	})

	t.Run("linux_flags_with_empty_match_regex_skips_nothing", func(t *testing.T) {
		rc, args, out := runMakefileRacePrototypeRecipe(t, []string{"-n", "race", "RACE_PACKAGE_FLAGS="}, []string{
			"STUB_SKIP_STDOUT_SET=1", "STUB_SKIP_STDOUT=" + linuxSkip, "STUB_SKIP_RC=0",
		})
		if rc != 0 {
			t.Fatalf("recipe exit=%d out=%s", rc, out)
		}
		want := []string{"test", "-count=1", "-timeout", "60s", "-tags", "prototype", "-skip", linuxSkip, "./prototype/"}
		if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("linux go argv mismatch:\n got=%q\nwant=%q", args, want)
		}
		skipRe := regexp.MustCompile(args[7])
		for _, e := range reg.Tests {
			if skipRe.MatchString(e.Name) {
				t.Fatalf("linux skip regex must not skip registered test %s", e.Name)
			}
		}
	})

	t.Run("empty_skip_re_omits_skip_flag_entirely", func(t *testing.T) {
		rc, args, out := runMakefileRacePrototypeRecipe(t, []string{"-n", "race", "RACE_PACKAGE_FLAGS="}, []string{
			"STUB_SKIP_STDOUT_SET=1", "STUB_SKIP_STDOUT=", "STUB_SKIP_RC=0",
		})
		if rc != 0 {
			t.Fatalf("recipe exit=%d out=%s", rc, out)
		}
		want := []string{"test", "-count=1", "-timeout", "60s", "-tags", "prototype", "./prototype/"}
		if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("empty skip_re go argv mismatch:\n got=%q\nwant=%q", args, want)
		}
	})

	t.Run("checker_failure_is_fail_closed_and_go_never_runs", func(t *testing.T) {
		rc, args, out := runMakefileRacePrototypeRecipe(t, []string{"-n", "race"}, []string{
			"STUB_SKIP_STDOUT_SET=1", "STUB_SKIP_STDOUT=^$", "STUB_SKIP_RC=7",
		})
		if rc == 0 {
			t.Fatalf("checker failure must make recipe fail closed, got rc=0 out=%s", out)
		}
		if len(args) != 0 {
			t.Fatalf("go test must NOT run when --skip-regex fails, got argv=%q", args)
		}
	})

	t.Run("real_check_test_pyramid_passthrough_matches_host_goos", func(t *testing.T) {
		rc, args, out := runMakefileRacePrototypeRecipe(t, []string{"-n", "race"}, []string{"STUB_BASH_PASSTHRU=1"})
		if rc != 0 {
			t.Fatalf("real --skip-regex passthrough failed rc=%d out=%s", rc, out)
		}
		wantSkip, err := SpecializedSkipRegex(reg, runtime.GOOS)
		if err != nil {
			t.Fatalf("SpecializedSkipRegex host goos: %v", err)
		}
		want := []string{"test", "-count=1", "-timeout", "60s", "-tags", "prototype"}
		if runtime.GOOS == "windows" {
			want = []string{"test", "-p", "1", "-count=1", "-timeout", "60s", "-tags", "prototype"}
		}
		want = append(want, "-skip", wantSkip, "./prototype/")
		if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("passthrough go argv mismatch for host %s:\n got=%q\nwant=%q", runtime.GOOS, args, want)
		}
	})
}

func TestPyramidRegistry_SpecializedExclusionTracksRegistryDrift(t *testing.T) {
	root := copyRealPyramidRepo(t)
	writeWindowsDailySpecializedJobFixture(t, root, canonicalS266JobBlock)
	setMakefileRacePrototypeRecipe(t, root, canonicalRacePrototypeRecipeLine)

	extraTest := "//go:build prototype && windows\n\npackage prototype\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestAppContainer_DriftExtraSpecializedProbe(t *testing.T) {\n\tif os.Getenv(\"GOALOS_DRIFT_PROBE\") != \"1\" {\n\t\tt.Skip(\"env gate\")\n\t}\n\tt.Fatal(\"opt-in probe\")\n}\n"
	writeRepoFile(t, root, "prototype/zz_drift_windows_test.go", extraTest)
	regRel := "scripts/test_pyramid_registry.yaml"
	extraEntry := "  - name: TestAppContainer_DriftExtraSpecializedProbe\n    file: prototype/zz_drift_windows_test.go\n    layer: integration\n    lane: specialized\n    goos: windows\n"
	writeRepoFile(t, root, regRel, strings.TrimRight(readRepoFile(t, root, regRel), "\n")+"\n"+extraEntry)

	if err := ValidateAll(root); err != nil {
		t.Fatalf("registry with additional valid specialized test must pass ValidateAll (checker must not hardcode 2 names): %v", err)
	}
	var out, errOut strings.Builder
	if code := TestPyramidCLI([]string{"check", "-root", root, "-goos", "windows", "-skip-regex"}, &out, &errOut); code != 0 {
		t.Fatalf("CLI -goos windows -skip-regex exit=%d err=%s", code, errOut.String())
	}
	re := regexp.MustCompile(strings.TrimSpace(out.String()))
	for _, name := range []string{"TestWinLogonZeroPrivilege", "TestWinLogonS266Characterization", "TestAppContainer_DriftExtraSpecializedProbe"} {
		if !re.MatchString(name) {
			t.Fatalf("derived windows skip regex %q missing specialized test %s", re.String(), name)
		}
	}
	for _, name := range []string{"TestAppContainer_DependencyLoad", "TestModeB_Spike", "TestRuntime_WarmPool_ZeroingCalled"} {
		if re.MatchString(name) {
			t.Fatalf("derived windows skip regex %q wrongly excludes non-specialized test %s", re.String(), name)
		}
	}
	// Linux 视角：新增的 windows specialized 条目不适用于 Linux，Linux 排除集仍为空匹配。
	var outLin strings.Builder
	if code := TestPyramidCLI([]string{"check", "-root", root, "-goos", "linux", "-skip-regex"}, &outLin, &errOut); code != 0 {
		t.Fatalf("CLI -goos linux -skip-regex exit=%d", code)
	}
	linRe := regexp.MustCompile(strings.TrimSpace(outLin.String()))
	for _, e := range mustLoadRegistry(t, root).Tests {
		if goosApplies(e.GOOS, "linux") && linRe.MatchString(e.Name) {
			t.Fatalf("linux skip regex must not match linux-applicable test %s", e.Name)
		}
	}

	// 注册表 lane 改回 platform 后，派生 -skip 集合同步收缩，绝不留陈旧硬编码排除项。
	extraEntryPlatform := strings.Replace(extraEntry, "lane: specialized", "lane: platform", 1)
	replaceRepoFile(t, root, regRel, extraEntry, extraEntryPlatform)
	reg, err := LoadRegistry(filepath.Join(root, filepath.FromSlash(regRel)))
	if err != nil {
		t.Fatalf("LoadRegistry after lane flip: %v", err)
	}
	driftReStr, err := SpecializedSkipRegex(reg, "windows")
	if err != nil {
		t.Fatalf("SpecializedSkipRegex after lane flip: %v", err)
	}
	driftRe := regexp.MustCompile(driftReStr)
	if driftRe.MatchString("TestAppContainer_DriftExtraSpecializedProbe") {
		t.Fatalf("platform-lane entry must not remain in specialized skip regex: %q", driftReStr)
	}
	if !driftRe.MatchString("TestWinLogonZeroPrivilege") || !driftRe.MatchString("TestWinLogonS266Characterization") {
		t.Fatalf("remaining specialized tests must still be skipped: %q", driftReStr)
	}
}

func mustLoadRegistry(t *testing.T, root string) *Registry {
	t.Helper()
	reg, err := LoadRegistry(filepath.Join(root, filepath.FromSlash("scripts/test_pyramid_registry.yaml")))
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	return reg
}

func TestPyramidLanes_SpecializedRunnerScriptFailClosed(t *testing.T) {
	shRel := "scripts/run_s266_specialized.sh"
	cases := []struct {
		name string
		oldS string
		newS string
	}{
		{"timeout_increased", `-timeout 60s -tags prototype -run '^TestWinLogonS266Characterization$'`, `-timeout 120s -tags prototype -run '^TestWinLogonS266Characterization$'`},
		{"characterization_run_filter_broadened", `-tags prototype -run '^TestWinLogonS266Characterization$' ./prototype/`, `-tags prototype -run 'TestWinLogon' ./prototype/`},
		{"characterization_spike_not_cleared", `export GOALOS_S266_CHARACTERIZATION=1 GOALOS_S266_SPIKE="" CI="true"`, `export GOALOS_S266_CHARACTERIZATION=1 CI="true"`},
		{"characterization_verifier_removed", "s266verify -mode characterize", "s266verify_disabled"},
		{"hypothesis_verifier_removed", "s266verify -mode hypothesis", "s266verify_disabled"},
		{"go_test_exit_ignored", `if [ "$status" -ne 0 ]; then`, `if false; then`},
		{"silent_failure_pipe", "cat \"$log\"", "cat \"$log\" || true"},
		{"hypothesis_run_filter_broadened", `-tags prototype -run '^TestWinLogonZeroPrivilege$' ./prototype/`, `-tags prototype -run 'TestWinLogon' ./prototype/`},
		{"hypothesis_characterization_not_cleared", `export GOALOS_S266_SPIKE=1 GOALOS_S266_CHARACTERIZATION="" CI="true"`, `export GOALOS_S266_SPIKE=1 CI="true"`},
		{"hypothesis_timeout_increased", `-timeout 60s -tags prototype -run '^TestWinLogonZeroPrivilege$'`, `-timeout 120s -tags prototype -run '^TestWinLogonZeroPrivilege$'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyRealPyramidRepo(t)
			replaceRepoFile(t, root, shRel, tc.oldS, tc.newS)
			expectValidationFailure(t, root, "")
		})
	}
}

func TestPyramidCLISkipRegexPrintsOnlyRegexAndFailsClosed(t *testing.T) {
	root := copyRealPyramidRepo(t)
	var out, errOut strings.Builder
	// 显式 Windows 目标：精确排除注册的两个 S-266 专项测试（原断言保留）。
	code := TestPyramidCLI([]string{"check", "-root", root, "-goos", "windows", "-skip-regex"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("CLI skip-regex -goos windows exit=%d stderr=%s", code, errOut.String())
	}
	got := strings.TrimSpace(out.String())
	if got != `^(?:TestWinLogonS266Characterization|TestWinLogonZeroPrivilege)$` {
		t.Fatalf("unexpected stdout for windows skip-regex (must be regex only): %q", out.String())
	}

	// 显式 Linux 目标：无适用 specialized 测试，返回 ^$ 不匹配任何注册测试名。
	out.Reset()
	errOut.Reset()
	code = TestPyramidCLI([]string{"check", "-root", root, "-goos", "linux", "-skip-regex"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("CLI skip-regex -goos linux exit=%d stderr=%s", code, errOut.String())
	}
	linGot := strings.TrimSpace(out.String())
	linRe := regexp.MustCompile(linGot)
	for _, e := range mustLoadRegistry(t, root).Tests {
		if goosApplies(e.GOOS, "linux") && linRe.MatchString(e.Name) {
			t.Fatalf("linux skip regex %q must not match linux-applicable test %s", linGot, e.Name)
		}
	}

	// 默认（不传 -goos）跟随宿主 runtime.GOOS：在 Windows 上排除两个 WinLogon 专项，在 Linux 上不排除任何测试。
	out.Reset()
	errOut.Reset()
	code = TestPyramidCLI([]string{"check", "-root", root, "-skip-regex"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("CLI default skip-regex exit=%d stderr=%s", code, errOut.String())
	}
	reg := mustLoadRegistry(t, root)
	wantHost, err := SpecializedSkipRegex(reg, runtime.GOOS)
	if err != nil {
		t.Fatalf("SpecializedSkipRegex host: %v", err)
	}
	if strings.TrimSpace(out.String()) != wantHost {
		t.Fatalf("default skip-regex = %q, want host goos=%s regex %q", out.String(), runtime.GOOS, wantHost)
	}

	// Break registry: --skip-regex must fail when registry invalid and emit NOTHING to stdout.
	replaceRepoFile(t, root, "scripts/test_pyramid_registry.yaml", "version: 1", "version: 99")
	out.Reset()
	errOut.Reset()
	code = TestPyramidCLI([]string{"check", "-root", root, "-goos", "windows", "-skip-regex"}, &out, &errOut)
	if code == 0 {
		t.Fatal("CLI skip-regex must fail when registry invalid")
	}
	if out.String() != "" {
		t.Fatalf("CLI skip-regex wrote stdout on failure (could pollute skip var): %q", out.String())
	}
	if errOut.String() == "" {
		t.Fatal("CLI failure must explain reason on stderr")
	}
}

func TestPyramidReleaseSmokeRequiresRepoRootRegression(t *testing.T) {
	root := copyRealPyramidRepo(t)
	replaceRepoFile(t, root, ".github/workflows/windows-daily.yml",
		"|RepoRootCanonicalizesSymlinkedCheckout", "")
	if err := ValidateAll(root); err == nil {
		t.Fatal("移除 Ubuntu repoRoot 符号链接回归测试后，ValidateAll 必须失败")
	}
}

func TestPyramidReleaseSmokeRequiresBwrapPrerequisite(t *testing.T) {
	root := copyRealPyramidRepo(t)
	replaceRepoFile(t, root, ".github/workflows/windows-daily.yml",
		"          sudo apt-get install -y bubblewrap\n", "")
	if err := ValidateAll(root); err == nil {
		t.Fatal("移除 Ubuntu release smoke 的 bubblewrap 前置后，ValidateAll 必须失败")
	}
}
