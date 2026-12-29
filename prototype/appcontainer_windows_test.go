//go:build prototype && windows

// appcontainer_windows_test.go——AppContainer 第一性 spike（2026-08-30，PM 指令：
// 直面问题非逃避——agentbox Tier1 无网络/读禁闭机制实证后，验证 Windows 非管理员态
// 真边界原语可行性）。
//
// 第一性断言（全部实机验证，非文档声称）：
//
//	(1)网络禁闭：零 named capability 的 AppContainer 进程出站连接=WSAEACCES 即时拒绝
//	  （内核 WFP 强制——与"路由不可达超时"可分辨，反虚假绿）；
//	(2)敏感读禁闭：AppContainer 进程读测试自建保护文件=ERROR_ACCESS_DENIED(5)
//	  （文件 DACL 仅授予当前用户与 SYSTEM；A2 再精确授予 package SID 读权限）；
//	(3)fs 写禁闭：AppContainer 进程写 C:\Windows=Access is denied；
//	(4)边界内执行：cmd /c echo 真实执行+输出回传（非 execvp 级假象）；
//	(5)边界内合法读：读 System32 内文件成功（ALL APPLICATION PACKAGES 默认授予面）。
//
// 非管理员可行性（第一性关键）：CreateAppContainerProfile/进程属性化不需管理员——
// 与 agentbox Tier2（沙箱用户+防火墙=管理员）路线本质区别。
package prototype

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	procThreadAttributeSecurityCapabilities = 0x00020009 // ProcThreadAttributeValue(9,FALSE,TRUE,FALSE)
	extendedStartupinfoPresent              = 0x00080000
	startfUseStdHandles                     = 0x00000100
)

// securityCapabilities SECURITY_CAPABILITIES（winnt.h——amd64 布局 24B）。
type securityCapabilities struct {
	appContainerSid *windows.SID
	capabilities    uintptr // *sidAndAttributes——零 capability=无网络
	capabilityCount uint32
	reserved        uint32
}

var (
	userenv = windows.NewLazySystemDLL("userenv.dll")
	kern32  = windows.NewLazySystemDLL("kernel32.dll")

	procCreateAppContainerProfile = userenv.NewProc("CreateAppContainerProfile")
	procDeleteAppContainerProfile = userenv.NewProc("DeleteAppContainerProfile")
	procFlushFileBuffers          = kern32.NewProc("FlushFileBuffers")
)

// createAppContainer 创建 profile（幂等：已存在=HRESULT 0x800700B7 视为成功）+返回 SID。
func createAppContainer(t *testing.T, name string) *windows.SID {
	t.Helper()
	namePtr, _ := windows.UTF16PtrFromString(name)
	var sid *windows.SID
	r, _, _ := procCreateAppContainerProfile.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(namePtr)), // displayName
		uintptr(unsafe.Pointer(namePtr)), // description
		0, 0,                             // 零 named capability=无网络能力（第一性断言(1)的载体）
		uintptr(unsafe.Pointer(&sid)),
	)
	// 0x800700B7=ERROR_ALREADY_EXISTS（幂等重入）；此时 SID 未出参=derive 获取
	if r == 0x800700B7 {
		r = 0
		var err error
		sid, err = deriveAppContainerSid(name)
		if err != nil {
			t.Fatalf("DeriveAppContainerSidFromAppContainerName: %v", err)
		}
	}
	if int32(r) != 0 {
		t.Fatalf("CreateAppContainerProfile HRESULT=0x%08x", uint32(r))
	}
	return sid
}

func deriveAppContainerSid(name string) (*windows.SID, error) {
	proc := kern32.NewProc("DeriveAppContainerSidFromAppContainerName")
	namePtr, _ := windows.UTF16PtrFromString(name)
	var sid *windows.SID
	r, _, _ := proc.Call(uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&sid)))
	if int32(r) != 0 {
		return nil, syscall.Errno(r)
	}
	return sid, nil
}

func deleteAppContainer(name string) {
	namePtr, _ := windows.UTF16PtrFromString(name)
	procDeleteAppContainerProfile.Call(uintptr(unsafe.Pointer(namePtr)))
}

