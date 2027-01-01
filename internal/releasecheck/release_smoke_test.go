package releasecheck_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/llm"
	"github.com/goalos/goalos/internal/pluginrunner"
)

// Release smoke tests (金字塔第6层 release / lane: platform-specialized release lane):
// Default OFF — ordinary `make ci` must observe `--- SKIP`, never `--- PASS`.
// Gated lanes set GOALOS_RELEASE_SMOKE=1 and forbid SKIP/FAIL.
// Model: strictly local fake OpenAI-compatible httptest server on loopback. Zero real model requests.

const releaseSmokeGateEnv = "GOALOS_RELEASE_SMOKE"
const releaseSmokePrebuiltDirEnv = "GOALOS_RELEASE_SMOKE_PREBUILT_DIR"

func requireReleaseSmoke(t *testing.T) {
	t.Helper()
	if os.Getenv(releaseSmokeGateEnv) != "1" {
		t.Skipf("release smoke disabled (set %s=1 to enable)", releaseSmokeGateEnv)
	}
}

func smokeGoBin() string {
	if p, err := exec.LookPath("go"); err == nil && p != "" {
		return p
	}
	return "go"
}

func smokeRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root, err := filepath.Abs(filepath.Join(wd, "..", ".."))
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("canonicalize repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("go.mod not found under repo root %s: %v", root, err)
	}
	return root
}

func smokeBash(t *testing.T) string {
	t.Helper()
	b, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found in PATH: %v", err)
	}
	return b
}

// smokeTempDir creates short-named temp dirs (Unix sun_path < 108 bytes and Windows MAX_PATH budget).
func smokeTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gs"+prefix)
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Logf("cleanup temp dir %s: %v", dir, err)
		}
	})
	return dir
}

func hostReleaseTarget() (goos, goarch, targetSpec string) {
	goos = runtime.GOOS
	goarch = runtime.GOARCH
	switch goos {
	case "darwin":
		return goos, goarch, "darwin/" + goarch
	case "windows":
		return goos, goarch, "windows/" + goarch
	default:
		return "linux", goarch, "linux/" + goarch
	}
}

func writeEvidenceFile(t *testing.T, name string, data []byte) {
	t.Helper()
	dir := os.Getenv("GOALOS_RELEASE_SMOKE_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Logf("create evidence dir: %v", err)
		return
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Logf("write evidence %s: %v", p, err)
	}
}

var prebuiltReleaseArchiveNames = []string{
	"goalos-windows-amd64.zip",
	"goalos-linux-amd64.tar.gz",
	"goalos-kylin-v10-sp1-amd64.tar.gz",
}

// validatePrebuiltReleaseArchiveDir 校验并冻结本次五项冒烟实际消费的三平台归档身份。
// 只接受非空普通文件；返回绝对目录和可外存的 SHA-256 清单，绝不重建或修改这些归档。
func validatePrebuiltReleaseArchiveDir(dir string) (string, []string, error) {
	if dir == "" {
		return "", nil, fmt.Errorf("empty prebuilt release archive directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, fmt.Errorf("abs prebuilt release archive directory: %w", err)
	}
	lines := make([]string, 0, len(prebuiltReleaseArchiveNames))
	for _, name := range prebuiltReleaseArchiveNames {
		p := filepath.Join(abs, name)
		fi, err := os.Stat(p)
		if err != nil {
			return "", nil, fmt.Errorf("required prebuilt archive %s: %w", name, err)
		}
		if !fi.Mode().IsRegular() || fi.Size() == 0 {
			return "", nil, fmt.Errorf("required prebuilt archive %s is not a non-empty regular file", name)
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return "", nil, fmt.Errorf("read prebuilt archive %s: %w", name, err)
		}
		digest := sha256.Sum256(body)
		lines = append(lines, hex.EncodeToString(digest[:])+" *"+name)
	}
	return abs, lines, nil
}

func runUnifiedPackagingScript(t *testing.T, repoRoot string, extraArgs ...string) string {
	t.Helper()
	if dir := os.Getenv(releaseSmokePrebuiltDirEnv); dir != "" {
		abs, lines, err := validatePrebuiltReleaseArchiveDir(dir)
		if err != nil {
			t.Fatalf("invalid %s: %v", releaseSmokePrebuiltDirEnv, err)
		}
		writeEvidenceFile(t, "prebuilt_archive_sha256.txt", []byte(strings.Join(lines, "\n")+"\n"))
		return abs
	}
	outDir := smokeTempDir(t, "dist")
	scriptPath := filepath.ToSlash(filepath.Join(repoRoot, "scripts", "build_release_artifacts.sh"))
	args := append([]string{scriptPath, "--out", filepath.ToSlash(outDir)}, extraArgs...)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, smokeBash(t), args...)
	cmd.Dir = repoRoot
	cmd.Env = withGoToolchainInPath(os.Environ())
	out, err := cmd.CombinedOutput()
	evName := strings.Join(extraArgs, "_")
	evName = strings.NewReplacer("/", "_", " ", "_", "\\", "_").Replace(evName)
	writeEvidenceFile(t, "package_build_"+evName+".log", append([]byte(fmt.Sprintf("args=%v\n", args)), out...))
	if ctx.Err() != nil {
		t.Fatalf("packaging script timed out: %v\n%s", ctx.Err(), out)
	}
	if err != nil {
		t.Fatalf("unified packaging script failed: %v\nargs=%v\n%s", err, args, out)
	}
	return outDir
}

