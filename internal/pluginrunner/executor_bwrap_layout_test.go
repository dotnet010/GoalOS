package pluginrunner

import (
	"strings"
	"testing"
)

// layer: unit, lane: routine（纯参数构造，零 OS 副作用、零管理员）。

func bwrapArgIndex(args []string, want ...string) int {
	for i := 0; i+len(want) <= len(args); i++ {
		match := true
		for j, w := range want {
			if args[i+j] != w {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func validNestedBwrapLayout() bwrapLayout {
	return bwrapLayout{
		roDirs:   []string{"/usr"},
		symlinks: []bwrapSymlink{{Link: "/bin", Target: "usr/bin"}},
		etcFiles: []string{"/etc/ld.so.cache"},
		rwDirs:   []string{"/home/u/ws", "/tmp/goalos/a1"},
		masks: []string{
			"/home/u/.goalos/secrets.key",
		},
		binaryHost:      "/opt/goalos/plugin-shell",
		binaryDest:      "/goalos-bin/plugin",
		binaryNeedsBind: true,
		workspace:       "/home/u/ws",
		tmpDir:          "/tmp/goalos/a1",
	}
}

func TestBwrapLayout_TmpNestedInWorkspaceParentBindBeforeChild(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ws      string
		tmp     string
		reverse bool
	}{
		{"direct_child", "/home/u/ws", "/home/u/ws/tmp", false},
		{"deep_child_reversed_rw_order", "/home/u/ws", "/home/u/ws/.goalos-tmp/sub", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := validNestedBwrapLayout()
			l.workspace = tc.ws
			l.tmpDir = tc.tmp
			if tc.reverse {
				l.rwDirs = []string{tc.tmp, tc.ws}
			} else {
				l.rwDirs = []string{tc.ws, tc.tmp}
			}
			args, err := buildBwrapArgs(l)
			if err != nil {
				t.Fatalf("tmp 嵌套在 ws 内必须允许（parent bind 在前）：被拒 %v", err)
			}
			pIdx := bwrapArgIndex(args, "--bind", tc.ws, tc.ws)
			cIdx := bwrapArgIndex(args, "--bind", tc.tmp, tc.tmp)
			if pIdx < 0 || cIdx < 0 {
				t.Fatalf("缺少 ws/tmp rw --bind: pIdx=%d cIdx=%d args=%v", pIdx, cIdx, args)
			}
			if pIdx >= cIdx {
				t.Fatalf("父 rw bind 必须先于子 rw bind: parentIdx=%d childIdx=%d args=%v", pIdx, cIdx, args)
			}
			chdirIdx := bwrapArgIndex(args, "--chdir", tc.ws)
			if chdirIdx < 0 || args[len(args)-1] != "--" {
				t.Fatalf("--chdir/-- 结尾异常: %v", args)
			}
		})
	}
}

func TestBwrapLayout_RejectsMaskUnderRoUsr(t *testing.T) {
	l := validNestedBwrapLayout()
	l.masks = []string{"/usr/local/etc/goalos/secrets.key"}
	if _, err := buildBwrapArgs(l); err == nil || !strings.Contains(err.Error(), "只读系统挂载内") {
		t.Fatalf("ro-bound /usr 下的 secret mask 必须 fail-closed，不能用 --dir 假造遮蔽: %v", err)
	}
}

func TestBwrapLayout_RejectsExactDuplicatesAndConflicts(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*bwrapLayout)
	}{
		{"duplicate_rw_dir", func(l *bwrapLayout) { l.rwDirs = append(l.rwDirs, l.workspace) }},
		{"duplicate_ro_dir", func(l *bwrapLayout) { l.roDirs = append(l.roDirs, "/usr") }},
		{"duplicate_mask", func(l *bwrapLayout) { l.masks = append(l.masks, l.masks[0]) }},
		{"duplicate_etc_file", func(l *bwrapLayout) { l.etcFiles = append(l.etcFiles, l.etcFiles[0]) }},
		{"duplicate_symlink_link", func(l *bwrapLayout) { l.symlinks = append(l.symlinks, bwrapSymlink{Link: "/bin", Target: "usr/bin"}) }},
		{"ws_equals_tmp", func(l *bwrapLayout) { l.tmpDir = l.workspace; l.rwDirs = []string{l.workspace} }},
		{"mask_under_ws_nested_tmp_layout", func(l *bwrapLayout) { l.masks = append(l.masks, l.workspace+"/secret.key") }},
		{"mask_under_tmp_nested_in_ws", func(l *bwrapLayout) { l.masks = append(l.masks, l.tmpDir+"/secret.key") }},
		{"mask_equals_usr_root_mount", func(l *bwrapLayout) { l.masks = append(l.masks, "/usr") }},
		{"mask_ancestor_of_workspace", func(l *bwrapLayout) { l.masks = append(l.masks, "/home/u") }},
		{"mask_ancestor_of_nested_tmp", func(l *bwrapLayout) { l.masks = append(l.masks, l.workspace) }},
		{"mask_ancestor_of_binary_dest", func(l *bwrapLayout) { l.masks = append(l.masks, "/goalos-bin") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := validNestedBwrapLayout()
			tc.mod(&l)
			args, err := buildBwrapArgs(l)
			if err == nil {
				t.Fatalf("重复/冲突布局必须被拒绝，实际成功: args=%v", strings.TrimSpace(strings.Join(args, " ")))
			}
		})
	}
}

