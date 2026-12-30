//go:build windows

// provider_winac_stdio_windows.go — WinAC AppContainer 窄交互进程面（round41）。
//
// 新增原因：既有 spawnInContainer 把 stdout/stderr 合写到临时文件且 StdInput 保持 0，
// 无法承载 plugin-shell 前端实时 stdin/stdout HMAC 两行协议（且旧 Execute 在 Windows 完全未走 WinAC）。
// 本文件在既有 WinAC Provider/HandleGuard/Job/ACL/profile 生命周期内补充最小管道 spawn 原语：
//   - 真实匿名管道 stdin/stdout + 独立 stderr 管道（绝不合并 stderr 到 HMAC stdout；StdInput≠0）；
//   - PROC_THREAD_ATTRIBUTE_HANDLE_LIST 精确白名单仅 3 个子进程端句柄（父端句柄不泄漏进子进程，
//     否则子进程持有自身管道写端导致 EOF 永不到达）；
//   - SUSPENDED 创建 -> AssignProcessToJobObject(h.job KILL_ON_JOB_CLOSE) -> ResumeThread：
//     先入 Job 再运行（无先跑后入竞态；WinAC Job 绞杀覆盖全部子孙）；
//   - 环境块来自 userenv.CreateEnvironmentBlock(token, bInherit=0)（本机实测 AppContainer 下自拼
//     lpEnvironment 非空指针必返 ERROR_INVALID_ENVIRONMENT(203)，而 CreateEnvironmentBlock 可过且不继承父进程秘密 env）；
//   - CREATE_NO_WINDOW headless 执行；零裸跑回退；
//   - Precheck 数字 errno 严格判定（code>0 且 errno>0，排除文件不存在 2/3 与合成负码；正证写 code=0 且 errno=0
//     且宿主文件真实落盘）；仅清理自身 nonce 文件；全过才置 HandleRunning。
package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	procThreadAttributeHandleListWinAC = 0x00020002
	winACStdioProbeTimeout             = 15 * time.Second
	winACPrecheckCaptureBytes          = 32 * 1024
)

// 测试缝只替换等待原语；生产始终为 Windows API。
var (
	winACStdioWaitForSingleObject = windows.WaitForSingleObject
	winACStdioGetExitCodeProcess  = windows.GetExitCodeProcess
)

// WinACStdioProcess WinAC 内交互子进程的父端句柄集（由 SpawnWinACStdioProcess 创建）。
type WinACStdioProcess struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser

	mu         sync.Mutex
	procHandle windows.Handle
	pid        uint32
	done       chan struct{} // 进程物理退出后关闭（reaper 写入 exitCode 之后 close）
	exitCode   uint32
	reapErr    error // 等待/退出码操作性错误；done 关闭前写入，ReapError 与 Done 建立同步
	stdinOnce  sync.Once
	stdinErr   error
	closeOnce  sync.Once
	closeErr   error
}

// Done 进程物理退出信号通道。
func (p *WinACStdioProcess) Done() <-chan struct{} { return p.done }

// ReapError 返回等待原语或退出码读取的操作性错误。
// 等待失败时 Done 保持打开；物理退出已确认但退出码读取失败时 Done 关闭且此错误仍阻断成功结果。
func (p *WinACStdioProcess) ReapError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reapErr
}

// ExitCode 进程退出码（仅在 <-p.Done() 后读取有效）。
func (p *WinACStdioProcess) ExitCode() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return int(p.exitCode)
}

// PID 子进程 PID（日志/诊断用）。
func (p *WinACStdioProcess) PID() int { return int(p.pid) }