// TestPrebuiltReleaseArchiveDirectoryValidation — layer: contract, lane: routine。
// 新入口的反例是纯输入校验（旧代码没有该 helper，无法以可编译旧测试先红）；
// 最终五项 release lane 另以真实冻结归档及外部 SHA 比对证明此接线确实生效。
func TestPrebuiltReleaseArchiveDirectoryValidation(t *testing.T) {
	dir := t.TempDir()
	evidence := t.TempDir()
	for _, name := range prebuiltReleaseArchiveNames {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("archive:"+name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	wantDir, lines, err := validatePrebuiltReleaseArchiveDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != len(prebuiltReleaseArchiveNames) {
		t.Fatalf("SHA 清单行数=%d，期望=%d", len(lines), len(prebuiltReleaseArchiveNames))
	}
	t.Setenv(releaseSmokePrebuiltDirEnv, dir)
	t.Setenv("GOALOS_RELEASE_SMOKE_EVIDENCE_DIR", evidence)
	if got := runUnifiedPackagingScript(t, "unused-with-prebuilt", "--target", "windows/amd64"); got != wantDir {
		t.Fatalf("预构建入口返回目录=%q，期望=%q", got, wantDir)
	}
	raw, err := os.ReadFile(filepath.Join(evidence, "prebuilt_archive_sha256.txt"))
	if err != nil {
		t.Fatalf("预构建 SHA 证据未实际写盘: %v", err)
	}
	if string(raw) != strings.Join(lines, "\n")+"\n" {
		t.Fatalf("预构建 SHA 证据不匹配: %q", raw)
	}
	if err := os.Remove(filepath.Join(dir, prebuiltReleaseArchiveNames[0])); err != nil {
		t.Fatal(err)
	}
	if _, _, err := validatePrebuiltReleaseArchiveDir(dir); err == nil || !strings.Contains(err.Error(), prebuiltReleaseArchiveNames[0]) {
		t.Fatalf("缺失归档未被精确拒绝: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, prebuiltReleaseArchiveNames[0]), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := validatePrebuiltReleaseArchiveDir(dir); err == nil || !strings.Contains(err.Error(), "non-empty regular file") {
		t.Fatalf("空归档未被精确拒绝: %v", err)
	}
}

func withGoToolchainInPath(env []string) []string {
	goDir := filepath.Dir(smokeGoBin())
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "PATH=") || strings.HasPrefix(upper, "GOOS=") || strings.HasPrefix(upper, "GOARCH=") {
			continue
		}
		out = append(out, kv)
	}
	sep := ":"
	if runtime.GOOS == "windows" {
		sep = ";"
	}
	out = append(out, "PATH="+filepath.ToSlash(goDir)+sep+os.Getenv("PATH"))
	return out
}

// extractPackage extracts ONLY regular files/directories from a .tar.gz or .zip into destDir,
// guarding against path traversal, and returns slash-name -> content for regular files.
func extractPackage(t *testing.T, archivePath, destDir string) map[string][]byte {
	t.Helper()
	if err := os.MkdirAll(destDir, 0755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	writeOne := func(name string, mode os.FileMode, body []byte) {
		cleanName := path.Clean(strings.ReplaceAll(name, "\\", "/"))
		local := filepath.FromSlash(cleanName)
		if cleanName == "." || !filepath.IsLocal(local) {
			t.Fatalf("archive entry escapes destination: %q", name)
		}
		full := filepath.Join(destDir, local)
		rel, err := filepath.Rel(destDir, full)
		if err != nil || !filepath.IsLocal(rel) {
			t.Fatalf("archive entry outside destDir: %q -> %s", name, full)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatalf("mkdir for %s: %v", full, err)
		}
		perm := os.FileMode(0755)
		if mode.Perm()&0111 == 0 {
			perm = 0644
		}
		if err := os.WriteFile(full, body, perm); err != nil {
			t.Fatalf("write extracted %s: %v", full, err)
		}
		if err := os.Chmod(full, perm); err != nil {
			t.Logf("chmod extracted %s: %v", full, err)
		}
		files[cleanName] = body
	}

	switch {
	case strings.HasSuffix(archivePath, ".zip"):
		zr, err := zip.OpenReader(archivePath)
		if err != nil {
			t.Fatalf("open zip %s: %v", archivePath, err)
		}
		defer zr.Close()
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			if !f.Mode().IsRegular() {
				t.Fatalf("non-regular file in zip: %s (%s)", f.Name, f.Mode())
			}
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(rc)
			closeErr := rc.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("read zip entry %s: %v / %v", f.Name, err, closeErr)
			}
			writeOne(f.Name, f.Mode(), body)
		}
	case strings.HasSuffix(archivePath, ".tar.gz"):
		f, err := os.Open(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("read tar entry: %v", err)
			}
			switch hdr.Typeflag {
			case tar.TypeDir:
				continue
			case tar.TypeReg:
				body, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				writeOne(hdr.Name, os.FileMode(hdr.Mode), body)
			default:
				t.Fatalf("unexpected non-regular tar entry %s type=%d", hdr.Name, hdr.Typeflag)
			}
		}
	default:
		t.Fatalf("unsupported archive extension: %s", archivePath)
	}
	if len(files) == 0 {
		t.Fatalf("archive extracted zero regular files: %s", archivePath)
	}
	return files
}

