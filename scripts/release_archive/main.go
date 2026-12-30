// release_archive — 发布归档打包辅助工具（纯 Go，跨平台确定性 tar.gz / zip）。
// 只读取 -src 目录内容（不含外层包装目录），拒绝符号链接与非普通文件，
// 二进制文件 Unix 权限位固定 0755（跨平台交叉编译时不受 Windows NTFS 模式位影响），.json 固定 0644。
package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var fixedArchiveTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

type archiveEntry struct {
	fullPath string
	name     string // slash-separated relative path
	isDir    bool
	size     int64
}

func collectEntries(src string) ([]archiveEntry, error) {
	var entries []archiveEntry
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			entries = append(entries, archiveEntry{fullPath: p, name: relSlash, isDir: true})
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refuse to archive non-regular entry: %s (%s)", p, info.Mode())
		}
		entries = append(entries, archiveEntry{fullPath: p, name: relSlash, size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	if len(entries) == 0 {
		return nil, fmt.Errorf("source directory has zero entries: %s", src)
	}
	return entries, nil
}

func writeTarGz(out string, entries []archiveEntry) (err error) {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	gz := gzip.NewWriter(f)
	gz.ModTime = fixedArchiveTime
	gz.OS = 255 // unknown OS — deterministic cross-platform gzip header
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		mode := int64(0755)
		if strings.HasSuffix(e.name, ".json") {
			mode = 0644
		}
		if e.isDir {
			hdr := &tar.Header{
				Typeflag: tar.TypeDir, Name: e.name + "/", Mode: 0755,
				ModTime: fixedArchiveTime, Format: tar.FormatUSTAR,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			continue
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg, Name: e.name, Mode: mode, Size: e.size,
			ModTime: fixedArchiveTime, Format: tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		srcFile, err := os.Open(e.fullPath)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, srcFile)
		closeErr := srcFile.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func writeZip(out string, entries []archiveEntry) (err error) {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	zw := zip.NewWriter(f)
	for _, e := range entries {
		mode := os.FileMode(0755)
		if strings.HasSuffix(e.name, ".json") {
			mode = 0644
		}
		name := e.name
		method := uint16(zip.Deflate)
		if e.isDir {
			name += "/"
			mode |= os.ModeDir
			method = zip.Store
		}
		hdr := &zip.FileHeader{Name: name, Method: method}
		hdr.SetMode(mode)
		hdr.Modified = fixedArchiveTime
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		if e.isDir {
			continue
		}
		srcFile, err := os.Open(e.fullPath)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, srcFile)
		closeErr := srcFile.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return zw.Close()
}

func run(args []string) error {
	fset := flag.NewFlagSet("release_archive", flag.ContinueOnError)
	format := fset.String("format", "", "archive format: tar.gz or zip")
	src := fset.String("src", "", "staging directory whose contents become archive root")
	out := fset.String("out", "", "destination archive file path")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if *format != "tar.gz" && *format != "zip" {
		return fmt.Errorf("-format must be tar.gz or zip, got %q", *format)
	}
	if *src == "" || *out == "" {
		return fmt.Errorf("-src and -out are required")
	}
	srcAbs, err := filepath.Abs(*src)
	if err != nil {
		return err
	}
	outAbs, err := filepath.Abs(*out)
	if err != nil {
		return err
	}
	info, err := os.Stat(srcAbs)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("-src must be an existing directory: %s (%v)", srcAbs, err)
	}
	if rel, err := filepath.Rel(srcAbs, outAbs); err == nil && (rel == "." || (!strings.HasPrefix(rel, "..") && rel != "")) {
		return fmt.Errorf("-out must not be inside -src: out=%s src=%s", outAbs, srcAbs)
	}
	entries, err := collectEntries(srcAbs)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outAbs), 0755); err != nil {
		return err
	}
	if *format == "tar.gz" {
		err = writeTarGz(outAbs, entries)
	} else {
		err = writeZip(outAbs, entries)
	}
	if err != nil {
		_ = os.Remove(outAbs)
		return err
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "release_archive: %v\n", err)
		os.Exit(1)
	}
}
