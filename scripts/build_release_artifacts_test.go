package main

import (
	"os"
	"regexp"
	"testing"
)

// TestBuildReleaseArtifacts_Bash32Compatible — layer: contract, lane: routine。
// stock macOS 仍为 Bash 3.2；发布脚本不得使用 Bash 4 的大小写展开。
func TestBuildReleaseArtifacts_Bash32Compatible(t *testing.T) {
	body, err := os.ReadFile("build_release_artifacts.sh")
	if err != nil {
		t.Fatal(err)
	}
	bash4Expansion := regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*(\[[^]]+\])?(,,|\^\^)`)
	if match := bash4Expansion.Find(body); match != nil {
		t.Fatalf("发布脚本含 Bash 4-only 大小写展开 %q，stock macOS Bash 3.2 会 bad substitution", match)
	}
}