func sha256HexSmoke(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func expectedPluginBinRel(binField, goos string) string {
	rel := path.Clean(strings.ReplaceAll(binField, "\\", "/"))
	if goos == "windows" {
		if !strings.HasSuffix(strings.ToLower(rel), ".exe") {
			rel += ".exe"
		}
	}
	return strings.TrimPrefix(rel, "./")
}

func TestReleaseSmoke_PackageLayoutAndSignatures(t *testing.T) {
	requireReleaseSmoke(t)
	repoRoot := smokeRepoRoot(t)

	// Enumerate all plugin manifests present in source tree (all plugin types).
	var sourceManifests []string
	for _, typ := range []string{"capability", "agent", "channel"} {
		matches, err := filepath.Glob(filepath.Join(repoRoot, "plugins", typ, "*", "plugin.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range matches {
			rel, err := filepath.Rel(filepath.Join(repoRoot, "plugins"), m)
			if err != nil {
				t.Fatal(err)
			}
			sourceManifests = append(sourceManifests, path.Clean(filepath.ToSlash(rel)))
		}
	}
	if len(sourceManifests) == 0 {
		t.Fatal("repository has no plugin manifests to package")
	}

	targets := []struct {
		spec        string
		archiveName string
		goos        string
		daemonName  string
		cliName     string
		magic       []byte
	}{
		{"windows/amd64", "goalos-windows-amd64.zip", "windows", "goalos-daemon.exe", "goalos.exe", []byte("MZ")},
		{"linux/amd64", "goalos-linux-amd64.tar.gz", "linux", "goalos-daemon", "goalos", []byte{0x7f, 'E', 'L', 'F'}},
		{"kylin", "goalos-kylin-v10-sp1-amd64.tar.gz", "linux", "goalos-daemon", "goalos", []byte{0x7f, 'E', 'L', 'F'}},
	}

	outDir := runUnifiedPackagingScript(t, repoRoot,
		"--target", "windows/amd64", "--target", "linux/amd64", "--target", "kylin")

	for _, tc := range targets {
		t.Run(tc.archiveName, func(t *testing.T) {
			archivePath := filepath.Join(outDir, tc.archiveName)
			if _, err := os.Stat(archivePath); err != nil {
				t.Fatalf("expected release archive missing: %v", err)
			}
			extractDir := smokeTempDir(t, "extract")
			entries := extractPackage(t, archivePath, extractDir)

			// Inner daemon/CLI names must be exact target names (Kylin uses goalos-daemon/goalos too).
			daemonBytes, hasDaemon := entries[tc.daemonName]
			if !hasDaemon {
				t.Fatalf("%s missing inner daemon %q (entries=%v)", tc.archiveName, tc.daemonName, sortedKeys(entries))
			}
			if _, hasCLI := entries[tc.cliName]; !hasCLI {
				t.Fatalf("%s missing inner CLI %q", tc.archiveName, tc.cliName)
			}
			if !bytes.HasPrefix(daemonBytes, tc.magic) {
				t.Errorf("%s daemon binary magic mismatch for target %s (first bytes %x)", tc.archiveName, tc.goos, daemonBytes[:min(4, len(daemonBytes))])
			}

			// No stale Kylin-specific inner binary names or source files / Go toolchain in package.
			for name := range entries {
				if strings.Contains(name, "goalos-daemon-xinchuang") || strings.Contains(name, "goalos-xinchuang") {
					t.Errorf("%s still contains legacy inner xinchuang binary name: %s", tc.archiveName, name)
				}
				if strings.HasSuffix(name, ".go") || path.Base(name) == "go" || path.Base(name) == "go.exe" {
					t.Errorf("%s contains Go source or toolchain entry: %s", tc.archiveName, name)
				}
			}

			// Every source plugin manifest must be packaged under plugins/<type>/<name>/plugin.json with matching signed binary.
			for _, manifestRel := range sourceManifests {
				archiveManifestRel := path.Join("plugins", manifestRel)
				raw, ok := entries[archiveManifestRel]
				if !ok {
					t.Errorf("%s missing plugin manifest %s", tc.archiveName, archiveManifestRel)
					continue
				}
				m := map[string]any{}
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Errorf("manifest %s invalid JSON: %v", archiveManifestRel, err)
					continue
				}
				binField, _ := m["binary"].(string)
				sig, _ := m["signature"].(string)
				srcRaw, err := os.ReadFile(filepath.Join(repoRoot, "plugins", filepath.FromSlash(manifestRel)))
				if err != nil {
					t.Fatal(err)
				}
				srcM := map[string]any{}
				if err := json.Unmarshal(srcRaw, &srcM); err != nil {
					t.Fatal(err)
				}
				if _, present := srcM["signature"]; present {
					t.Errorf("source manifest %s must remain unsigned; signed manifests belong only to build artifacts", manifestRel)
				}
				if m["binary"] != srcM["binary"] {
					t.Errorf("%s manifest binary changed: got %v want %v (Windows manifest logical binary must remain extensionless)", archiveManifestRel, m["binary"], srcM["binary"])
				}
				binRel := path.Join("plugins", path.Dir(manifestRel), expectedPluginBinRel(binField, tc.goos))
				binBytes, ok := entries[binRel]
				if !ok {
					t.Errorf("%s missing resolved plugin binary %s (for manifest binary %q goos=%s)", tc.archiveName, binRel, binField, tc.goos)
					continue
				}
				if !bytes.HasPrefix(binBytes, tc.magic) {
					t.Errorf("%s plugin binary %s magic mismatch for %s", tc.archiveName, binRel, tc.goos)
				}
				if sha256HexSmoke(binBytes) != sig {
					t.Errorf("%s signature mismatch for %s: manifest=%s actual=%s", tc.archiveName, binRel, sig, sha256HexSmoke(binBytes))
				}
			}
		})
	}
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Insertion sort to avoid extra import surface churn (small map).
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// assertNoSourceOrGoToolchain checks the runtime install/HOME tree and the daemon PATH.
func assertNoSourceOrGoToolchain(t *testing.T, home, installDir, repoRoot, daemonPATH string) {
	t.Helper()
	for _, root := range []string{home, installDir} {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == ".git" {
					return fmt.Errorf("git metadata found in runtime tree: %s", p)
				}
				return nil
			}
			if strings.HasSuffix(p, ".go") || d.Name() == "go" || d.Name() == "go.exe" {
				return fmt.Errorf("source or Go toolchain file found in runtime tree: %s", p)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("runtime tree toolchain check failed: %v", err)
		}
	}
	sep := ":"
	if runtime.GOOS == "windows" {
		sep = ";"
	}
	goNames := []string{"go"}
	if runtime.GOOS == "windows" {
		goNames = []string{"go.exe", "go"}
	}
	for _, dir := range strings.Split(daemonPATH, sep) {
		if dir == "" {
			continue
		}
		cleanDir, err := filepath.Abs(filepath.Clean(dir))
		if err != nil {
			t.Fatalf("make daemon PATH directory absolute: %s: %v", dir, err)
		}
		cleanDir, err = filepath.EvalSymlinks(cleanDir)
		if err != nil {
			t.Fatalf("canonicalize daemon PATH directory: %s: %v", dir, err)
		}
		rel, relErr := filepath.Rel(repoRoot, cleanDir)
		if relErr == nil && (rel == "." || (filepath.IsLocal(rel) && !strings.HasPrefix(rel, ".."))) {
			t.Fatalf("daemon PATH contains source checkout directory: %s (repoRoot=%s)", cleanDir, repoRoot)
		}
		for _, gn := range goNames {
			if info, statErr := os.Stat(filepath.Join(cleanDir, gn)); statErr == nil && !info.IsDir() {
				t.Fatalf("daemon PATH contains Go toolchain binary: %s", filepath.Join(cleanDir, gn))
			}
		}
	}
}

// assertCleanDaemonRuntimeTools makes missing sandbox/shell prerequisites fail
// before daemon startup instead of surfacing later as a goal with no output.
func assertCleanDaemonRuntimeTools(t *testing.T, daemonPATH string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	const name = "bwrap"
	found := false
	for _, dir := range strings.Split(daemonPATH, ":") {
		info, err := os.Stat(filepath.Join(dir, name))
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("clean daemon PATH lacks executable %s: %s", name, daemonPATH)
	}
	info, err := os.Stat("/bin/sh")
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("packaged shell requires executable absolute /bin/sh: info=%v err=%v", info, err)
	}
}