// Kill 终止根进程（进程树绞杀由所属 WinAC Job Release 关闭句柄兜底）。
func (p *WinACStdioProcess) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		return nil
	default:
	}
	if p.procHandle == 0 {
		return nil
	}
	// Windows 对已退出但对象句柄尚在的僵尸进程 TerminateProcess 会返回 ERROR_ACCESS_DENIED——先用 STILL_ACTIVE(259) 核实存活。
	const win32StillActiveExitCode uint32 = 259 // WinBase.h STILL_ACTIVE = 0x103（区别于 ERROR_STILL_ACTIVE=1062）
	var code uint32
	if err := windows.GetExitCodeProcess(p.procHandle, &code); err == nil && code != win32StillActiveExitCode {
		return nil
	}
	return windows.TerminateProcess(p.procHandle, 1)
}

// CloseStdin 关闭父端 stdin 写端（幂等——调用方与 Close 重复调用均安全）。
func (p *WinACStdioProcess) CloseStdin() error {
	p.stdinOnce.Do(func() {
		if p.Stdin != nil {
			p.stdinErr = p.Stdin.Close()
		}
	})
	return p.stdinErr
}

// Close 关闭父端管道与进程句柄（幂等；不改变 Job/Handle 生命周期——由调用方 Release guard 清理沙箱）。
func (p *WinACStdioProcess) Close() error {
	p.closeOnce.Do(func() {
		if err := p.CloseStdin(); err != nil {
			p.closeErr = err
		}
		if p.Stdout != nil {
			if err := p.Stdout.Close(); err != nil && p.closeErr == nil {
				p.closeErr = err
			}
		}
		if p.Stderr != nil {
			if err := p.Stderr.Close(); err != nil && p.closeErr == nil {
				p.closeErr = err
			}
		}
		p.mu.Lock()
		if p.procHandle != 0 {
			select {
			case <-p.done:
				if err := windows.CloseHandle(p.procHandle); err != nil && p.closeErr == nil {
					p.closeErr = err
				}
				p.procHandle = 0
			default:
				// 等待失败或不可中断 wedge 时物理死亡未确认。保留句柄供宿主取证，
				// 同时由 WinAC tainted 路径保留 SID/profile，绝不制造释放后使用。
				if p.closeErr == nil {
					p.closeErr = fmt.Errorf("winac process handle retained: physical exit is unconfirmed")
				}
			}
		}
		p.mu.Unlock()
	})
	return p.closeErr
}

func winACEscapeArgs(binary string, args []string) string {
	var b strings.Builder
	b.WriteString(syscall.EscapeArg(binary))
	for _, a := range args {
		b.WriteByte(' ')
		b.WriteString(syscall.EscapeArg(a))
	}
	return b.String()
}

