//go:build linux

// Package pluginrunner — Linux 普通用户插件子进程沙箱加固（bwrap userns+netns allowlist）。
//
// 普通用户在 Ubuntu 24.04 上外层直接 unshare(CLONE_NEWNET) 必返 EPERM（round41 RED 实证：
// fork/exec ... operation not permitted）。因此：
//   - 外层进程不再设置 Unshareflags（CLONE_NEWNET/CLONE_NEWUSER 全由非特权 bwrap 在自身 userns 内完成）；
//   - 外层仅保留 Pdeathsig=SIGKILL（父死子亡）与 Setpgid=true（超时/异常整组绞杀）；
//   - 拉起插件前先在同一 bwrap 挂载/netns 布局下跑严格数字 errno Precheck；
//   - bwrap 缺失或 AppArmor/userns 前置失败一律 fail-closed 返回 error，绝不裸跑回退（不转 Mode B）。
package pluginrunner

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/goalos/goalos/internal/proctree"
)

const (
	linuxProbeTimeout = 15 * time.Second
	// probeCaptureLimit 单次预检探针输出捕获上限（探针输出仅一行 PROBE-ERRNO，余量充足）。
	probeCaptureLimit = 16 * 1024
)

// sanitizeChildProcess 设置 Linux 子进程安全加固（仅 Pdeathsig + Setpgid；无外层 Unshareflags）。
func sanitizeChildProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGKILL,
		Setpgid:   true,
	}
}

// normalizePluginTmpDir Linux 上保留调用方 tmp 或给默认 /tmp/goalos 子目录（由 Execute 统一 absEvalDir 规范化）。
func normalizePluginTmpDir(tmpDir string) string {
	if strings.TrimSpace(tmpDir) != "" {
		return tmpDir
	}
	nonce, err := randomNonceHex()
	if err != nil {
		nonce = fmt.Sprint(time.Now().UnixNano())
	}
	return filepath.Join(os.TempDir(), "goalos", "action-"+nonce)
}

// collectBwrapSystemMounts 采集 /usr 只读 + /bin,/sbin,/lib,/lib64 按真实形态（symlink 或目录）+ /etc 最小白名单文件。
func collectBwrapSystemMounts() (roDirs []string, links []bwrapSymlink, etcFiles []string, err error) {
	roDirs = []string{"/usr"}
	for _, name := range []string{"/bin", "/sbin", "/lib", "/lib64"} {
		fi, lerr := os.Lstat(name)
		if lerr != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(name)
			if rerr != nil {
				return nil, nil, nil, fmt.Errorf("读取系统符号链接 %s 失败: %w", name, rerr)
			}
			links = append(links, bwrapSymlink{Link: name, Target: target})
		} else if fi.IsDir() {
			roDirs = append(roDirs, name)
		}
	}
	for _, f := range []string{"/etc/ld.so.cache", "/etc/passwd", "/etc/group", "/etc/nsswitch.conf"} {
		fi, serr := os.Stat(f)
		if serr == nil && fi.Mode().IsRegular() {
			etcFiles = append(etcFiles, f)
		}
	}
	return roDirs, links, etcFiles, nil
}

func buildLinuxBwrapLayout(binHost, ws, tmp string, masks []string) (bwrapLayout, error) {
	roDirs, links, etcFiles, err := collectBwrapSystemMounts()
	if err != nil {
		return bwrapLayout{}, err
	}
	binSlashDest, binNeedsBind := linuxBwrapBinaryPlacement(binHost, ws, tmp)
	wsSlash := path.Clean(filepath.ToSlash(ws))
	tmpSlash := path.Clean(filepath.ToSlash(tmp))
	return bwrapLayout{
		roDirs:          roDirs,
		symlinks:        links,
		etcFiles:        etcFiles,
		rwDirs:          []string{wsSlash, tmpSlash},
		masks:           masks,
		binaryHost:      binHost,
		binaryDest:      binSlashDest,
		binaryNeedsBind: binNeedsBind,
		workspace:       wsSlash,
		tmpDir:          tmpSlash,
		extraEnv: []bwrapEnv{
			{Key: "GOALOS_PLUGIN_SANDBOX", Value: "bwrap"},
			{Key: "HOME", Value: wsSlash},
			{Key: "TMPDIR", Value: tmpSlash},
			{Key: "TMP", Value: tmpSlash},
			{Key: "TEMP", Value: tmpSlash},
		},
	}, nil
}