// buildCleanDaemonEnv builds a minimal environment for daemon+plugins without source/Go toolchain paths.
func buildCleanDaemonEnv(t *testing.T, home, repoRoot string) ([]string, string) {
	t.Helper()
	bashPath := smokeBash(t)
	bashDir := filepath.Dir(bashPath) // Git/bin or /usr/bin

	var candidateDirs []string
	if runtime.GOOS == "windows" {
		winRoot := os.Getenv("SystemRoot")
		if winRoot == "" {
			winRoot = `C:\Windows`
		}
		candidateDirs = append(candidateDirs,
			bashDir,
			filepath.Join(filepath.Dir(bashDir), "usr", "bin"),
			filepath.Join(winRoot, "System32"),
			filepath.Join(winRoot, "System32", "WindowsPowerShell", "v1.0"),
		)
	} else {
		candidateDirs = append(candidateDirs, "/usr/local/bin", "/usr/bin", "/bin", bashDir)
	}

	goDir := filepath.Dir(smokeGoBin())
	if resolved, err := filepath.EvalSymlinks(goDir); err == nil {
		goDir = resolved
	}
	seen := map[string]bool{}
	var cleanDirs []string
	for _, d := range candidateDirs {
		if d == "" {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		// PATH entries can themselves alias the checkout (for example a bash
		// found through a symlinked source path). Canonicalize every candidate,
		// not just repoRoot, before applying the no-source containment check.
		abs, err = filepath.EvalSymlinks(abs)
		if err != nil {
			continue
		}
		if strings.EqualFold(abs, filepath.Clean(goDir)) || seen[abs] {
			continue
		}
		rel, err := filepath.Rel(repoRoot, abs)
		if err == nil && filepath.IsLocal(rel) {
			continue
		}
		// Must not contain go toolchain binary.
		hasGo := false
		for _, gn := range []string{"go", "go.exe"} {
			if _, err := os.Stat(filepath.Join(abs, gn)); err == nil {
				hasGo = true
			}
		}
		if hasGo {
			continue
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			continue
		}
		seen[abs] = true
		cleanDirs = append(cleanDirs, abs)
	}
	// A system directory can contain both bwrap and Go (for example
	// /usr/bin/{bwrap,go} on a hosted runner). Excluding that whole directory
	// keeps Go out of the daemon environment but must not make the sandbox
	// unavailable. Link only bwrap into the isolated HOME; the plugin invokes
	// the sandbox-visible absolute /bin/sh, so no host-only sh link is needed.
	if runtime.GOOS != "windows" {
		source, lookupErr := exec.LookPath("bwrap")
		if lookupErr == nil { // The positive smoke asserts this prerequisite explicitly.
			runtimeToolDir := filepath.Join(home, ".release-smoke-runtime-bin")
			if err := os.MkdirAll(runtimeToolDir, 0o700); err != nil {
				t.Fatalf("mkdir isolated runtime tool directory: %v", err)
			}
			source, err := filepath.EvalSymlinks(source)
			if err != nil {
				t.Fatalf("resolve release smoke bwrap: %v", err)
			}
			source, err = filepath.Abs(source)
			if err != nil {
				t.Fatalf("make release smoke bwrap absolute: %v", err)
			}
			rel, relErr := filepath.Rel(repoRoot, source)
			if relErr == nil && filepath.IsLocal(rel) {
				t.Fatalf("release smoke bwrap resolves inside source checkout: %s", source)
			}
			if err := os.Symlink(source, filepath.Join(runtimeToolDir, "bwrap")); err != nil {
				t.Fatalf("link isolated release smoke bwrap: %v", err)
			}
			cleanDirs = append([]string{runtimeToolDir}, cleanDirs...)
		}
	}

	sep := ":"
	if runtime.GOOS == "windows" {
		sep = ";"
	}
	cleanPath := strings.Join(cleanDirs, sep)

	var env []string
	if runtime.GOOS == "windows" {
		winRoot := os.Getenv("SystemRoot")
		if winRoot == "" {
			winRoot = `C:\Windows`
		}
		env = append(env,
			"SystemRoot="+winRoot,
			"WINDIR="+winRoot,
			"SystemDrive="+os.Getenv("SystemDrive"),
			"COMSPEC="+filepath.Join(winRoot, "System32", "cmd.exe"),
			"PATHEXT=.COM;.EXE;.BAT;.CMD",
			"USERPROFILE="+home,
			"HOMEDRIVE="+filepath.VolumeName(home),
			"HOMEPATH="+strings.TrimPrefix(home, filepath.VolumeName(home)),
			"APPDATA="+filepath.Join(home, ".appdata"),
			"LOCALAPPDATA="+filepath.Join(home, ".localappdata"),
		)
	}
	env = append(env,
		"HOME="+home,
		"PATH="+cleanPath,
		"TMPDIR="+filepath.Join(home, "tmp"),
		"TEMP="+filepath.Join(home, "tmp"),
		"TMP="+filepath.Join(home, "tmp"),
	)
	for _, d := range []string{filepath.Join(home, "tmp"), filepath.Join(home, ".appdata"), filepath.Join(home, ".localappdata")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir daemon env dir %s: %v", d, err)
		}
	}
	return env, cleanPath
}

