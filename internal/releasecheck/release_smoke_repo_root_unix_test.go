//go:build !windows

package releasecheck_test

import (
	"os"
	"path/filepath"
	"testing"
)

// TestReleaseSmoke_RepoRootCanonicalizesSymlinkedCheckout — layer: release, lane: platform（专用 release 车道，默认关闭）。
// os.Getwd 会采用与当前目录一致的 PWD；checkout 经符号链接进入时，源内工具目录
// 不得借 repoRoot 或 PATH 别名与物理路径之差逃逸 no-source 检查。
func TestReleaseSmoke_RepoRootCanonicalizesSymlinkedCheckout(t *testing.T) {
	requireReleaseSmoke(t)
	physicalRoot := smokeRepoRoot(t)
	alias := filepath.Join(t.TempDir(), "goalos_checkout_alias")
	if err := os.Symlink(physicalRoot, alias); err != nil {
		t.Fatalf("create checkout symlink fixture: %v", err)
	}
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	aliasPackageDir := filepath.Join(alias, "internal", "releasecheck")
	if err := os.Chdir(aliasPackageDir); err != nil {
		t.Fatalf("chdir symlinked checkout: %v", err)
	}
	defer func() {
		if err := os.Chdir(oldWD); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	}()
	t.Setenv("PWD", aliasPackageDir)
	got := smokeRepoRoot(t)
	want, err := filepath.EvalSymlinks(physicalRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("repo root retained symlink alias: got=%q want=%q", got, want)
	}

	// Put an executable bash fixture inside the physical checkout, but expose it
	// through the alias PATH. A lexical Rel against the canonical root would
	// mistake this source directory for an external runtime tool directory.
	fixtureDir, err := os.MkdirTemp(physicalRoot, "release_smoke_path_fixture_")
	if err != nil {
		t.Fatalf("create in-checkout PATH fixture: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(fixtureDir); err != nil {
			t.Errorf("remove in-checkout PATH fixture: %v", err)
		}
	})
	if err := os.WriteFile(filepath.Join(fixtureDir, "bash"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write in-checkout bash fixture: %v", err)
	}
	aliasFixtureDir := filepath.Join(alias, filepath.Base(fixtureDir))
	t.Setenv("PATH", aliasFixtureDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	_, cleanPath := buildCleanDaemonEnv(t, home, got)
	for _, dir := range filepath.SplitList(cleanPath) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatalf("canonicalize clean PATH directory %q: %v", dir, err)
		}
		rel, err := filepath.Rel(got, resolved)
		if err == nil && filepath.IsLocal(rel) {
			t.Fatalf("clean PATH retained checkout alias: dir=%q resolved=%q repoRoot=%q", dir, resolved, got)
		}
	}
	assertNoSourceOrGoToolchain(t, home, home, got, cleanPath)
}