// runInAppContainer 以 AppContainer token 启动命令，stdout+stderr 合并捕获，返回退出码与输出。
func runInAppContainer(t *testing.T, sid *windows.SID, cmdline string, timeout time.Duration) (int, string) {
	t.Helper()

	// stdout/stderr 捕获=临时文件重定向（继承句柄——避免匿名管道在 AppContainer 下的边角）
	outFile := filepath.Join(t.TempDir(), "out.txt")
	outPathPtr, _ := windows.UTF16PtrFromString(outFile)
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
	hOut, err := windows.CreateFile(outPathPtr, windows.GENERIC_WRITE, windows.FILE_SHARE_READ, sa, windows.CREATE_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile 捕获文件: %v", err)
	}
	defer windows.CloseHandle(hOut)

	secCaps := securityCapabilities{appContainerSid: sid}
	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		t.Fatalf("NewProcThreadAttributeList: %v", err)
	}
	defer attrList.Delete()
	if err := attrList.Update(
		procThreadAttributeSecurityCapabilities,
		unsafe.Pointer(&secCaps), unsafe.Sizeof(secCaps),
	); err != nil {
		t.Fatalf("UpdateProcThreadAttribute SECURITY_CAPABILITIES: %v", err)
	}

	var siex windows.StartupInfoEx
	siex.Cb = uint32(unsafe.Sizeof(siex))
	siex.Flags = startfUseStdHandles
	siex.StdOutput = hOut
	siex.StdErr = hOut
	siex.ProcThreadAttributeList = attrList.List()

	cmdPtr, _ := windows.UTF16PtrFromString(cmdline)
	var pi windows.ProcessInformation
	err = windows.CreateProcess(
		nil, cmdPtr, nil, nil, true,
		windows.CREATE_SUSPENDED|extendedStartupinfoPresent|windows.CREATE_UNICODE_ENVIRONMENT,
		nil, nil, &siex.StartupInfo, &pi,
	)
	if err != nil {
		t.Fatalf("CreateProcess(AppContainer): %v", err)
	}
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}
	wait, err := windows.WaitForSingleObject(pi.Process, uint32(timeout.Milliseconds()))
	if err != nil || wait == uint32(windows.WAIT_TIMEOUT) {
		_ = windows.TerminateProcess(pi.Process, 1)
		t.Fatalf("进程等待失败/超时: wait=%d err=%v", wait, err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(pi.Process, &code); err != nil {
		t.Fatalf("GetExitCodeProcess: %v", err)
	}
	// 冲刷句柄后读回（CreateFile 写句柄仍在——CloseHandle 由 defer 收尾前先 FlushFileBuffers）
	kern32.NewProc("FlushFileBuffers").Call(uintptr(hOut))
	data, _ := os.ReadFile(outFile)
	return int(code), string(data)
}

// evidenceDenied OS 拒绝证据（本地化鲁棒——英文 MUI/中文 MUI UTF-8/GBK 三形态）。
func evidenceDenied(out string) bool {
	if strings.Contains(out, "Access is denied") || strings.Contains(out, "拒绝") {
		return true
	}
	// GBK「拒绝」原始字节（cmd 中文 MUI 未 chcp 时）
	return strings.Contains(out, "\xbe\xdc\xbe\xf8")
}

var sensitiveReadFixtureContent = []byte("goalos-sensitive-read-fixture-v1\n")

// currentUserSIDString 只保留宿主测试账户的清理/回读权限，不继承环境文件 DACL。
func currentUserSIDString(t *testing.T) string {
	t.Helper()
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	sid := user.User.Sid.String()
	if sid == "" {
		t.Fatal("current user SID is empty")
	}
	return sid
}

// applyProtectedFileDACL 用显式保护 DACL 固定 A1/A2 状态；当前用户始终保留
// 完全权限以便宿主回读和 TempDir 清理，package SID 只在 A2 获得文件读权限。
func applyProtectedFileDACL(t *testing.T, path string, packageSID *windows.SID) {
	t.Helper()
	sddl := "D:P(A;;FA;;;" + currentUserSIDString(t) + ")(A;;FA;;;SY)"
	if packageSID != nil {
		sid := packageSID.String()
		if sid == "" {
			t.Fatal("AppContainer package SID is empty")
		}
		sddl += "(A;;FR;;;" + sid + ")"
	}
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString: %v", err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatalf("Security descriptor DACL: %v", err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		t.Fatalf("SetNamedSecurityInfo protected fixture: %v", err)
	}
	runtime.KeepAlive(descriptor)
}

func assertSensitiveReadHostContent(t *testing.T, path string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("host read sensitive fixture: %v", err)
	}
	if !bytes.Equal(content, sensitiveReadFixtureContent) {
		t.Fatalf("host sensitive fixture content changed: got %q", content)
	}
}

// newAppContainerSensitiveReadFixture 返回测试自有的真实文件；不依赖宿主
// 是否存在任何个人配置，也不写入用户敏感目录。
func newAppContainerSensitiveReadFixture(t *testing.T) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "goalos-sensitive-read.fixture")
	if err := os.WriteFile(target, sensitiveReadFixtureContent, 0o600); err != nil {
		t.Fatalf("write sensitive fixture: %v", err)
	}
	applyProtectedFileDACL(t, target, nil)
	assertSensitiveReadHostContent(t, target)
	return target
}

// probeErrno 只接受整行数字协议，避免 PROBE-ERRNO=50 被误判为 errno 5。
func probeErrno(out string) (int, bool) {
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "PROBE-ERRNO=")
		if !ok {
			continue
		}
		errno, err := strconv.Atoi(value)
		if err != nil {
			return 0, false
		}
		return errno, true
	}
	return 0, false
}

func runReadErrnoProbe(t *testing.T, sid *windows.SID, target string) (code int, errno int, ok bool, out string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	code, out = runInAppContainer(t, sid, `"`+self+`" __goalos-probe read "`+target+`"`, 30*time.Second)
	errno, ok = probeErrno(out)
	return code, errno, ok, out
}