func copyPackagedPluginsToGoalos(t *testing.T, installDir, home string) string {
	t.Helper()
	src := filepath.Join(installDir, "plugins")
	dst := filepath.Join(home, ".goalos", "plugins")
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected non-regular packaged plugin entry: %s", p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0755); err != nil {
			return err
		}
		return os.Chmod(target, 0755)
	})
	if err != nil {
		t.Fatalf("install packaged plugins into isolated HOME: %v", err)
	}
	return dst
}

// preparePackagedHome extracts ONLY archive files into installDir inside isolated HOME and installs packaged plugins.
func preparePackagedHome(t *testing.T, repoRoot, archivePath string) (home, installDir, daemonPath, pluginsRoot string) {
	t.Helper()
	home = smokeTempDir(t, "home")
	installDir = filepath.Join(home, "app")
	extractPackage(t, archivePath, installDir)
	if err := os.MkdirAll(filepath.Join(home, ".goalos", "config"), 0755); err != nil {
		t.Fatal(err)
	}
	pluginsRoot = copyPackagedPluginsToGoalos(t, installDir, home)

	daemonName := "goalos-daemon"
	if runtime.GOOS == "windows" {
		daemonName += ".exe"
	}
	daemonPath = filepath.Join(installDir, daemonName)
	if info, err := os.Stat(daemonPath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("packaged daemon missing at %s: %v", daemonPath, err)
	}
	if err := os.Chmod(daemonPath, 0755); err != nil {
		t.Logf("chmod daemon: %v", err)
	}
	return home, installDir, daemonPath, pluginsRoot
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatalf("close ephemeral listener: %v", err)
	}
	return port
}

func yamlSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func writeSmokeDaemonConfig(t *testing.T, home string, port int, baseURL string) {
	t.Helper()
	socketPath := filepath.ToSlash(filepath.Join(home, "d.sock"))
	cfgText := fmt.Sprintf(`daemon:
  port: %d
  autonomy_level: 'autonomous'
  socket_path: %s
llm:
  provider: 'openai'
  model: 'fake-release-model'
  api_key: 'fake-release-key'
  base_url: %s
  tools: true
  max_tokens: 4096
  timeout: '30s'
  plan_timeout: '60s'
multi_llm:
  enabled: false
policy:
  approval_timeout: 30
  token_ttl: 300
  token_budget: 1000000
persona: 'concise'
`, port, yamlSingleQuote(socketPath), yamlSingleQuote(baseURL))
	p := filepath.Join(home, ".goalos", "config", "daemon.yaml")
	if err := os.WriteFile(p, []byte(cfgText), 0644); err != nil {
		t.Fatalf("write daemon.yaml: %v", err)
	}
}

type fakeLLMState struct {
	mu    sync.Mutex
	tools []string
}

func (s *fakeLLMState) toolCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.tools))
	copy(out, s.tools)
	return out
}

func startFakeOpenAIServer(t *testing.T, shellCommand string) (*httptest.Server, *fakeLLMState) {
	t.Helper()
	state := &fakeLLMState{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, `{"error":"unexpected fake endpoint"}`, http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, `{"error":"read body"}`, http.StatusBadRequest)
			return
		}
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(body, &req); err != nil || len(req.Tools) == 0 {
			http.Error(w, `{"error":"missing tools in fake OpenAI request"}`, http.StatusBadRequest)
			return
		}
		toolName := req.Tools[0].Function.Name
		var argsObj any
		switch toolName {
		case llm.AlignAnalyzeToolName:
			argsObj = map[string]any{
				"criteria": map[string]any{
					"goal_type":           "automation",
					"success_definition":  "生成 release smoke shell 输出文件",
					"acceptance_criteria": []string{"输出文件存在且内容匹配"},
					"constraints":         []string{},
					"must_have":           []string{"输出文件"},
					"complexity":          "low",
				},
				"analysis": map[string]any{
					"complexity":            "low",
					"required_capabilities": []string{"shell.execute"},
					"suggested_flow":        "generic-v1",
					"risk_assessment":       "L1",
					"estimated_steps":       1,
					"reasoning":             "local fake release smoke model",
				},
			}
		case llm.PlanGoalToolName:
			argsObj = map[string]any{
				"nodes": []map[string]any{{
					"id":          "1",
					"type":        "action",
					"description": "run shell command to write smoke proof file",
					"action_type": "shell.execute",
					"target":      shellCommand,
				}},
				"edges": []any{},
			}
		default:
			http.Error(w, fmt.Sprintf(`{"error":"unexpected tool %s"}`, toolName), http.StatusBadRequest)
			return
		}
		argsJSON, err := json.Marshal(argsObj)
		if err != nil {
			http.Error(w, `{"error":"marshal args"}`, http.StatusInternalServerError)
			return
		}
		state.mu.Lock()
		state.tools = append(state.tools, toolName)
		state.mu.Unlock()

		resp := map[string]any{
			"id":      "chatcmpl-fake-release",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "fake-release-model",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []map[string]any{{
						"id":   "call_fake_release_1",
						"type": "function",
						"function": map[string]any{
							"name":      toolName,
							"arguments": string(argsJSON),
						},
					}},
				},
				"finish_reason": "tool_calls",
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			t.Logf("fake server encode response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, state
}

