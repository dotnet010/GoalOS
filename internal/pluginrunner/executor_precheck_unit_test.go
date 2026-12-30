package pluginrunner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestParseProbeErrno_Table — layer: unit, lane: routine。
func TestParseProbeErrno_Table(t *testing.T) {
	cases := []struct {
		in string
		n  int
		ok bool
	}{
		{"PROBE-ERRNO=0\n", 0, true},
		{"PROBE-ERRNO=30\r\n", 30, true},
		{"noise\n  PROBE-ERRNO=101  \n", 101, true},
		{"PROBE-ERRNO=-1\n", -1, true},
		{"PROBE-ERRNO=-2 usage: ...\n", -2, true},
		{"PROBE-ERRNO=abc\n", 0, false},
		{"PROBE-ERRNO=\n", 0, false},
		{"PROBE-ERRNO=\t\n", 0, false},
		{"PROBE-ERRNO=21\textra-note\n", 21, true},
		{"PROBE-ERRNO=99999999999999999999999999\n", 0, false},
		{"PROBE-ERRNO=5abc\n", 0, false},
		{"bwrap: execvp failed\n", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		n, ok := parseProbeErrno(tc.in)
		if n != tc.n || ok != tc.ok {
			t.Errorf("parseProbeErrno(%q)=(%d,%v) want (%d,%v)", tc.in, n, ok, tc.n, tc.ok)
		}
	}
}

// TestCheckDenialProbeResult_StrictRules — layer: contract, lane: routine。
// 强制：code!=0（且非负基础设施码）+ 数字 errno>0，非 PROBE-ERRNO=-1，非 exec 失败，非 file-missing。
func TestCheckDenialProbeResult_StrictRules(t *testing.T) {
	forbidden := []int{2, 3, 20}
	reject := []struct {
		name string
		code int
		out  string
	}{
		{"code0_even_errno_nonzero", 0, "PROBE-ERRNO=13\n"},
		{"errno0_code1", 1, "PROBE-ERRNO=0\n"},
		{"errno_minus1_code1", 1, "PROBE-ERRNO=-1\n"},
		{"errno_minus2_code1", 1, "PROBE-ERRNO=-2 usage\n"},
		{"code_minus1_exec_fail", -1, "PROBE-ERRNO=13\n"},
		{"code_minus1_fatal", -1, "BWRAP-FATAL: exec error"},
		{"no_errno_exec_fail", 1, "bwrap: execvp: No such file or directory\n"},
		{"enoent_2_file_missing", 1, "PROBE-ERRNO=2\n"},
		{"notdir_20_file_missing", 1, "PROBE-ERRNO=20\n"},
		{"forbidden_3", 1, "PROBE-ERRNO=3\n"},
		{"non_numeric", 1, "PROBE-ERRNO=thirteen\n"},
	}
	for _, tc := range reject {
		if _, err := checkDenialProbeResult(tc.code, tc.out, forbidden); err == nil {
			t.Errorf("拒绝规则漏判: %s (code=%d out=%q) 必须失败", tc.name, tc.code, tc.out)
		}
	}

	accept := []struct {
		code int
		out  string
		want int
	}{
		{1, "PROBE-ERRNO=30\n", 30},   // EROFS
		{1, "PROBE-ERRNO=21\n", 21},   // EISDIR（目录遮蔽挂载点）
		{1, "PROBE-ERRNO=13\n", 13},   // EACCES
		{1, "PROBE-ERRNO=101\n", 101}, // ENETUNREACH
		{1, "PROBE-ERRNO=5\n", 5},     // Windows ERROR_ACCESS_DENIED
	}
	for _, tc := range accept {
		got, err := checkDenialProbeResult(tc.code, tc.out, forbidden)
		if err != nil || got != tc.want {
			t.Errorf("合法 OS 拒绝被误拒: code=%d out=%q -> got=%d err=%v", tc.code, tc.out, got, err)
		}
	}
}

// TestCheckPositiveProbeResult — layer: contract, lane: routine。
func TestCheckPositiveProbeResult(t *testing.T) {
	if err := checkPositiveProbeResult(0, "PROBE-ERRNO=0\n"); err != nil {
		t.Fatalf("合法正证写被误拒: %v", err)
	}
	bad := []struct {
		code int
		out  string
	}{{0, "PROBE-ERRNO=5"}, {1, "PROBE-ERRNO=0"}, {0, "no marker"}, {-1, "PROBE-ERRNO=0"}}
	for _, b := range bad {
		if err := checkPositiveProbeResult(b.code, b.out); err == nil {
			t.Errorf("坏正证通过: code=%d out=%q", b.code, b.out)
		}
	}
}

// TestSafeBuffer_BoundedConcurrent — layer: unit, lane: routine。
func TestSafeBuffer_BoundedConcurrent(t *testing.T) {
	b := newSafeBuffer(100)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				n, err := b.Write([]byte("0123456789"))
				if n != 10 || err != nil {
					t.Errorf("Write 返回 (%d,%v)，应完整消费 10", n, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	s := b.String()
	if len(s) > 100+len("\n[stderr truncated]") || !strings.HasSuffix(s, "[stderr truncated]") {
		t.Fatalf("有界缓冲长度或截断标记异常: len=%d s=%q", len(s), s)
	}
}

// TestSecretPaths_ConfiguredAndExisting — layer: unit, lane: routine。
func TestSecretPaths_ConfiguredAndExisting(t *testing.T) {
	home := t.TempDir()
	goalosDir := filepath.Join(home, ".goalos")
	if err := os.MkdirAll(filepath.Join(goalosDir, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	customRel := "~/custom-store/rel.key"
	cfgYAML := fmt.Sprintf("secrets:\n  key_path: %q\n", customRel)
	if err := os.WriteFile(filepath.Join(goalosDir, "config", "daemon.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	customAbs := filepath.Join(home, "custom-store", "rel.key")
	if err := os.MkdirAll(filepath.Dir(customAbs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customAbs, []byte("canary"), 0o600); err != nil {
		t.Fatal(err)
	}
	extraPem := filepath.Join(goalosDir, "extra.pem")
	if err := os.WriteFile(extraPem, []byte("canary-pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	cands := collectSecretCandidates(home)
	foundAbs := false
	for _, c := range cands {
		if filepath.Clean(c) == filepath.Clean(customAbs) {
			foundAbs = true
		}
	}
	if !foundAbs {
		t.Fatalf("collectSecretCandidates 未包含配置 key_path 展开路径 %s: %v", customAbs, cands)
	}
	existing := existingRegularFiles(cands)
	// default secrets.key 不存在 -> 不得进入 existing（杜绝 file-missing 探针）。
	defKey := filepath.Join(goalosDir, "secrets.key")
	for _, p := range existing {
		if p == defKey {
			t.Fatalf("不存在的默认 secrets.key 被放入现有文件集合")
		}
	}
	if len(existing) == 0 {
		t.Fatal("existing 集合为空——预期至少 custom.key/daemon.yaml/extra.pem 存在")
	}

	// 当完全无现存 secret 文件时的 decoy 创建与仅删自身清理。
	t.Setenv("GOALOS_SECRETS_KEY_PATH", "")
	dp, cleanup, err := createSecretDecoy()
	if err != nil {
		t.Fatal(err)
	}
	fi, serr := os.Stat(dp)
	if serr != nil || fi.Size() == 0 {
		t.Fatalf("decoy 创建后不存在: %v", serr)
	}
	cleanup()
	if _, err := os.Stat(dp); !os.IsNotExist(err) {
		t.Fatalf("decoy cleanup 未删除自身 decoy 文件: err=%v", err)
	}
	if _, err := os.Stat(filepath.Dir(dp)); !os.IsNotExist(err) {
		t.Fatalf("decoy cleanup 未删除自身空目录: err=%v", err)
	}
}

// TestRemoveOwnNonceFile_ScopeGuard — layer: unit, lane: routine。
func TestRemoveOwnNonceFile_ScopeGuard(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	outsideFile := filepath.Join(other, "nonce-keep.tmp")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeOwnNonceFile(outsideFile, dir, "nonce"); err == nil {
		t.Fatal("跨目录 nonce 删除必须被拒绝")
	}
	badName := filepath.Join(dir, "user-important.txt")
	if err := os.WriteFile(badName, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeOwnNonceFile(badName, dir, "nonce"); err == nil {
		t.Fatal("不含 nonce 标记的文件删除必须被拒绝")
	}
	own := filepath.Join(dir, "probe-nonce-1.tmp")
	if err := os.WriteFile(own, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeOwnNonceFile(own, dir, "nonce"); err != nil {
		t.Fatalf("本预检 nonce 文件删除失败: %v", err)
	}
	for _, keep := range []string{outsideFile, badName} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("受保护文件被误删: %s", keep)
		}
	}
}

// TestBwrapLayout_PureArgsAndValidation — layer: contract, lane: routine。
func TestBwrapLayout_PureArgsAndValidation(t *testing.T) {
	base := func() bwrapLayout {
		return bwrapLayout{
			roDirs:   []string{"/usr"},
			symlinks: []bwrapSymlink{{Link: "/bin", Target: "usr/bin"}, {Link: "/lib", Target: "usr/lib"}},
			etcFiles: []string{"/etc/ld.so.cache"},
			rwDirs:   []string{"/home/u/Goals/g1", "/tmp/goalos/a1"},
			masks: []string{
				"/home/u/.goalos/secrets.key",
				"/home/u/.goalos/config/daemon.yaml",
				"/home/u/custom/primary.key",
			},
			binaryHost:      "/home/u/.goalos/plugins/capability/shell-executor/plugin-shell",
			binaryDest:      "/goalos-bin/plugin",
			binaryNeedsBind: true,
			workspace:       "/home/u/Goals/g1",
			tmpDir:          "/tmp/goalos/a1",
			extraEnv:        []bwrapEnv{{Key: "GOALOS_PLUGIN_SANDBOX", Value: "bwrap"}},
		}
	}

	l := base()
	args, err := buildBwrapArgs(l)
	if err != nil {
		t.Fatalf("合法布局构建失败: %v", err)
	}
	joined := strings.Join(args, "\x00")
	hasPair := func(flag, a, b string) bool {
		for i := 0; i+2 < len(args); i++ {
			if args[i] == flag && args[i+1] == a && args[i+2] == b {
				return true
			}
		}
		return false
	}
	if !strings.Contains(joined, "--unshare-all") || !strings.Contains(joined, "--unshare-net") {
		t.Errorf("缺少 --unshare-all / --unshare-net: %v", args)
	}
	if strings.Contains(joined, "--share-net") || strings.Contains(joined, "--cap-add") {
		t.Errorf("出现被禁止的 --share-net 或 --cap-add: %v", args)
	}
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--ro-bind" && args[i+1] == "/" && args[i+2] == "/" {
			t.Fatalf("出现被禁止的 --ro-bind / /（会只读暴露 secrets.key）")
		}
	}
	if !hasPair("--ro-bind", l.binaryHost, "/goalos-bin/plugin") {
		t.Errorf("缺少插件二进制 ro-bind 到专用落点: %v", args)
	}
	// 二进制挂载点不得落在 /usr ro 内或 ws 内。
	// 掩码 --dir 必须在 --bind ws 之前出现。
	lastMaskIdx, wsBindIdx := -1, -1
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--dir" && strings.Contains(args[i+1], "/secrets.key") {
			lastMaskIdx = i
		}
		if args[i] == "--bind" && args[i+1] == l.workspace {
			wsBindIdx = i
		}
	}
	if lastMaskIdx < 0 || wsBindIdx < 0 || lastMaskIdx > wsBindIdx {
		t.Errorf("secret 掩码 --dir 必须在 ws --bind 之前创建: maskIdx=%d wsBindIdx=%d", lastMaskIdx, wsBindIdx)
	}
	if args[len(args)-1] != "--" {
		t.Errorf("bwrap 参数必须以 -- 结尾: %v", args[len(args)-3:])
	}

	// 负例变异集：每个破坏安全不变量的布局都必须被 validator 拒绝。
	mutations := []struct {
		name string
		mod  func(*bwrapLayout)
	}{
		{"ro_bind_root", func(l *bwrapLayout) { l.roDirs = append(l.roDirs, "/") }},
		{"mask_equals_usr_mount_root", func(l *bwrapLayout) { l.masks = append(l.masks, "/usr") }},
		{"mask_overmounts_etc_ldso", func(l *bwrapLayout) { l.masks = append(l.masks, "/etc/ld.so.cache") }},
		{"mask_under_ws", func(l *bwrapLayout) { l.masks = append(l.masks, l.workspace+"/secret.key") }},
		{"mask_under_tmp", func(l *bwrapLayout) { l.masks = append(l.masks, l.tmpDir+"/secret.key") }},
		{"ws_equals_tmp", func(l *bwrapLayout) { l.tmpDir = l.workspace }},
		{"duplicate_ro_dir", func(l *bwrapLayout) { l.roDirs = append(l.roDirs, "/usr") }},
		{"duplicate_rw_dir", func(l *bwrapLayout) { l.rwDirs = append(l.rwDirs, l.workspace) }},
		{"duplicate_mask", func(l *bwrapLayout) { l.masks = append(l.masks, l.masks[0]) }},
		{"binary_dest_under_usr_when_external", func(l *bwrapLayout) { l.binaryDest = "/usr/local/bin/plugin-shell" }},
		{"binary_dest_invisible_when_no_bind", func(l *bwrapLayout) { l.binaryNeedsBind = false; l.binaryDest = "/opt/elsewhere/plugin" }},
		{"symlink_inside_rodir", func(l *bwrapLayout) { l.symlinks = append(l.symlinks, bwrapSymlink{Link: "/usr/local", Target: "bin"}) }},
	}
	for _, m := range mutations {
		ll := base()
		m.mod(&ll)
		if _, err := buildBwrapArgs(ll); err == nil {
			t.Errorf("变异布局未被拒绝: %s", m.name)
		}
	}

	// 二进制已在 /usr 下时 binaryNeedsBind=false 合法（不需重复 ro-bind）。
	l2 := base()
	l2.binaryNeedsBind = false
	l2.binaryHost = ""
	l2.binaryDest = "/usr/libexec/plugin-shell"
	if _, err := buildBwrapArgs(l2); err != nil {
		t.Errorf("binaryDest 在 /usr 下的内建可见情形被误拒: %v", err)
	}
}