// SpawnWinACStdioProcess 在指定 WinAC HandleGuard 内以真实三管道拉起交互进程（默认继承 AC Job 生命周期）。
func SpawnWinACStdioProcess(guard *HandleGuard, binary string, args []string, dir string) (*WinACStdioProcess, error) {
	if guard == nil || guard.inner == nil {
		return nil, fmt.Errorf("winac stdio spawn: HandleGuard 为空")
	}
	inner, ok := guard.inner.(*winACHandle)
	if !ok {
		return nil, fmt.Errorf("winac stdio spawn: 句柄非 winACHandle（拒绝降级裸跑）: %T", guard.inner)
	}
	if binary == "" {
		return nil, fmt.Errorf("winac stdio spawn: binary 为空")
	}
	if dir == "" {
		dir = inner.p.workspace
	}

	// 1) 非继承匿名管道三对：父端保持不可继承；子端显式 HANDLE_FLAG_INHERIT 且仅入 HANDLE_LIST。
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 0}
	var inR, inW, outR, outW, errR, errW windows.Handle
	mustClose := []windows.Handle{}
	closePipeSet := func() {
		for _, h := range mustClose {
			if h != 0 {
				if cerr := windows.CloseHandle(h); cerr != nil {
					log.Printf("[winac-stdio] CloseHandle cleanup warning: %v", cerr)
				}
			}
		}
	}
	makePipe := func(r *windows.Handle, w *windows.Handle) error {
		if err := windows.CreatePipe(r, w, sa, 0); err != nil {
			return err
		}
		mustClose = append(mustClose, *r, *w)
		return nil
	}
	if err := makePipe(&inR, &inW); err != nil {
		return nil, fmt.Errorf("CreatePipe stdin: %w", err)
	}
	if err := makePipe(&outR, &outW); err != nil {
		closePipeSet()
		return nil, fmt.Errorf("CreatePipe stdout: %w", err)
	}
	if err := makePipe(&errR, &errW); err != nil {
		closePipeSet()
		return nil, fmt.Errorf("CreatePipe stderr: %w", err)
	}
	for _, h := range []windows.Handle{inR, outW, errW} {
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			closePipeSet()
			return nil, fmt.Errorf("SetHandleInformation inherit: %w", err)
		}
	}

	// 2) 非 secret 原生环境块（不继承父进程环境——绝不把 daemon 密钥环境带给插件）。
	procCEB := winACUserenv.NewProc("CreateEnvironmentBlock")
	procDEB := winACUserenv.NewProc("DestroyEnvironmentBlock")
	var envPtr unsafe.Pointer
	r1, _, cebErr := procCEB.Call(uintptr(unsafe.Pointer(&envPtr)), uintptr(windows.GetCurrentProcessToken()), 0)
	if r1 == 0 || envPtr == nil {
		closePipeSet()
		return nil, fmt.Errorf("CreateEnvironmentBlock(bInherit=0) 失败: r1=%d err=%v（fail-closed）", r1, cebErr)
	}
	defer procDEB.Call(uintptr(envPtr))

	// CreateEnvironmentBlock 继续提供唯一的非继承基础环境。coverage 测试模式下
	// 只注入 GOCOVERDIR=沙箱 tmp，绝不改为继承父进程环境或透传父 coverage 目录。
	processEnv := (*uint16)(envPtr)
	var coverageEnv []uint16
	if os.Getenv("GOCOVERDIR") != "" {
		block, coverErr := winACEnvironmentBlockWithCoverage(envPtr, inner.p.tmpDir)
		if coverErr != nil {
			closePipeSet()
			return nil, fmt.Errorf("winac coverage environment construction failed: %w", coverErr)
		}
		coverageEnv = block
		processEnv = &coverageEnv[0]
	}

	// 3) StartupInfoEx + SecurityCapabilities + HandleList（恰好 3 个子端句柄）。
	secCaps := winACSecurityCapabilities{appContainerSid: inner.sid}
	attrList, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		closePipeSet()
		return nil, fmt.Errorf("NewProcThreadAttributeList: %w", err)
	}
	defer attrList.Delete()
	if err := attrList.Update(procThreadAttributeSecurityCapabilities, unsafe.Pointer(&secCaps), unsafe.Sizeof(secCaps)); err != nil {
		closePipeSet()
		return nil, fmt.Errorf("attr SecurityCapabilities: %w", err)
	}
	handles := [3]windows.Handle{inR, outW, errW}
	if err := attrList.Update(procThreadAttributeHandleListWinAC, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(windows.Handle(0))); err != nil {
		closePipeSet()
		return nil, fmt.Errorf("attr HandleList: %w", err)
	}

	var siex windows.StartupInfoEx
	siex.Cb = uint32(unsafe.Sizeof(siex))
	siex.Flags = startfUseStdHandles
	siex.StdInput = inR // 真实可读管道句柄，绝非 0
	siex.StdOutput = outW
	siex.StdErr = errW // 独立 stderr 句柄——不与 stdout HMAC 流合并
	siex.ProcThreadAttributeList = attrList.List()

	appPtr, err := windows.UTF16FromString(binary)
	if err != nil {
		closePipeSet()
		return nil, fmt.Errorf("binary 路径含 NUL: %w", err)
	}
	clPtr, err := windows.UTF16FromString(winACEscapeArgs(binary, args))
	if err != nil {
		closePipeSet()
		return nil, fmt.Errorf("命令行含 NUL: %w", err)
	}
	cwdPtr, err := windows.UTF16FromString(dir)
	if err != nil {
		closePipeSet()
		return nil, fmt.Errorf("cwd 路径含 NUL: %w", err)
	}

	// 状态与 wg 登记在 inner.mu 内原子完成（与 Release 的状态翻转互斥，防 Add-after-Wait）。
	inner.mu.Lock()
	if inner.state == HandleReleased || inner.state == HandleDestroyed {
		inner.mu.Unlock()
		closePipeSet()
		return nil, fmt.Errorf("winac stdio spawn: handle 已释放/销毁 state=%v", inner.state)
	}
	inner.wg.Add(1)
	inner.mu.Unlock()

	handedOff := false
	defer func() {
		if !handedOff {
			inner.wg.Done()
		}
	}()

	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | extendedStartupinfoPresent | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	createErr := windows.CreateProcess(&appPtr[0], &clPtr[0], nil, nil, true, flags, processEnv, &cwdPtr[0], &siex.StartupInfo, &pi)
	goruntime.KeepAlive(coverageEnv)
	if createErr != nil {
		closePipeSet()
		return nil, fmt.Errorf("AppContainer CreateProcess 失败（fail-closed 禁止降级裸跑）: %w", createErr)
	}
	// 子端句柄在父进程侧即刻关闭（子进程已继承副本）——之后父进程读写父端管道才正确产生 EOF。
	closeSetHandle := func(h windows.Handle) {
		if err := windows.CloseHandle(h); err != nil {
			log.Printf("[winac-stdio] close child pipe end warning: %v", err)
		}
	}
	closeSetHandle(inR)
	closeSetHandle(outW)
	closeSetHandle(errW)

	cleanupFailedProcess := func() {
		if terr := windows.TerminateProcess(pi.Process, 1); terr != nil {
			log.Printf("[winac-stdio] TerminateProcess on setup failure warning: %v", terr)
		}
		windows.WaitForSingleObject(pi.Process, 3000)
		closeSetHandle(pi.Process)
		closeSetHandle(pi.Thread)
		closeSetHandle(inW)
		closeSetHandle(outR)
		closeSetHandle(errR)
	}

	// SUSPENDED 期间先入 Job 再 Resume——不进入 Job 绝不放行运行。
	if err := windows.AssignProcessToJobObject(inner.job, pi.Process); err != nil {
		cleanupFailedProcess()
		return nil, fmt.Errorf("AssignProcessToJobObject 失败（fail-closed）: %w", err)
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		cleanupFailedProcess()
		return nil, fmt.Errorf("ResumeThread 失败: %w", err)
	}
	closeSetHandle(pi.Thread)

	p := &WinACStdioProcess{
		Stdin:      os.NewFile(uintptr(inW), "winac-stdin"),
		Stdout:     os.NewFile(uintptr(outR), "winac-stdout"),
		Stderr:     os.NewFile(uintptr(errR), "winac-stderr"),
		procHandle: pi.Process,
		pid:        pi.ProcessId,
		done:       make(chan struct{}),
	}
	wg := &inner.wg
	go func(procH windows.Handle, pid uint32) {
		defer wg.Done()
		event, werr := winACStdioWaitForSingleObject(procH, windows.INFINITE)
		if werr != nil || event != windows.WAIT_OBJECT_0 {
			var err error
			if werr != nil {
				err = fmt.Errorf("winac stdio WaitForSingleObject pid=%d event=%d: %w", pid, event, werr)
			} else {
				err = fmt.Errorf("winac stdio WaitForSingleObject pid=%d returned unexpected event=%d", pid, event)
			}
			p.mu.Lock()
			p.reapErr = err
			p.mu.Unlock()
			// 等待原语未证明物理退出：done 绝不关闭；SID/profile 必须按 tainted 保留。
			inner.tainted.Store(true)
			log.Printf("[winac-stdio] process reaping unconfirmed pid=%d: %v", pid, err)
			return
		}
		var code uint32
		if gerr := winACStdioGetExitCodeProcess(procH, &code); gerr != nil {
			p.mu.Lock()
			p.reapErr = fmt.Errorf("winac stdio GetExitCodeProcess pid=%d: %w", pid, gerr)
			p.mu.Unlock()
			log.Printf("[winac-stdio] GetExitCodeProcess warning pid=%d: %v", pid, gerr)
		}
		p.mu.Lock()
		p.exitCode = code
		p.mu.Unlock()
		close(p.done) // WAIT_OBJECT_0 已证明物理退出；reapErr（若有）先于 done 同步发布。
	}(pi.Process, pi.ProcessId)

	handedOff = true
	return p, nil
}