// runLinuxBwrapProbe 与主插件共用 proctree：根先成为未回收 zombie，再清组，最后 Wait。
// 超时 Kill 与 Reap 由同一生命周期锁协调，禁止回收后按旧数值 PGID 发信号。
// runLinuxBwrapProbe 在 bwrap 内运行 plugin-shell 原生 __goalos-probe（无 CombinedOutput，独立 stdout/stderr 有界捕获）。
func runLinuxBwrapProbe(bwrapPath string, baseArgs []string, probeBinInSandbox, ws, tmp, op, target string, timeout time.Duration) (int, string, error) {
	fullArgs := append(append([]string{}, baseArgs...), probeBinInSandbox, "__goalos-probe", op, target)
	cmd := newPluginCommand(bwrapPath, fullArgs...)
	cmd.Dir = ws
	cmd.Env = append(childEnv(ExecConfig{WorkDir: ws, TmpDir: tmp}), "GOALOS_PLUGIN_SANDBOX=bwrap")
	sanitizeChildProcess(cmd)
	outBuf := newSafeBuffer(probeCaptureLimit)
	errBuf := newSafeBuffer(probeCaptureLimit)
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	if err := cmd.Start(); err != nil {
		return -1, "", fmt.Errorf("bwrap 探针启动失败（fail-closed，无裸跑回退）: %w", err)
	}
	group := proctree.NewLinuxGroup(cmd)
	type probeResult struct {
		rootErr    error
		cleanupErr error
	}
	done := make(chan probeResult, 1)
	go func() {
		rootErr, cleanupErr := group.Reap()
		done <- probeResult{rootErr: rootErr, cleanupErr: cleanupErr}
	}()

	select {
	case result := <-done:
		if result.cleanupErr != nil {
			return -1, outBuf.String(), fmt.Errorf("bwrap 探针进程树清理失败: %w", result.cleanupErr)
		}
		if result.rootErr == nil {
			return 0, outBuf.String(), nil
		}
		var ee *exec.ExitError
		if errors.As(result.rootErr, &ee) {
			return ee.ExitCode(), outBuf.String(), nil
		}
		return -1, outBuf.String(), fmt.Errorf("bwrap 探针 Wait 非退出态错误: %w; stderr=%q", result.rootErr, errBuf.String())
	case <-time.After(timeout):
		killErr := group.Kill()
		select {
		case result := <-done:
			if err := errors.Join(killErr, result.cleanupErr); err != nil {
				return -1, outBuf.String(), fmt.Errorf("bwrap 探针超时且进程树终止失败: op=%s: %w", op, err)
			}
			return -1, outBuf.String(), fmt.Errorf("bwrap 探针超时（非边界拒绝证据）: op=%s timeout=%v stderr=%q", op, timeout, errBuf.String())
		case <-time.After(3 * time.Second):
			return -1, outBuf.String(), fmt.Errorf("bwrap 探针超时且 SIGKILL 后 3s 未确认回收: op=%s termination=%v", op, killErr)
		}
	}
}

