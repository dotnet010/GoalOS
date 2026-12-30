//go:build !windows

package pluginrunner

import (
	"fmt"
	"path/filepath"
	"strings"
)

// darwinSeatbeltLaunch 同一组规范化路径同时供 TARGET_BINARY、实际 argv 与工作目录使用。
// 独立纯构造文件使符号链接契约可在非 Darwin CI 上验证；实机 SBPL 仍由 Darwin 车道验收。
type darwinSeatbeltLaunch struct {
	workspace string
	tmpDir    string
	homeDir   string
	binary    string
}

func canonicalizeDarwinSeatbeltLaunch(ws, tmp, home, bin string, homeErr error) (darwinSeatbeltLaunch, error) {
	if homeErr != nil {
		return darwinSeatbeltLaunch{}, fmt.Errorf("resolve darwin home: %w", homeErr)
	}
	resolve := func(label, p string) (string, error) {
		if strings.TrimSpace(p) == "" {
			return "", fmt.Errorf("darwin Seatbelt %s path is empty", label)
		}
		absolute, err := filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("make darwin Seatbelt %s path absolute: %w", label, err)
		}
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			return "", fmt.Errorf("canonicalize darwin Seatbelt %s path: %w", label, err)
		}
		return resolved, nil
	}
	workspace, err := resolve("workspace", ws)
	if err != nil {
		return darwinSeatbeltLaunch{}, err
	}
	tmpDir, err := resolve("tmp", tmp)
	if err != nil {
		return darwinSeatbeltLaunch{}, err
	}
	homeDir, err := resolve("home", home)
	if err != nil {
		return darwinSeatbeltLaunch{}, err
	}
	binary, err := resolve("binary", bin)
	if err != nil {
		return darwinSeatbeltLaunch{}, err
	}
	return darwinSeatbeltLaunch{workspace: workspace, tmpDir: tmpDir, homeDir: homeDir, binary: binary}, nil
}

func (l darwinSeatbeltLaunch) args(profilePath string, pluginArgs []string) []string {
	args := []string{
		"-f", profilePath,
		"-D", "WORKSPACE_DIR=" + l.workspace,
		"-D", "TMP_DIR=" + l.tmpDir,
		"-D", "HOME_DIR=" + l.homeDir,
		"-D", "TARGET_BINARY=" + l.binary,
		"--", l.binary,
	}
	return append(args, pluginArgs...)
}