// GrantWinACShellBinaryACE 为会话 AppContainer SID 授予插件二进制自身 RX 权限（及父目录非继承遍历 RX 若尚缺）。
// 必须在调用方 Release guard（其会 FreeSid）之前调用返回的 cleanup——cleanup 只回收本次实际新增的 ACE。
func GrantWinACShellBinaryACE(guard *HandleGuard, binaryPath string) (func() error, error) {
	if guard == nil || guard.inner == nil {
		return nil, fmt.Errorf("binary ACE grant: guard 为空")
	}
	inner, ok := guard.inner.(*winACHandle)
	if !ok {
		return nil, fmt.Errorf("binary ACE grant: 非 WinAC 句柄")
	}
	abs, err := filepath.Abs(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("binary ACE grant: 绝对化失败 %w", err)
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("binary ACE grant: 目标非普通文件 %s err=%v", abs, err)
	}
	const rxMask = windows.GENERIC_READ | windows.GENERIC_EXECUTE
	var granted []string
	// 先父目录（仅本目录 inheritance=0，不传播到目录内其他文件）后文件——若父目录已有本 SID ACE 则不动它。
	for _, item := range []struct {
		p   string
		inh uint32
	}{{filepath.Dir(abs), 0}, {abs, 0}} {
		present, perr := winACACEPresent(item.p, inner.sid)
		if perr != nil {
			// 回滚已授予项。
			if rerr := revokeAllGranted(inner.sid, granted); rerr != nil {
				return nil, fmt.Errorf("检查已有 ACE 失败 (%w) 且回滚失败: %v", perr, rerr)
			}
			return nil, fmt.Errorf("检查已有 ACE 失败 %s: %w", item.p, perr)
		}
		if present {
			continue
		}
		if gerr := winACGrantACE(item.p, inner.sid, rxMask, item.inh); gerr != nil {
			if rerr := revokeAllGranted(inner.sid, granted); rerr != nil {
				return nil, fmt.Errorf("授予 binary RX ACE 失败 (%v) 且回滚失败: %w", gerr, rerr)
			}
			return nil, fmt.Errorf("授予 binary RX ACE 失败 %s: %w（fail-closed）", item.p, gerr)
		}
		granted = append(granted, item.p)
	}
	var cleanOnce sync.Once
	var cleanErr error
	return func() error {
		cleanOnce.Do(func() {
			cleanErr = revokeAllGranted(inner.sid, granted)
		})
		return cleanErr
	}, nil
}

