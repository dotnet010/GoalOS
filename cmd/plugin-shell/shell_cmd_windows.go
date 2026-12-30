//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func systemRootDir() string {
	if sr := os.Getenv("SystemRoot"); sr != "" {
		return sr
	}
	return `C:\Windows`
}

func defaultShellPath() string {
	return filepath.Join(systemRootDir(), "System32") + ";" + systemRootDir()
}

func appendPlatformShellEnv(env []string, workspace, tmpDir string) []string {
	sr := systemRootDir()
	comspec := filepath.Join(sr, "System32", "cmd.exe")
	return append(env,
		"SystemRoot="+sr,
		"windir="+sr,
		"COMSPEC="+comspec,
		"PATHEXT=.COM;.EXE;.BAT;.CMD;.VBS;.VBE;.JS;.JSE;.WSF;.WSH;.MSC",
		"USERPROFILE="+workspace,
		"APPDATA="+tmpDir,
		"LOCALAPPDATA="+tmpDir,
	)
}

func appendPlatformWorkerEnv(env []string) []string {
	sr := systemRootDir()
	return append(env,
		"SystemRoot="+sr,
		"windir="+sr,
		"COMSPEC="+filepath.Join(sr, "System32", "cmd.exe"),
		"PATHEXT=.COM;.EXE;.BAT;.CMD;.VBS;.VBE;.JS;.JSE;.WSF;.WSH;.MSC",
	)
}

// buildShellCommand Windows 固定使用 cmd.exe /D /S /C（/D 禁用 AutoRun，headless CREATE_NO_WINDOW）。
// SysProcAttr.CmdLine 精确承载原始命令字符串（绕过 Go 对 cmd.exe 不适用的反斜杠引号转义）。
func buildShellCommand(command string) *exec.Cmd {
	comspec := filepath.Join(systemRootDir(), "System32", "cmd.exe")
	cmd := exec.Command(comspec)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `"` + comspec + `" /D /S /C "` + command + `"`,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED,
	}
	return cmd
}

// shellTreeGuard Windows 每命令独立 Job Object（KILL_ON_JOB_CLOSE 级联绞杀全部子孙 cmd/powershell 等进程）。
type shellTreeGuard struct {
	job       windows.Handle
	rootInJob bool
	closed    bool
	closeErr  error
}

func (g *shellTreeGuard) setup(cmd *exec.Cmd) error {
	if cmd == nil {
		return fmt.Errorf("nil shell cmd")
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("CreateJobObject: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, 9, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("SetInformationJobObject KILL_ON_JOB_CLOSE: %w", err)
	}
	g.job = job
	return nil
}

func (g *shellTreeGuard) afterStart(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return fmt.Errorf("shell process not started")
	}
	hProc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return fmt.Errorf("OpenProcess for job assign: %w", err)
	}
	defer windows.CloseHandle(hProc)
	if err := windows.AssignProcessToJobObject(g.job, hProc); err != nil {
		return fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	g.rootInJob = true
	// buildShellCommand 以 CREATE_SUSPENDED 创建根 cmd；先入 Job，再恢复其初始线程，消除先运行/先退出的竞态。
	if err := resumeSuspendedShellProcess(uint32(cmd.Process.Pid)); err != nil {
		return fmt.Errorf("ResumeThread after job assign: %w", err)
	}
	return nil
}

func resumeSuspendedShellProcess(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := false
	for err := windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, openErr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if openErr != nil {
			return fmt.Errorf("OpenThread(%d): %w", entry.ThreadID, openErr)
		}
		previous, resumeErr := windows.ResumeThread(thread)
		closeErr := windows.CloseHandle(thread)
		if resumeErr != nil {
			return fmt.Errorf("ResumeThread(%d): %w", entry.ThreadID, resumeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("CloseHandle(thread %d): %w", entry.ThreadID, closeErr)
		}
		if previous != 1 {
			return fmt.Errorf("ResumeThread(%d) previous suspend count=%d, want exactly 1", entry.ThreadID, previous)
		}
		resumed = true
	}
	if !resumed {
		return fmt.Errorf("no initial thread found for suspended pid=%d", pid)
	}
	return nil
}

func (g *shellTreeGuard) kill(cmd *exec.Cmd) error {
	var errs []error
	if g.job == 0 {
		errs = append(errs, fmt.Errorf("shell Job Object is unavailable"))
	} else if err := windows.TerminateJobObject(g.job, 1); err != nil {
		errs = append(errs, fmt.Errorf("TerminateJobObject: %w", err))
	}
	// TerminateJobObject 已级联终止已入 Job 的根进程；不要再按根句柄 Kill。
	// 根可能已被 Job 终止而尚未 Wait，此时 TerminateProcess 会返回 ERROR_ACCESS_DENIED。
	// 但若 OpenProcess/AssignProcessToJobObject 在入 Job 前失败，空 Job 成功终止并不能
	// 杀死 CREATE_SUSPENDED 根；Job 终止失败时也必须回退杀根。
	if (!g.rootInJob || len(errs) > 0) && cmd != nil && cmd.Process != nil {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			errs = append(errs, fmt.Errorf("kill root: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (g *shellTreeGuard) reap(cmd *exec.Cmd) (rootErr, cleanupErr error) {
	return cmd.Wait(), nil
}

func (g *shellTreeGuard) close() error {
	if g.closed {
		return g.closeErr
	}
	g.closed = true
	if g.job != 0 {
		// 关闭句柄触发 KILL_ON_JOB_CLOSE；Windows 句柄不存在数值 PGID 回收复用问题。
		if err := windows.CloseHandle(g.job); err != nil {
			g.closeErr = fmt.Errorf("CloseHandle job: %w", err)
		}
		g.job = 0
	}
	return g.closeErr
}