// TestAppContainer_FirstPrinciples 第一性五断言实机验证（spike 出数性质——R-1478-3）。
func TestAppContainer_FirstPrinciples(t *testing.T) {
	const profile = "GoalOS-Spike-AC"
	deleteAppContainer(profile) // 幂等清理前次残留
	sid := createAppContainer(t, profile)
	defer deleteAppContainer(profile)

	cmd := `C:\Windows\System32\cmd.exe`

	// (4)边界内执行（先证非 execvp 假象——进程真实启动+输出回传）
	code, out := runInAppContainer(t, sid, cmd+` /c echo spike-ok`, 30*time.Second)
	if code != 0 || !strings.Contains(out, "spike-ok") {
		t.Fatalf("(4)边界内执行失败（exit=%d）——AppContainer 启动面未成立: %q", code, out)
	}
	t.Logf("(4)边界内执行=成功输出 %q", strings.TrimSpace(out))

	// (3)fs 写禁闭：写 C:\Windows 必拒
	// chcp 65001：本机中文 MUI 下 cmd 错误文本=GBK「被拒绝访问」——统一 UTF-8 再断言
	code, out = runInAppContainer(t, sid, cmd+` /c chcp 65001 >nul & echo x > C:\Windows\goalos-ac-probe.txt`, 30*time.Second)
	if code == 0 {
		t.Fatalf("(3)CRITICAL：写 C:\\Windows 成功——AppContainer 写禁闭失效: %q", out)
	}
	if !evidenceDenied(out) {
		t.Fatalf("(3)写拒绝非 OS 证据形态（应含 Access is denied/拒绝）: %q", out)
	}
	t.Logf("(3)写 C:\\Windows=拒绝（%q）", strings.TrimSpace(out))

	// (2)敏感读禁闭：A1 未授予必须精确返回 ERROR_ACCESS_DENIED；
	// A2 仅授予当前 package SID 的文件读权限后必须成功，证明反例非文件缺失/启动失败。
	sensitiveTarget := newAppContainerSensitiveReadFixture(t)
	{
		code, errno, ok, out := runReadErrnoProbe(t, sid, sensitiveTarget)
		if code == 0 {
			t.Fatalf("(2)CRITICAL：A1 未授予敏感文件读取成功——AppContainer 读禁闭失效: %q", out)
		}
		if !ok || errno != int(windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("(2)A1 拒绝证据错误：errno=%d parsed=%t want=%d out=%q", errno, ok, windows.ERROR_ACCESS_DENIED, out)
		}
		t.Logf("(2)A1 未授予敏感文件=ERROR_ACCESS_DENIED(%d)", errno)
	}
	applyProtectedFileDACL(t, sensitiveTarget, sid)
	assertSensitiveReadHostContent(t, sensitiveTarget)
	{
		code, errno, ok, out := runReadErrnoProbe(t, sid, sensitiveTarget)
		if code != 0 || !ok || errno != 0 {
			t.Fatalf("(2)A2 授予 package SID 后读取失败：exit=%d errno=%d parsed=%t out=%q", code, errno, ok, out)
		}
		t.Log("(2)A2 package SID 授予后敏感文件读取=成功")
	}

	// (1)网络禁闭：纯 Go dial 自 re-exec，精确区分 WSAEACCES 与超时/无路由。
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	{
		code, out := runInAppContainer(t, sid, `"`+self+`" __goalos-probe dial 192.0.2.1:80`, 30*time.Second)
		errno, ok := probeErrno(out)
		if code == 0 || ok && errno == 0 {
			t.Fatalf("(1)CRITICAL：出站连接成功——AppContainer 网络禁闭失效: %q", out)
		}
		if !ok || errno != int(windows.WSAEACCES) {
			t.Fatalf("(1)网络拒绝不是 WSAEACCES：exit=%d errno=%d parsed=%t out=%q", code, errno, ok, out)
		}
		t.Logf("(1)出站 192.0.2.1:80=WSAEACCES(%d)", errno)
	}

	// (5)边界内合法读：System32 文件可读（默认授予面——边界不是"全锁死"）
	code, out = runInAppContainer(t, sid, cmd+` /c type C:\Windows\System32\drivers\etc\hosts`, 30*time.Second)
	if code != 0 {
		t.Fatalf("(5)边界内合法读失败（应可读系统目录）: %q", out)
	}
	t.Logf("(5)边界内读 System32=成功（%d 字节）", len(out))

	// 对照组：同一原生探针在 AppContainer 外运行，记录真实 errno 而不发起外部服务请求。
	extOut, extErr := exec.Command(self, "__goalos-probe", "dial", "192.0.2.1:80").CombinedOutput()
	hostErrno, hostOK := probeErrno(string(extOut))
	if !hostOK {
		t.Fatalf("容器外网络对照缺少数字 errno：err=%v out=%q", extErr, extOut)
	}
	t.Logf("对照组（容器外）出站 PROBE-ERRNO=%d err=%v", hostErrno, extErr)
}