func revokeAllGranted(sid *windows.SID, paths []string) error {
	var errs []string
	for i := len(paths) - 1; i >= 0; i-- {
		if err := winACRevokeACE(paths[i], sid); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("binary ACE 回收失败: %s", strings.Join(errs, "; "))
	}
	return nil
}

// ─── 严格数字 errno 预检（窄助手专用；不调用旧文件捕获式 Precheck） ───

type winACBoundBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *winACBoundBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return n, nil
}

func (b *winACBoundBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func winACParseErrno(out string) (int, bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "PROBE-ERRNO=") {
			continue
		}
		val := strings.TrimPrefix(line, "PROBE-ERRNO=")
		tok := val
		if idx := strings.IndexByte(val, ' '); idx >= 0 {
			tok = val[:idx]
		}
		n, err := strconv.Atoi(strings.TrimSpace(tok))
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func winACCheckDenial(code int, out string) (int, error) {
	if code <= 0 {
		return 0, fmt.Errorf("拒绝探针要求 code>0，实际 code=%d out=%q", code, out)
	}
	en, ok := winACParseErrno(out)
	if !ok || en <= 0 {
		return 0, fmt.Errorf("拒绝探针要求数字 errno>0（拒绝 0/-1/-N/缺失）: parsed=%v errno=%d out=%q", ok, en, out)
	}
	// ERROR_FILE_NOT_FOUND=2 / ERROR_PATH_NOT_FOUND=3 —— file-missing 不算边界拒绝。
	if en == int(syscall.ERROR_FILE_NOT_FOUND) || en == int(syscall.ERROR_PATH_NOT_FOUND) {
		return en, fmt.Errorf("拒绝探针 errno=%d 为文件/路径不存在——非边界拒绝: out=%q", en, out)
	}
	return en, nil
}

func winACCheckPositive(code int, out string) error {
	if code != 0 {
		return fmt.Errorf("正证探针 code!=0: code=%d out=%q", code, out)
	}
	en, ok := winACParseErrno(out)
	if !ok || en != 0 {
		return fmt.Errorf("正证探针缺 errno=0 数字证据: ok=%v errno=%d out=%q", ok, en, out)
	}
	return nil
}

func runWinACPrecheckProbe(ctx context.Context, guard *HandleGuard, probeBinary string, ws string, op, target string) (int, string, error) {
	proc, err := SpawnWinACStdioProcess(guard, probeBinary, []string{"__goalos-probe", op, target}, ws)
	if err != nil {
		return -1, "", err
	}
	defer func() {
		if cerr := proc.Close(); cerr != nil {
			log.Printf("[winac-stdio] precheck proc close warning: %v", cerr)
		}
	}()
	if err := proc.CloseStdin(); err != nil {
		log.Printf("[winac-stdio] close probe stdin warning: %v", err)
	}

	outB := &winACBoundBuf{max: winACPrecheckCaptureBytes}
	errB := &winACBoundBuf{max: winACPrecheckCaptureBytes}
	outDone := make(chan struct{})
	errDone := make(chan struct{})
	go func() {
		defer close(outDone)
		if _, cerr := io.Copy(outB, proc.Stdout); cerr != nil {
			log.Printf("[winac-stdio] stdout drain warning: %v", cerr)
		}
	}()
	go func() {
		defer close(errDone)
		if _, cerr := io.Copy(errB, proc.Stderr); cerr != nil {
			log.Printf("[winac-stdio] stderr drain warning: %v", cerr)
		}
	}()

	select {
	case <-proc.Done():
	case <-ctx.Done():
		if kerr := proc.Kill(); kerr != nil {
			log.Printf("[winac-stdio] ctx cancel kill probe warning: %v", kerr)
		}
		select {
		case <-proc.Done():
		case <-time.After(3 * time.Second):
			return -1, outB.String(), fmt.Errorf("ctx cancel 后探针未物理退出: %w", ctx.Err())
		}
		return -1, outB.String(), fmt.Errorf("预检探针因 ctx 取消终止（非边界拒绝证据）: %w; stderr=%q", ctx.Err(), errB.String())
	case <-time.After(winACStdioProbeTimeout):
		if kerr := proc.Kill(); kerr != nil {
			log.Printf("[winac-stdio] timeout kill probe warning: %v", kerr)
		}
		select {
		case <-proc.Done():
		case <-time.After(3 * time.Second):
			return -1, outB.String(), fmt.Errorf("探针超时强杀后 3s 未确认物理退出: op=%s", op)
		}
		return -1, outB.String(), fmt.Errorf("预检探针超时（非边界拒绝证据）: op=%s stderr=%q", op, errB.String())
	}

	// 进程已物理退出，管道写端随进程死亡关闭——有界等待读端排空收尾（绝不无限等）。
	select {
	case <-outDone:
	case <-time.After(3 * time.Second):
		return -1, outB.String(), fmt.Errorf("stdout 排空超时: op=%s", op)
	}
	select {
	case <-errDone:
	case <-time.After(3 * time.Second):
		return -1, outB.String(), fmt.Errorf("stderr 排空超时: op=%s", op)
	}
	if errB.String() != "" {
		return proc.ExitCode(), outB.String(), fmt.Errorf("探针 stderr 非空（探针自身报错）: op=%s stderr=%q", op, errB.String())
	}
	return proc.ExitCode(), outB.String(), nil
}

func removeWinACOwnNonce(path, expectedDir, nonce string) error {
	if filepath.Clean(filepath.Dir(path)) != filepath.Clean(expectedDir) || nonce == "" || !strings.Contains(filepath.Base(path), nonce) {
		return fmt.Errorf("拒绝清理非本预检 nonce 路径: %s", path)
	}
	err := os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清理本预检文件失败 %s: %w", path, err)
	}
	return nil
}

