// executor_bwrap_layout.go — Linux bwrap allowlist 挂载布局纯构造与冲突校验（跨平台纯函数便于单测）。
//
// 布局原则（round41 强制约束）：
//   - 绝不 --ro-bind / /（否则只读挂载也会泄漏 ~/.goalos/secrets.key 等敏感内容供读取）。
//   - 根是 bwrap 自带的新 tmpfs：只挂载 /usr（只读）+ 系统符号链接 + 最小 /etc 白名单文件
//   - /proc（隔离 pidns 内 procfs）+ /dev（最小伪设备 devtmpfs）。
//   - workspace / tmpDir 单独 rw --bind，是唯一可写宿主目录；tmpDir 允许嵌套在 workspace 内
//     （或反向嵌套），生成 argv 时严格按父目录在前、子目录在后发射 --bind，避免父 bind 覆盖子挂载点。
//   - 敏感密钥/配置文件路径用 --dir 在目标路径建 tmpfs 目录挂载点遮蔽——路径存在、绝非 ENOENT，
//     原生 read 返回 EISDIR(21)>0。mask 只允许位于私有 tmpfs 根的非系统挂载路径；
//     位于 /usr 等 ro-bind 内的 mask 一律由 validator 拒绝，不能依赖 overmount 语义。
//     mask 不得等于或覆盖整个 roDir，不得落在 workspace/tmp 内或其祖先。
//   - 插件二进制若不在 /usr 或 ws/tmp 内，ro-bind 到专用固定路径 /goalos-bin/plugin（绝不被挂载遮蔽，
//     绝不产生非法嵌套挂载）。--dir 遮蔽只在沙箱挂载命名空间内建挂载点，从不触碰宿主真实目录。
//   - 网络命名空间：--unshare-all + 显式 --unshare-net，绝不 --share-net，绝不 --cap-add。
package pluginrunner

import (
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// bwrapSymlink 沙箱内符号链接（Link 为沙箱路径，Target 为链接目标字符串）。
type bwrapSymlink struct {
	Link   string
	Target string
}

// bwrapEnv 非 secret 环境键值（经 bwrap --setenv 显式注入沙箱）。
type bwrapEnv struct {
	Key   string
	Value string
}

// bwrapLayout bwrap allowlist 布局输入（所有沙箱内路径使用 POSIX 绝对路径且已 path.Clean）。
type bwrapLayout struct {
	roDirs          []string
	symlinks        []bwrapSymlink
	etcFiles        []string
	rwDirs          []string
	masks           []string
	binaryHost      string
	binaryDest      string
	binaryNeedsBind bool
	workspace       string
	tmpDir          string
	extraEnv        []bwrapEnv
}

func isCleanAbsPosix(p string) bool {
	return p != "" && path.IsAbs(p) && path.Clean(p) == p
}

func pathUnder(p, root string) bool {
	if p == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(p, "/")
	}
	return strings.HasPrefix(p, root+"/")
}

func sortedUniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func hasExactDuplicateString(in []string) bool {
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		if seen[s] {
			return true
		}
		seen[s] = true
	}
	return false
}

// sortRwdDirsParentFirst 父目录在前、子目录在后（深度优先升序，同深度字典序保证确定性），不改写输入切片。
func sortRwdDirsParentFirst(in []string) []string {
	out := append([]string(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		di := strings.Count(out[i], "/")
		dj := strings.Count(out[j], "/")
		if di != dj {
			return di < dj
		}
		return out[i] < out[j]
	})
	return out
}

// linuxBwrapBinaryPlacement 计算插件二进制在 bwrap 沙箱内的落点与是否需要额外 ro-bind（纯函数跨平台可测）。
func linuxBwrapBinaryPlacement(binHost, ws, tmp string) (dest string, needsBind bool) {
	binSlash := path.Clean(filepath.ToSlash(binHost))
	wsSlash := path.Clean(filepath.ToSlash(ws))
	tmpSlash := path.Clean(filepath.ToSlash(tmp))
	visible := pathUnder(binSlash, "/usr") || pathUnder(binSlash, wsSlash) || pathUnder(binSlash, tmpSlash)
	if visible {
		return binSlash, false
	}
	return "/goalos-bin/plugin", true
}