type managedDaemon struct {
	cmd     *exec.Cmd
	done    chan struct{}
	mu      sync.Mutex
	exitErr error
	logFile *os.File
	logPath string
	closeMu sync.Once
	stopErr error
}

func launchDaemon(daemonPath, home string, env []string, logPath string) (*managedDaemon, error) {
	lf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(daemonPath)
	cmd.Dir = home
	cmd.Env = env
	cmd.Stdout = lf
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		lf.Close()
		return nil, err
	}
	dp := &managedDaemon{cmd: cmd, done: make(chan struct{}), logFile: lf, logPath: logPath}
	go func() {
		err := cmd.Wait()
		dp.mu.Lock()
		dp.exitErr = err
		dp.mu.Unlock()
		close(dp.done)
	}()
	return dp, nil
}

func (dp *managedDaemon) exited() (bool, error) {
	select {
	case <-dp.done:
		dp.mu.Lock()
		defer dp.mu.Unlock()
		return true, dp.exitErr
	default:
		return false, nil
	}
}

func (dp *managedDaemon) stop() error {
	return dp.stopWithTimeout(5 * time.Second)
}

// stopWithTimeout 有界回收测试 daemon；Kill、Wait 和日志关闭错误均不得静默消失。
// sync.Once 保证重复 cleanup 不重复杀进程，并返回首次清理的同一结果。
func (dp *managedDaemon) stopWithTimeout(timeout time.Duration) error {
	dp.closeMu.Do(func() {
		var errs []error
		if exited, _ := dp.exited(); !exited {
			if dp.cmd == nil || dp.cmd.Process == nil {
				errs = append(errs, fmt.Errorf("daemon process handle is unavailable"))
			} else if err := dp.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				errs = append(errs, fmt.Errorf("kill daemon: %w", err))
			}
		}
		timer := time.NewTimer(timeout)
		select {
		case <-dp.done:
			timer.Stop()
		case <-timer.C:
			errs = append(errs, fmt.Errorf("daemon process reaping timed out after %v", timeout))
		}
		if err := dp.logFile.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close daemon log: %w", err))
		}
		dp.mu.Lock()
		dp.stopErr = errors.Join(errs...)
		dp.mu.Unlock()
	})
	dp.mu.Lock()
	defer dp.mu.Unlock()
	return dp.stopErr
}

func (dp *managedDaemon) logs(home string) string {
	// Flush file writes before reading.
	_ = dp.logFile.Sync()
	parts := []string{}
	if b, err := os.ReadFile(dp.logPath); err == nil {
		parts = append(parts, "=== daemon stdout/stderr ===\n"+string(b))
	}
	dlog := filepath.Join(home, ".goalos", "logs", "daemon.log")
	if b, err := os.ReadFile(dlog); err == nil {
		parts = append(parts, "=== daemon.log ===\n"+string(b))
	}
	return strings.Join(parts, "\n")
}

func httpClientSmoke() *http.Client {
	return &http.Client{Timeout: 3 * time.Second}
}

