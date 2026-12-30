package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// layer: unit, lane: routine — 归档条目权限位与根相对路径、错误输入 fail-closed。

func TestReleaseArchive_FormatsAndModes(t *testing.T) {
	for _, format := range []string{"tar.gz", "zip"} {
		t.Run(format, func(t *testing.T) {
			tmp := t.TempDir()
			src := filepath.Join(tmp, "stage")
			pluginDir := filepath.Join(src, "plugins", "capability", "demo")
			if err := os.MkdirAll(pluginDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pluginDir, "plugin-demo"), []byte("elf-or-pe-bytes"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"binary":"./plugin-demo"}`), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(src, "goalos-daemon"), []byte("daemon-bytes"), 0644); err != nil {
				t.Fatal(err)
			}
			ext := ".tar.gz"
			if format == "zip" {
				ext = ".zip"
			}
			out := filepath.Join(tmp, "out", "goalos-test"+ext)
			if err := run([]string{"-format", format, "-src", src, "-out", out}); err != nil {
				t.Fatalf("archive run failed: %v", err)
			}

			modes := map[string]os.FileMode{}
			switch format {
			case "zip":
				zr, err := zip.OpenReader(out)
				if err != nil {
					t.Fatal(err)
				}
				defer zr.Close()
				for _, f := range zr.File {
					if f.FileInfo().IsDir() {
						continue
					}
					modes[f.Name] = f.Mode()
				}
			default:
				f, err := os.Open(out)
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
						t.Fatal(err)
					}
					if hdr.Typeflag != tar.TypeReg {
						continue
					}
					modes[hdr.Name] = os.FileMode(hdr.Mode)
				}
			}

			if modes["goalos-daemon"].Perm() != 0755 {
				t.Errorf("daemon mode = %v, want 0755 (even when host fs mode was 0644)", modes["goalos-daemon"])
			}
			if modes["plugins/capability/demo/plugin-demo"].Perm() != 0755 {
				t.Errorf("plugin binary mode = %v, want 0755", modes["plugins/capability/demo/plugin-demo"])
			}
			if modes["plugins/capability/demo/plugin.json"].Perm() != 0644 {
				t.Errorf("manifest mode = %v, want 0644", modes["plugins/capability/demo/plugin.json"])
			}
		})
	}
}

func TestReleaseArchive_ErrorPathsFailClosed(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "stage")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "goalos-daemon"), []byte("d"), 0755); err != nil {
		t.Fatal(err)
	}
	cases := [][]string{
		{"-format", "rar", "-src", src, "-out", filepath.Join(tmp, "a.rar")},
		{"-format", "zip", "-src", filepath.Join(tmp, "missing-src"), "-out", filepath.Join(tmp, "b.zip")},
		{"-format", "zip", "-src", src, "-out", filepath.Join(src, "inside.zip")},
		{"-format", "zip", "-src", src, "-out", ""},
	}
	for i, args := range cases {
		if err := run(args); err == nil {
			t.Errorf("case %d expected error for args %v, got nil", i, args)
		}
	}
}