// validateBwrapLayout 校验挂载布局：精确重复/覆盖冲突/二进制不可见/secret 掩码遮蔽工作区或系统根目录。
func validateBwrapLayout(l bwrapLayout) error {
	if !isCleanAbsPosix(l.workspace) || l.workspace == "/" {
		return fmt.Errorf("bwrap workspace 非规范绝对路径或为根: %q", l.workspace)
	}
	if !isCleanAbsPosix(l.tmpDir) || l.tmpDir == "/" {
		return fmt.Errorf("bwrap tmpDir 非规范绝对路径或为根: %q", l.tmpDir)
	}
	if l.workspace == l.tmpDir {
		return fmt.Errorf("bwrap workspace 与 tmpDir 不得相同（精确冲突）: %s", l.workspace)
	}
	// tmpDir 嵌套在 workspace 内（或反向嵌套）允许：buildBwrapArgs 保证父 --bind 先于子 --bind。
	if !isCleanAbsPosix(l.binaryDest) || l.binaryDest == "/" {
		return fmt.Errorf("bwrap binaryDest 非规范绝对路径或为根: %q", l.binaryDest)
	}

	// 精确重复必须在去重排序前拒绝（禁止静默去重掩盖上游重复挂载/重复遮蔽请求）。
	if hasExactDuplicateString(l.roDirs) {
		return fmt.Errorf("bwrap roDirs 存在精确重复路径: %v", l.roDirs)
	}
	if hasExactDuplicateString(l.rwDirs) {
		return fmt.Errorf("bwrap rwDirs 存在精确重复路径: %v", l.rwDirs)
	}
	if hasExactDuplicateString(l.masks) {
		return fmt.Errorf("bwrap masks 存在精确重复路径: %v", l.masks)
	}
	if hasExactDuplicateString(l.etcFiles) {
		return fmt.Errorf("bwrap etcFiles 存在精确重复路径: %v", l.etcFiles)
	}
	linkSeen := make(map[string]bool, len(l.symlinks))
	for _, s := range l.symlinks {
		if linkSeen[s.Link] {
			return fmt.Errorf("bwrap symlinks 存在精确重复 Link: %q", s.Link)
		}
		linkSeen[s.Link] = true
	}

	roDirs := sortedUniqueStrings(l.roDirs)
	rwDirs := sortedUniqueStrings(l.rwDirs)
	if len(roDirs) == 0 {
		return fmt.Errorf("bwrap 至少需要一个只读系统目录（如 /usr）——否则动态/基础工具链不可执行")
	}
	for _, r := range roDirs {
		if !isCleanAbsPosix(r) || r == "/" {
			return fmt.Errorf("bwrap roDir 非法或等于根（禁止 --ro-bind / /）: %q", r)
		}
	}
	for _, r := range rwDirs {
		if !isCleanAbsPosix(r) || r == "/" {
			return fmt.Errorf("bwrap rwDir 非法或等于根: %q", r)
		}
	}

	if l.binaryNeedsBind {
		if !isCleanAbsPosix(l.binaryHost) {
			return fmt.Errorf("bwrap binaryHost 非规范绝对路径: %q", l.binaryHost)
		}
		for _, r := range append(append([]string{}, roDirs...), rwDirs...) {
			if pathUnder(l.binaryDest, r) || pathUnder(r, l.binaryDest) {
				return fmt.Errorf("bwrap 外部二进制落点不得与既有挂载嵌套/重叠: dest=%s mount=%s", l.binaryDest, r)
			}
		}
	} else {
		visible := false
		for _, r := range append(append([]string{}, roDirs...), rwDirs...) {
			if pathUnder(l.binaryDest, r) {
				visible = true
			}
		}
		if !visible {
			return fmt.Errorf("bwrap 声明 binaryNeedsBind=false 但 binaryDest 不在任何已挂载目录下（二进制将不可见）: %s", l.binaryDest)
		}
	}

	// 符号链接目标不破坏布局。
	for _, s := range l.symlinks {
		if !isCleanAbsPosix(s.Link) || s.Link == "/" || s.Target == "" {
			return fmt.Errorf("bwrap symlink 非法: %+v", s)
		}
		for _, r := range append(append([]string{}, roDirs...), rwDirs...) {
			if pathUnder(s.Link, r) {
				return fmt.Errorf("bwrap symlink 落在已挂载目录内: %s under %s", s.Link, r)
			}
		}
	}

	etcFiles := sortedUniqueStrings(l.etcFiles)
	for _, f := range etcFiles {
		if !isCleanAbsPosix(f) || !strings.HasPrefix(f, "/etc/") {
			return fmt.Errorf("bwrap etcFiles 仅允许 /etc 下单文件白名单: %q", f)
		}
	}

	// secret 掩码路径：bwrap --dir 只能创建目录，不能遮蔽只读挂载内的文件。
	// 因此 roDir 及其内部路径一律拒绝，避免把秘密暴露成“已遮蔽”的假安全。
	rwRoots := append(append([]string{}, rwDirs...), l.workspace, l.tmpDir)
	masks := sortedUniqueStrings(l.masks)
	for _, m := range masks {
		if !isCleanAbsPosix(m) || m == "/" {
			return fmt.Errorf("bwrap mask 路径非法: %q", m)
		}
		for _, r := range roDirs {
			if pathUnder(m, r) {
				return fmt.Errorf("bwrap mask 落在只读系统挂载内（--dir 不能遮蔽文件）: mask=%s roDir=%s", m, r)
			}
			if pathUnder(r, m) {
				return fmt.Errorf("bwrap mask 不得等于或覆盖只读系统挂载根: mask=%s roDir=%s", m, r)
			}
		}
		for _, r := range rwRoots {
			if pathUnder(m, r) || pathUnder(r, m) {
				return fmt.Errorf("bwrap mask 与可写 workspace/tmp 重叠（拒绝遮蔽工作区/tmp 或其父路径）: mask=%s rw=%s", m, r)
			}
		}
		if pathUnder(m, l.binaryDest) || pathUnder(l.binaryDest, m) {
			return fmt.Errorf("bwrap mask 与插件二进制路径冲突: %s vs %s", m, l.binaryDest)
		}
		for _, f := range etcFiles {
			if pathUnder(f, m) {
				return fmt.Errorf("bwrap mask 覆盖 /etc 白名单文件或其挂载点: mask=%s etc=%s", m, f)
			}
		}
		if m == "/proc" || m == "/dev" || pathUnder(m, "/proc") || pathUnder(m, "/dev") {
			return fmt.Errorf("bwrap mask 不得位于 /proc 或 /dev 内: %s", m)
		}
		for _, s := range l.symlinks {
			if pathUnder(m, s.Link) || pathUnder(s.Link, m) {
				return fmt.Errorf("bwrap mask 与沙箱 symlink 冲突: mask=%s link=%s", m, s.Link)
			}
		}
	}
	for i, a := range masks {
		for _, b := range masks[i+1:] {
			if pathUnder(a, b) || pathUnder(b, a) {
				return fmt.Errorf("bwrap mask 路径互相嵌套（--dir 相互遮蔽冲突）: %s 与 %s", a, b)
			}
		}
	}
	return nil
}