// discoverHealthyBaseURL probes loopback addresses until daemon /api/health responds status ok, or daemon exits/timeout.
func discoverHealthyBaseURL(dp *managedDaemon, port int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	candidates := []string{
		fmt.Sprintf("http://127.0.0.1:%d", port),
		fmt.Sprintf("http://localhost:%d", port),
		fmt.Sprintf("http://[::1]:%d", port),
	}
	client := httpClientSmoke()
	for time.Now().Before(deadline) {
		if exited, err := dp.exited(); exited {
			return "", fmt.Errorf("daemon exited during startup (err=%v)", err)
		}
		for _, base := range candidates {
			resp, err := client.Get(base + "/api/health")
			if err != nil {
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"status":"ok"`) {
				return base, nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return "", fmt.Errorf("daemon did not become healthy within %v", timeout)
}

func hostArchiveViaScript(t *testing.T) string {
	t.Helper()
	repoRoot := smokeRepoRoot(t)
	_, _, targetSpec := hostReleaseTarget()
	outDir := runUnifiedPackagingScript(t, repoRoot, "--target", targetSpec)
	var name string
	switch runtime.GOOS {
	case "windows":
		name = "goalos-windows-amd64.zip"
	case "darwin":
		name = "goalos-darwin-" + runtime.GOARCH + ".tar.gz"
	default:
		name = "goalos-linux-" + runtime.GOARCH + ".tar.gz"
	}
	p := filepath.Join(outDir, name)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("expected host archive %s: %v", p, err)
	}
	return p
}

func TestReleaseSmoke_DaemonGoalShellExecution(t *testing.T) {
	requireReleaseSmoke(t)
	repoRoot := smokeRepoRoot(t)
	archivePath := hostArchiveViaScript(t)
	home, installDir, daemonPath, pluginsRoot := preparePackagedHome(t, repoRoot, archivePath)

	// Shell command writes a real file into plugin WorkDir ($HOME/Goals/<goalID>) using POSIX sh (plugin-shell uses sh -c).
	const proofFileName = "release_smoke_proof.txt"
	const marker = "release_smoke_shell_output_ok"
	shellCmd := "echo " + marker + " > " + proofFileName
	fakeSrv, fakeState := startFakeOpenAIServer(t, shellCmd)

	port := freeTCPPort(t)
	writeSmokeDaemonConfig(t, home, port, fakeSrv.URL+"/v1")
	env, cleanPath := buildCleanDaemonEnv(t, home, repoRoot)
	assertNoSourceOrGoToolchain(t, home, installDir, repoRoot, cleanPath)
	assertCleanDaemonRuntimeTools(t, cleanPath)

	dp, err := launchDaemon(daemonPath, home, env, filepath.Join(home, "daemon-stdout.log"))
	if err != nil {
		t.Fatalf("launch packaged daemon: %v", err)
	}
	t.Cleanup(func() {
		if err := dp.stop(); err != nil {
			t.Errorf("packaged daemon cleanup failed: %v", err)
		}
	})

	baseURL, err := discoverHealthyBaseURL(dp, port, 45*time.Second)
	if err != nil {
		logs := dp.logs(home)
		writeEvidenceFile(t, "positive_startup_failure_logs.txt", []byte(logs))
		t.Fatalf("daemon failed to pass healthcheck/startup: %v\n%s", err, logs)
	}
	t.Logf("packaged daemon healthy at %s", baseURL)

	// Require exactly 2 discovered plugins in daemon logs and in shared discovery on installed layout.
	deadline := time.Now().Add(15 * time.Second)
	discoveredLogged := false
	for time.Now().Before(deadline) {
		if strings.Contains(dp.logs(home), "[PluginRunner] started, discovered 2 plugins") {
			discoveredLogged = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !discoveredLogged {
		logs := dp.logs(home)
		writeEvidenceFile(t, "positive_discover_count_logs.txt", []byte(logs))
		t.Fatalf("daemon log must report exactly 2 discovered plugins; logs tail:\n%s", tailString(logs, 4000))
	}

	discovered, err := pluginrunner.Discover(pluginsRoot)
	if err != nil {
		t.Fatalf("Discover installed plugins: %v", err)
	}
	if len(discovered) != 2 {
		t.Fatalf("expected exactly 2 discovered plugins on isolated HOME layout, got %d: %+v", len(discovered), discovered)
	}
	if pluginrunner.FindByActionType(discovered, "shell.execute") == nil {
		t.Fatalf("discovered plugins do not include shell.execute provider: %+v", discovered)
	}

	// Drive one real goal via HTTP API.
	client := httpClientSmoke()
	createBody := bytes.NewBufferString(`{"goal":"Write the release smoke shell proof file using shell.execute"}`)
	resp, err := client.Post(baseURL+"/api/goals", "application/json", createBody)
	if err != nil {
		t.Fatalf("POST /api/goals: %v", err)
	}
	rawCreate, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/goals status = %d, body=%s", resp.StatusCode, rawCreate)
	}
	var created struct {
		GoalID string `json:"goal_id"`
	}
	if err := json.Unmarshal(rawCreate, &created); err != nil || created.GoalID == "" {
		t.Fatalf("invalid create goal response %s: %v", rawCreate, err)
	}
	goalID := created.GoalID
	t.Logf("submitted goal_id=%s", goalID)

	expectedProof := filepath.Join(home, "Goals", goalID, proofFileName)
	goalDeadline := time.Now().Add(50 * time.Second)
	var lastGoalJSON, lastEvents, proofContent string
	for time.Now().Before(goalDeadline) {
		proofContent = ""
		if b, err := os.ReadFile(expectedProof); err == nil {
			proofContent = string(b)
		}
		if gj, err := getURLString(client, baseURL+"/api/goals/"+goalID); err == nil {
			lastGoalJSON = gj
		}
		if ev, err := getURLString(client, baseURL+"/api/goals/"+goalID+"/events"); err == nil {
			lastEvents = ev
		}

		var goalStatus struct {
			Result struct {
				Status string `json:"status"`
			} `json:"result"`
		}
		_ = json.Unmarshal([]byte(lastGoalJSON), &goalStatus)
		if strings.Contains(lastEvents, "GoalFailed") || strings.Contains(lastEvents, "ActionFailed") {
			// Give executor error / goal status one short beat to land in daemon logs for precise BLOCKED classification.
			time.Sleep(500 * time.Millisecond)
			break
		}
		if strings.Contains(proofContent, marker) && goalStatus.Result.Status == "success" {
			// Real shell output file produced AND pipeline action succeeded. Assert fake model drove planning stages.
			calls := fakeState.toolCalls()
			hasAlign, hasPlan := false, false
			for _, tn := range calls {
				if tn == llm.AlignAnalyzeToolName {
					hasAlign = true
				}
				if tn == llm.PlanGoalToolName {
					hasPlan = true
				}
			}
			if !hasAlign || !hasPlan {
				t.Fatalf("expected local fake OpenAI server to serve align_analyze and plan_goal, calls=%v", calls)
			}
			t.Logf("goal produced shell output file (%s) content=%q; goal status payload=%s", expectedProof, proofContent, lastGoalJSON)
			writeEvidenceFile(t, "positive_goal_pass.json", []byte(fmt.Sprintf(`{"goal_id":%q,"proof":%q,"content":%q,"tool_calls":%q}`, goalID, expectedProof, proofContent, strings.Join(calls, ","))))
			return
		}
		time.Sleep(400 * time.Millisecond)
	}

	logs := dp.logs(home)
	bundle := fmt.Sprintf("goal_id=%s\nlast_goal_json=%s\nlast_events=%s\nfake_tool_calls=%v\n\n%s\n",
		goalID, lastGoalJSON, lastEvents, fakeState.toolCalls(), logs)
	evDir := os.Getenv("GOALOS_RELEASE_SMOKE_EVIDENCE_DIR")
	if evDir == "" {
		evDir = t.TempDir()
	}
	writeEvidenceFile(t, "blocked_fake_goal_shell_evidence.log", []byte(bundle))

	summary := fmt.Sprintf("goal_id=%s proof_missing=%s last_goal=%s last_events_tail=%s fake_tools=%v evidence_dir=%s",
		goalID, expectedProof, lastGoalJSON, tailString(lastEvents, 1200), fakeState.toolCalls(), evDir)
	// 默认关闭门之外的任何执行失败都是 FAIL，不把 sandbox/权限/治理/实现错误
	// 归类为 SKIP。真实命令、隔离或权限问题也必须保留原始失败证据。
	t.Fatalf("fake-goal shell execution failed to produce shell output file %s: %s\nlogs tail:\n%s", expectedProof, summary, tailString(logs, 6000))
}

func getURLString(client *http.Client, url string) (string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func tailString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[len(s)-maxLen:]
}

func runNegativeStartupSmoke(t *testing.T, caseName string, mutate func(t *testing.T, pluginsRoot string), wantReasons []string) {
	t.Helper()
	requireReleaseSmoke(t)
	archivePath := hostArchiveViaScript(t)
	home, _, daemonPath, pluginsRoot := preparePackagedHome(t, smokeRepoRoot(t), archivePath)

	// Snapshot all plugin.json bytes before startup — healthcheck must never rewrite them.
	manifestBefore := map[string][]byte{}
	err := filepath.WalkDir(pluginsRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "plugin.json" {
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			manifestBefore[p] = b
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(manifestBefore) == 0 {
		t.Fatal("precondition: packaged HOME has plugin manifests")
	}

	mutate(t, pluginsRoot)

	fakeSrv, _ := startFakeOpenAIServer(t, "echo unused")
	port := freeTCPPort(t)
	writeSmokeDaemonConfig(t, home, port, fakeSrv.URL+"/v1")
	repoRoot := smokeRepoRoot(t)
	env, cleanPath := buildCleanDaemonEnv(t, home, repoRoot)
	assertNoSourceOrGoToolchain(t, home, filepath.Dir(daemonPath), repoRoot, cleanPath)

	dp, err := launchDaemon(daemonPath, home, env, filepath.Join(home, "daemon-stdout.log"))
	if err != nil {
		t.Fatalf("launch daemon: %v", err)
	}
	t.Cleanup(func() {
		if err := dp.stop(); err != nil {
			t.Errorf("packaged daemon cleanup failed: %v", err)
		}
	})

	waitDeadline := time.Now().Add(30 * time.Second)
	exited := false
	var exitErr error
	for time.Now().Before(waitDeadline) {
		if done, e := dp.exited(); done {
			exited = true
			exitErr = e
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	logs := dp.logs(home)
	if err := dp.stop(); err != nil {
		t.Errorf("negative case %s daemon cleanup failed: %v", caseName, err)
	}

	writeEvidenceFile(t, "negative_"+caseName+".log", []byte(fmt.Sprintf("exited=%v exitErr=%v\n%s", exited, exitErr, logs)))

	if !exited {
		t.Fatalf("negative case %s: daemon MUST fail startup, but stayed running for 30s\nlogs:\n%s", caseName, tailString(logs, 4000))
	}
	// Exit must be non-zero (not graceful 0).
	if exitErr == nil {
		t.Errorf("negative case %s: daemon exited cleanly with exit 0 instead of failure: logs=%s", caseName, tailString(logs, 2000))
	}
	if !strings.Contains(logs, "启动自检未通过") {
		t.Errorf("negative case %s: daemon log missing startup self-check failure marker '启动自检未通过':\n%s", caseName, tailString(logs, 5000))
	}
	for _, reason := range wantReasons {
		if !strings.Contains(logs, reason) {
			t.Errorf("negative case %s: daemon log missing specific reason %q:\n%s", caseName, reason, tailString(logs, 5000))
		}
	}

	// Daemon HTTP port must not be serving health.
	c := &http.Client{Timeout: 500 * time.Millisecond}
	resp, gerr := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", port))
	if gerr == nil {
		resp.Body.Close()
		t.Errorf("negative case %s: daemon /api/health responded after failed startup", caseName)
	}

	// No surviving plugin.json may be rewritten by healthcheck.
	for p, before := range manifestBefore {
		if after, rerr := os.ReadFile(p); rerr == nil && string(after) != string(before) {
			t.Errorf("negative case %s: healthcheck rewrote plugin.json at %s", caseName, p)
		}
	}
}

func pluginOnDiskBinaryName(manifestBin string) string {
	base := filepath.Base(manifestBin)
	if runtime.GOOS == "windows" {
		if !strings.HasSuffix(strings.ToLower(base), ".exe") {
			base += ".exe"
		}
	}
	return base
}

func TestReleaseSmoke_MissingPluginStartupFails(t *testing.T) {
	runNegativeStartupSmoke(t, "missing_plugin", func(t *testing.T, pluginsRoot string) {
		shellDir := filepath.Join(pluginsRoot, "capability", "shell-executor")
		raw, err := os.ReadFile(filepath.Join(shellDir, "plugin.json"))
		if err != nil {
			t.Fatalf("read shell-executor manifest: %v", err)
		}
		var m struct {
			Binary string `json:"binary"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		binPath := filepath.Join(shellDir, pluginOnDiskBinaryName(m.Binary))
		if err := os.Remove(binPath); err != nil {
			t.Fatalf("remove plugin binary %s: %v", binPath, err)
		}
	}, []string{"binary not found", "plugin-shell"})
}

func TestReleaseSmoke_ZeroPluginStartupFails(t *testing.T) {
	runNegativeStartupSmoke(t, "zero_plugin", func(t *testing.T, pluginsRoot string) {
		// Remove every installed plugin directory but keep capability/agent/channel type dirs (daemon-created layout).
		for _, typ := range []string{"capability", "agent", "channel"} {
			dir := filepath.Join(pluginsRoot, typ)
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() {
					if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
						t.Fatalf("remove plugin dir: %v", err)
					}
				}
			}
		}
	}, []string{"未发现插件", "zero valid plugins"})
}

func TestReleaseSmoke_BadSignatureStartupFails(t *testing.T) {
	runNegativeStartupSmoke(t, "bad_signature", func(t *testing.T, pluginsRoot string) {
		webDir := filepath.Join(pluginsRoot, "capability", "websearch")
		raw, err := os.ReadFile(filepath.Join(webDir, "plugin.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Binary string `json:"binary"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		binPath := filepath.Join(webDir, pluginOnDiskBinaryName(m.Binary))
		// Append byte -> SHA256 changes -> signature mismatch, binary otherwise intact.
		f, err := os.OpenFile(binPath, os.O_WRONLY|os.O_APPEND, 0755)
		if err != nil {
			t.Fatalf("open plugin binary to tamper: %v", err)
		}
		if _, err := f.Write([]byte{0x00}); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}, []string{"signature mismatch", "websearch"})
}