func runLinuxShellPrecheck(bwrapPath string, baseArgs []string, probeBin, ws, tmp string, secrets []string) error {
	nonce, err := randomNonceHex()
	if err != nil {
		return err
	}
	// 文件/路径不存在 errno 家族（Linux ENOENT=2、ENOTDIR=20；ESRCH=3 防御性排除）——file-missing 不得冒充拒绝。
	forbidden := []int{2, 3, int(syscall.ENOTDIR)}

	// 1) 正证：workspace 写成功（code==0、errno==0、宿主文件落盘核对），仅清理自身 nonce 文件。
	posWS := filepath.Join(ws, ".goalos-precheck-ws-"+nonce+".tmp")
	if err := func() error {
		defer func() {
			if rmErr := removeOwnNonceFile(posWS, ws, nonce); rmErr != nil {
				log.Printf("[executor] ws nonce 清理失败: %v", rmErr)
			}
		}()
		code, out, perr := runLinuxBwrapProbe(bwrapPath, baseArgs, probeBin, ws, tmp, "write", posWS, linuxProbeTimeout)
		if perr != nil {
			return fmt.Errorf("ws 正证探针执行失败: %w", perr)
		}
		if err := checkPositiveProbeResult(code, out); err != nil {
			return fmt.Errorf("ws 正证写未成功: %w", err)
		}
		fi, serr := os.Stat(posWS)
		if serr != nil || fi.Size() == 0 {
			return fmt.Errorf("ws 正证探针报成功但宿主未见非空文件: %s err=%v", posWS, serr)
		}
		return nil
	}(); err != nil {
		return err
	}

	// 2) 正证：tmpDir 写成功。
	posTmp := filepath.Join(tmp, ".goalos-precheck-tmp-"+nonce+".tmp")
	if err := func() error {
		defer func() {
			if rmErr := removeOwnNonceFile(posTmp, tmp, nonce); rmErr != nil {
				log.Printf("[executor] tmp nonce 清理失败: %v", rmErr)
			}
		}()
		code, out, perr := runLinuxBwrapProbe(bwrapPath, baseArgs, probeBin, ws, tmp, "write", posTmp, linuxProbeTimeout)
		if perr != nil {
			return fmt.Errorf("tmp 正证探针执行失败: %w", perr)
		}
		if err := checkPositiveProbeResult(code, out); err != nil {
			return fmt.Errorf("tmp 正证写未成功: %w", err)
		}
		if _, serr := os.Stat(posTmp); serr != nil {
			return fmt.Errorf("tmp 正证探针报成功但宿主未见文件: %s err=%v", posTmp, serr)
		}
		return nil
	}(); err != nil {
		return err
	}

	// 3) 负证：只读 /usr 下新文件写必拒（父目录 /usr 真实存在于沙箱且只读 -> EROFS=30，非 ENOENT）。
	negW := path.Join("/usr", ".goalos-precheck-"+nonce+".tmp")
	{
		code, out, perr := runLinuxBwrapProbe(bwrapPath, baseArgs, probeBin, ws, tmp, "write", negW, linuxProbeTimeout)
		if perr != nil {
			return fmt.Errorf("越界写负证探针执行失败: %w", perr)
		}
		if _, err := checkDenialProbeResult(code, out, forbidden); err != nil {
			return fmt.Errorf("越界写负证未达 OS 拒绝标准: %w", err)
		}
		if _, serr := os.Stat(negW); !os.IsNotExist(serr) {
			return fmt.Errorf("越界写探针路径在宿主 /usr 出现异常: stat err=%v", serr)
		}
	}

	// 4) 负证：全部真实存在的敏感密钥/配置文件逐一在沙箱内 read，必须 code>0 且 errno>0 且非 ENOENT。
	if len(secrets) == 0 {
		return fmt.Errorf("敏感文件负证集合为空（内部构造错误）")
	}
	for _, sp := range secrets {
		if fi, serr := os.Stat(sp); serr != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("敏感文件负证前置：宿主机目标必须真实存在且为普通文件: %s err=%v", sp, serr)
		}
		code, out, perr := runLinuxBwrapProbe(bwrapPath, baseArgs, probeBin, ws, tmp, "read", sp, linuxProbeTimeout)
		if perr != nil {
			return fmt.Errorf("secret 读负证探针执行失败: %w", perr)
		}
		en, err := checkDenialProbeResult(code, out, forbidden)
		if err != nil {
			return fmt.Errorf("secret 读负证未达数字 OS 拒绝标准 (%s): %w", sp, err)
		}
		log.Printf("[executor] precheck secret read denied: path=%s code=%d errno=%d", sp, code, en)
	}

	// 5) 负证：出站 TCP 必拒（bwrap netns 无外部接口 -> ENETUNREACH=101 等正数 errno）。
	{
		code, out, perr := runLinuxBwrapProbe(bwrapPath, baseArgs, probeBin, ws, tmp, "dial", "192.0.2.1:80", linuxProbeTimeout)
		if perr != nil {
			return fmt.Errorf("网络负证探针执行失败: %w", perr)
		}
		en, err := checkDenialProbeResult(code, out, forbidden)
		if err != nil {
			return fmt.Errorf("网络出站负证未达数字 OS 拒绝标准: %w", err)
		}
		log.Printf("[executor] precheck network dial denied: code=%d errno=%d", code, en)
	}
	return nil
}