// buildBwrapArgs 生成 bwrap 参数（以 "--" 结尾；调用方随后追加 binaryDest 与精确 argv，绝不拼 shell 字符串）。
func buildBwrapArgs(l bwrapLayout) ([]string, error) {
	if err := validateBwrapLayout(l); err != nil {
		return nil, err
	}
	roDirs := sortedUniqueStrings(l.roDirs)
	rwDirs := sortRwdDirsParentFirst(l.rwDirs)
	etcFiles := sortedUniqueStrings(l.etcFiles)
	masks := sortedUniqueStrings(l.masks)
	links := append([]bwrapSymlink(nil), l.symlinks...)
	sort.Slice(links, func(i, j int) bool { return links[i].Link < links[j].Link })

	args := []string{
		"--unshare-all", "--unshare-net",
		"--die-with-parent", "--new-session",
	}
	for _, d := range roDirs {
		args = append(args, "--ro-bind", d, d)
	}
	for _, s := range links {
		args = append(args, "--symlink", s.Target, s.Link)
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev")
	// /etc 为 tmpfs 根上的新目录（非只读 bind），其内文件挂载点由 bwrap 在 tmpfs 中创建。
	args = append(args, "--dir", "/etc")
	for _, f := range etcFiles {
		args = append(args, "--ro-bind", f, f)
	}
	// secret 掩码以 --dir（tmpfs 目录挂载）放在所有 ro-bind 之后发射：
	// validator 已拒绝 roDir 内的 mask；此处只在私有 tmpfs 根创建允许的隔离目录。
	// 同时仍在 rw --bind 之前完成，且绝不触碰宿主真实目录。
	for _, m := range masks {
		args = append(args, "--dir", m)
	}
	// rw 目录父在前子在后——支持 tmp 嵌套在 ws 内（--bind ws 后 --bind ws/tmp）。
	for _, d := range rwDirs {
		args = append(args, "--bind", d, d)
	}
	if l.binaryNeedsBind {
		bdir := path.Dir(l.binaryDest)
		if bdir != "/" {
			args = append(args, "--dir", bdir)
		}
		args = append(args, "--ro-bind", l.binaryHost, l.binaryDest)
	}
	// 私有根 tmpfs 本身也必须只读；已有 workspace/tmp 子挂载保持 rw。
	args = append(args, "--remount-ro", "/")
	for _, kv := range l.extraEnv {
		if kv.Key != "" {
			args = append(args, "--setenv", kv.Key, kv.Value)
		}
	}
	args = append(args, "--chdir", l.workspace, "--")
	return args, nil
}