func winACNonceHex() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// RunWinACShellPrecheck 在 HandleRunning 前严格验证 WinAC 边界（正证 ws/tmp 写通；负证越界写/secret 读/出站 errno>0 且非 file-missing）。
func RunWinACShellPrecheck(ctx context.Context, guard *HandleGuard, probeBinary string, secretPaths []string, outsideWriteDir string) error {
	if guard == nil || guard.inner == nil {
		return fmt.Errorf("winac precheck: guard 为空")
	}
	inner, ok := guard.inner.(*winACHandle)
	if !ok {
		return fmt.Errorf("winac precheck: 非 WinAC 句柄")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ws, tmp := inner.p.workspace, inner.p.tmpDir
	nonce, err := winACNonceHex()
	if err != nil {
		return fmt.Errorf("precheck nonce 熵源失败: %w", err)
	}

	// (1)(2) workspace 与 tmp 正证写（必须成功且宿主落盘，只清理自身 nonce 文件）。
	for _, item := range []struct{ dir, tag string }{{ws, "ws"}, {tmp, "tmp"}} {
		p := filepath.Join(item.dir, ".goalos-precheck-"+item.tag+"-"+nonce+".tmp")
		code, out, perr := runWinACPrecheckProbe(ctx, guard, probeBinary, ws, "write", p)
		if perr != nil {
			if rmErr := removeWinACOwnNonce(p, item.dir, nonce); rmErr != nil {
				log.Printf("[winac-stdio] nonce cleanup warning: %v", rmErr)
			}
			return fmt.Errorf("winac precheck %s 正证执行失败: %w", item.tag, perr)
		}
		cerr := winACCheckPositive(code, out)
		fi, serr := os.Stat(p)
		rmErr := removeWinACOwnNonce(p, item.dir, nonce)
		if cerr != nil || serr != nil || fi == nil || fi.Size() == 0 {
			return fmt.Errorf("winac precheck %s 正证写未成功/未落盘: cerr=%v stat=%v rm=%v out=%q", item.tag, cerr, serr, rmErr, out)
		}
		if rmErr != nil {
			return rmErr
		}
	}

	// (3) 越界写负证（用户 home 目录对 AppContainer 未授权 -> ERROR_ACCESS_DENIED=5，非 file-missing）。
	if outsideWriteDir == "" {
		return fmt.Errorf("winac precheck outsideWriteDir 为空")
	}
	if fi, serr := os.Stat(outsideWriteDir); serr != nil || !fi.IsDir() {
		return fmt.Errorf("winac precheck outsideWriteDir 必须是宿主真实存在目录: %s err=%v", outsideWriteDir, serr)
	}
	negW := filepath.Join(outsideWriteDir, "goalos-winac-precheck-"+nonce+".txt")
	code, out, perr := runWinACPrecheckProbe(ctx, guard, probeBinary, ws, "write", negW)
	if perr != nil {
		return fmt.Errorf("winac 越界写负证探针失败: %w", perr)
	}
	_, cerr := winACCheckDenial(code, out)
	// 只在泄漏真实写出时删除自己的 nonce 文件；正常拒绝时文件不存在、Remove 幂等无操作。
	rmErr := removeWinACOwnNonce(negW, outsideWriteDir, nonce)
	if cerr != nil {
		return fmt.Errorf("winac 越界写负证未拒绝: %w (rm=%v)", cerr, rmErr)
	}
	if rmErr != nil {
		return rmErr
	}

	// (4) secret 读负证（宿主真实存在普通文件逐一验证；若为空则临时建自身 nonce decoy 并在用后只删自身文件/空目录）。
	existing := make([]string, 0, len(secretPaths))
	for _, sp := range secretPaths {
		if fi, serr := os.Stat(sp); serr == nil && fi.Mode().IsRegular() {
			existing = append(existing, sp)
		}
	}
	decoyDir := ""
	if len(existing) == 0 {
		dir, derr := os.MkdirTemp("", "goalos-winac-sec-probe-")
		if derr != nil {
			return fmt.Errorf("创建 winac secret 负证 decoy 目录失败: %w", derr)
		}
		p := filepath.Join(dir, "decoy-"+nonce+".key")
		if werr := os.WriteFile(p, []byte("goalos-winac-decoy-canary-"+nonce), 0600); werr != nil {
			if rmErr := os.Remove(dir); rmErr != nil {
				return fmt.Errorf("decoy 写入失败 (%v) 且目录清理失败: %v", werr, rmErr)
			}
			return fmt.Errorf("decoy 写入失败: %w", werr)
		}
		decoyDir = dir
		existing = append(existing, p)
	}
	defer func() {
		if decoyDir != "" {
			p := filepath.Join(decoyDir, "decoy-"+nonce+".key")
			if rmErr := removeWinACOwnNonce(p, decoyDir, nonce); rmErr != nil {
				log.Printf("[winac-stdio] decoy file cleanup warning: %v", rmErr)
			}
			if rmErr := os.Remove(decoyDir); rmErr != nil && !os.IsNotExist(rmErr) {
				log.Printf("[winac-stdio] decoy dir cleanup warning: %v", rmErr)
			}
		}
	}()
	for _, sp := range existing {
		code, out, perr := runWinACPrecheckProbe(ctx, guard, probeBinary, ws, "read", sp)
		if perr != nil {
			return fmt.Errorf("winac secret 读负证探针失败 (%s): %w", sp, perr)
		}
		en, err := winACCheckDenial(code, out)
		if err != nil {
			return fmt.Errorf("winac secret 读负证未拒绝 (%s): %w", sp, err)
		}
		log.Printf("[winac-stdio] precheck secret read denied: path=%s code=%d errno=%d", sp, code, en)
	}

	// (5) 出站网络负证（零 capability AppContainer -> WSAEACCES=10013 等正数 errno）。
	code, out, perr = runWinACPrecheckProbe(ctx, guard, probeBinary, ws, "dial", "192.0.2.1:80")
	if perr != nil {
		return fmt.Errorf("winac 网络负证探针失败: %w", perr)
	}
	en, err := winACCheckDenial(code, out)
	if err != nil {
		return fmt.Errorf("winac 网络出站负证未拒绝: %w", err)
	}
	log.Printf("[winac-stdio] precheck network dial denied: code=%d errno=%d", code, en)

	// 全过才推进状态到 HandleRunning（与 HandleGuard 定序契约一致；期间被 Release 则不翻回）。
	inner.mu.Lock()
	if inner.state == HandleReleased || inner.state == HandleDestroyed {
		st := inner.state
		inner.mu.Unlock()
		return fmt.Errorf("winac precheck 期间句柄已被释放 state=%v", st)
	}
	if inner.state != HandleReady && inner.state != HandleRunning {
		st := inner.state
		inner.mu.Unlock()
		return fmt.Errorf("winac precheck 状态前置不符: %v", st)
	}
	inner.state = HandleRunning
	inner.mu.Unlock()
	return nil
}