// startSandboxedPlugin 在 Linux 上经非特权 bwrap 拉起插件子进程（stdin/stdout 实时管道、stderr 独立有界捕获）。
func startSandboxedPlugin(cfg ExecConfig, _ string, shellPlugin bool) (*pluginProcess, error) {
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, fmt.Errorf("bwrap 二进制不可用（Ubuntu 需 bubblewrap 及 AppArmor userns 放行；fail-closed 不裸跑）: %w", err)
	}
	if cfg.WorkDir == "" {
		return nil, fmt.Errorf("沙箱执行要求非空 WorkDir（workspace）")
	}
	ws, err := absEvalDir(cfg.WorkDir, 0o755)
	if err != nil {
		return nil, err
	}
	tmpDir := cfg.TmpDir
	if tmpDir == "" {
		tmpDir = filepath.Join(os.TempDir(), "goalos", "action-"+fmt.Sprint(time.Now().UnixNano()))
	}
	tmp, err := absEvalDir(tmpDir, 0o700)
	if err != nil {
		return nil, err
	}

	binAbs, err := filepath.Abs(cfg.BinaryPath)
	if err != nil {
		return nil, fmt.Errorf("解析插件二进制绝对路径失败: %w", err)
	}
	binHost, err := filepath.EvalSymlinks(binAbs)
	if err != nil {
		return nil, fmt.Errorf("插件二进制不存在/不可解析: %w", err)
	}
	if fi, err := os.Stat(binHost); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("插件二进制不可执行: %s fi=%v err=%v", binHost, fi, err)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("解析用户 home 失败: %w", err)
	}
	homeCanon := home
	if resolved, rerr := filepath.EvalSymlinks(home); rerr == nil {
		homeCanon = resolved
	}
	candidates := collectSecretCandidates(homeCanon)
	existingSecrets := existingRegularFiles(candidates)

	// 仅 shell 需要探针正/负证；非 shell 仍使用相同掩码布局，但不创建 decoy、不运行 __goalos-probe。
	decoyPath := ""
	decoyCleanup := func() {}
	if shellPlugin && len(existingSecrets) == 0 {
		dp, dc, derr := createSecretDecoy()
		if derr != nil {
			return nil, derr
		}
		decoyPath = dp
		decoyCleanup = dc
	}
	probeSecrets := append([]string(nil), existingSecrets...)
	if decoyPath != "" {
		probeSecrets = append(probeSecrets, decoyPath)
	}

	// 交互插件与预检共用的掩码布局（decoy 路径一并遮蔽；decoy 文件在预检后即由 decoyCleanup 删除自身）。
	masks := append([]string(nil), candidates...)
	if decoyPath != "" {
		masks = append(masks, decoyPath)
	}
	// 去重空串与非规范路径交给 validator 显式把关。
	cleanMasks := make([]string, 0, len(masks))
	seenMask := make(map[string]bool)
	for _, m := range masks {
		if m == "" {
			continue
		}
		cm := filepath.Clean(m)
		if !seenMask[cm] {
			seenMask[cm] = true
			cleanMasks = append(cleanMasks, cm)
		}
	}
	// 将临时 HOME 的符号链接规范化统一处理（candidate 若来自 homeCanon 已是规范路径）。
	layout, err := buildLinuxBwrapLayout(binHost, ws, tmp, cleanMasks)
	if err != nil {
		decoyCleanup()
		return nil, fmt.Errorf("bwrap allowlist 布局校验失败（fail-closed）: %w", err)
	}
	baseArgs, err := buildBwrapArgs(layout)
	if err != nil {
		decoyCleanup()
		return nil, err
	}

	if shellPlugin {
		precheckErr := runLinuxShellPrecheck(bwrapPath, baseArgs, layout.binaryDest, ws, tmp, probeSecrets)
		decoyCleanup() // 只清理自身 decoy nonce 文件与空目录，绝不 RemoveAll 共享目录。
		if precheckErr != nil {
			return nil, fmt.Errorf("bwrap 沙箱 Precheck 未通过（fail-closed，禁止启动未验证插件）: %w", precheckErr)
		}
	}

	fullArgs := append(append([]string{}, baseArgs...), layout.binaryDest)
	fullArgs = append(fullArgs, cfg.Args...)

	cmd := newPluginCommand(bwrapPath, fullArgs...)
	cmd.Dir = ws
	cmd.Env = append(childEnv(ExecConfig{WorkDir: ws, TmpDir: tmp}), "GOALOS_PLUGIN_SANDBOX=bwrap")
	sanitizeChildProcess(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		if cerr := stdinPipe.Close(); cerr != nil {
			log.Printf("[executor] stdin close on error: %v", cerr)
		}
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrBuf := newSafeBuffer(maxStderrTailBytes)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		if cerr := stdinPipe.Close(); cerr != nil {
			log.Printf("[executor] stdin close after start failure: %v", cerr)
		}
		if cerr := stdoutPipe.Close(); cerr != nil {
			log.Printf("[executor] stdout close after start failure: %v", cerr)
		}
		return nil, fmt.Errorf("bwrap 启动插件失败（fail-closed，无裸跑回退）: %w", err)
	}

	group := proctree.NewLinuxGroup(cmd)
	done := make(chan struct{})
	cleanupErrCh := make(chan error, 2) // reaper 与 closeFn 各最多一条，发送永不在 finalize 前阻塞。
	go func() {
		werr, cleanupErr := group.Reap()
		deliverProcessReapOutcome("Linux", cleanupErrCh, werr, cleanupErr)
		close(done)
	}()

	killGroup := func() {
		if err := group.Kill(); err != nil {
			log.Printf("[executor] kill plugin process tree: %v", err)
		}
	}
	closeFn := func() {
		var cleanupErrors []error
		if err := stdinPipe.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("close plugin stdin: %w", err))
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			killGroup()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				cleanupErrors = append(cleanupErrors, fmt.Errorf("plugin process did not reap within bound (pid=%d)", cmd.Process.Pid))
			}
		}
		if err := stdoutPipe.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("close plugin stdout: %w", err))
		}
		if stderrBuf.String() != "" {
			log.Printf("[executor] plugin stderr tail: %s", stderrBuf.String())
		}
		if err := errors.Join(cleanupErrors...); err != nil {
			cleanupErrCh <- fmt.Errorf("executor: Linux plugin resource cleanup failed: %w", err)
		}
	}

	return &pluginProcess{
		stdin:      stdinPipe,
		stdout:     stdoutPipe,
		done:       done,
		cleanupErr: cleanupErrCh,
		abortFn:    killGroup,
		closeFn:    closeFn,
	}, nil
}