func TestBwrapLayout_ProbeBinaryPlacementAndMountGuarantee(t *testing.T) {
	// linuxBwrapBinaryPlacement 与 buildLinuxBwrapLayout 共用同一纯函数——保证测试计算的 binaryDest 即沙箱真实路径。
	dest, needBind := linuxBwrapBinaryPlacement("/tmp/goalos-build/plugin-shell", "/home/u/ws", "/tmp/goalos/a1")
	if dest != "/goalos-bin/plugin" || !needBind {
		t.Fatalf("外部二进制应绑定到 /goalos-bin/plugin: dest=%s bind=%v", dest, needBind)
	}
	inUsrDest, inUsrBind := linuxBwrapBinaryPlacement("/usr/libexec/plugin-shell", "/home/u/ws", "/tmp/goalos/a1")
	if inUsrDest != "/usr/libexec/plugin-shell" || inUsrBind {
		t.Fatalf("/usr 下二进制应直接可见无需额外 bind: dest=%s bind=%v", inUsrDest, inUsrBind)
	}
	inWsDest, inWsBind := linuxBwrapBinaryPlacement("/home/u/ws/bin/plugin-shell", "/home/u/ws", "/tmp/goalos/a1")
	if inWsDest != "/home/u/ws/bin/plugin-shell" || inWsBind {
		t.Fatalf("ws 下二进制已随 ws 挂载可见: dest=%s bind=%v", inWsDest, inWsBind)
	}

	// 纯布局挂载覆盖证明：bwrap 根为新 tmpfs（不 bind / 根），只有被 --bind/--ro-bind 覆盖的沙箱路径才存在。
	l := validNestedBwrapLayout()
	l.binaryDest, l.binaryNeedsBind = dest, needBind
	args, err := buildBwrapArgs(l)
	if err != nil {
		t.Fatal(err)
	}
	if !bwrapPathCoveredByBinds(args, "/goalos-bin/plugin") {
		t.Fatal("binaryDest 必须被 --ro-bind 覆盖（保证挂载）")
	}
	if !bwrapPathCoveredByBinds(args, l.workspace+"/tree-helper") {
		t.Fatal("ws 内 staged helper 必须被 ws --bind 覆盖（保证挂载）")
	}
	if bwrapPathCoveredByBinds(args, "/tmp/go-build999999/pluginrunner.test") {
		t.Fatal("未挂载的宿主测试二进制路径不得判定为已挂载（旧 os.Args[0] 127 根因）")
	}
}

// bwrapPathCoveredByBinds 纯函数判断沙箱路径是否落在任一 bind 目标目录/文件挂载点下（根 tmpfs 上未挂载即不存在）。
func bwrapPathCoveredByBinds(args []string, sandboxPath string) bool {
	covered := false
	for i := 0; i+2 < len(args); i++ {
		switch args[i] {
		case "--bind", "--ro-bind":
			dst := args[i+2]
			if pathUnder(sandboxPath, dst) {
				covered = true
			}
		case "--dir":
			// --dir 只保证空目录本身存在，目录下普通文件不自动存在。
			if sandboxPath == args[i+1] {
				covered = true
			}
		}
	}
	return covered
}
