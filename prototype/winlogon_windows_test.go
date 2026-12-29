//go:build windows && prototype

// winlogon_windows_test.go——S-266-04 spike：CreateProcessWithLogonW 零特权性实机补证与专项特征化
// （会议 #262 复审(3)遗留——账户路线三税之一的「CreateProcessWithLogonW 需管理员」存疑税目）。
//
// Test Pyramid 分层（登记于 scripts/test_pyramid_registry.yaml）：
//
//	两者均为 layer=integration（金字塔第3层 集成）、lane=specialized（专项环境车道——建/删本地账户+跨账户登录）。
//	- TestWinLogonZeroPrivilege：原「零特权嵌套自登录」严格假设检验（C 相 NESTED_OK=1 硬断言——127 必红，
//	  绝不把 127 写成成功）。默认由 GOALOS_S266_SPIKE=1 门禁关闭；例行 CI 排除。
//	- TestWinLogonS266Characterization：专项特征化——保留 A（管理员基线）与 B（ELEVATED=0）硬断言不变，
//	  将 C 相数字 errno 分类为 available（本上下文嵌套可用）或 unavailable errno=127（本上下文已知不可用，
//	  显式标记零特权假设在本上下文被推翻），未知/混合 errno 或标记矛盾一律 fail-closed。
//	  默认由 GOALOS_S266_CHARACTERIZATION=1 门禁关闭；CI 中只由 windows-daily.yml 的 s266-characterization job（手动 dispatch）开启。
//
// 纪律：setup（建/删临时受限账户）允许 net.exe（非断言路径）；断言路径=纯 Win32 syscall
// （advapi32 LazyDLL 直调）；数字 errno 证据（不随系统显示语言变化）。敏感行为路由纪律：默认在专用测试机或
// 托管临时 runner 窗口运行，不在开发机默认触发。
package prototype

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/goalos/goalos/internal/runtime/probe"
	"github.com/goalos/goalos/internal/test_pyramid"
	"golang.org/x/sys/windows"
)

var procCreateProcessWithLogonW = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateProcessWithLogonW")

// cWDPublicPath 子进程 CWD（C:\Users\Public——跨账户可读可写；继承父 CWD=新账户
// 私有 home 不可读=子进程静默死，F6 同族教训）。
const cWDPublicPath = `C:\Users\Public`

// createProcessWithLogon 纯 syscall 调用（11 参——advapi32）。返回 (数字 errno, error)：
// 成功（r1!=0）返回 (0, nil)；r1==0 返回 Win32 数字错误码（probe.ErrnoFromError 解 syscall.Errno，非 errno 时 -1）——
// 不依赖本地化错误文本判定结果。
// logonFlags: 0=默认（LOGON32_LOGON_INTERACTIVE，不载 profile）；1=LOGON_WITH_PROFILE（载 profile 蜂巢）。
func createProcessWithLogon(user, domain, password, cmdline string, logonFlags uint32, cwd string, extraEnv []string) (int, error) {
	u, _ := windows.UTF16PtrFromString(user)
	d, _ := windows.UTF16PtrFromString(domain)
	p, _ := windows.UTF16PtrFromString(password)
	c, _ := windows.UTF16PtrFromString(cmdline)
	w, _ := windows.UTF16PtrFromString(cwd)
	var envPtr *uint16
	if extraEnv != nil {
		// 显式环境块（UTF16 双 NUL 终止——os.Environ+追加项）
		all := append(os.Environ(), extraEnv...)
		var u16 []uint16
		for _, e := range all {
			u16 = append(u16, utf16.Encode([]rune(e))...)
			u16 = append(u16, 0)
		}
		u16 = append(u16, 0)
		envPtr = &u16[0]
	}
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	r1, _, callErr := procCreateProcessWithLogonW.Call(
		uintptr(unsafe.Pointer(u)), uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(p)),
		uintptr(logonFlags),
		0, // lpApplicationName=NULL——走 cmdline 解析
		uintptr(unsafe.Pointer(c)),
		windows.CREATE_UNICODE_ENVIRONMENT|0x08000000, // CREATE_NO_WINDOW
		uintptr(unsafe.Pointer(envPtr)), uintptr(unsafe.Pointer(w)),
		uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&pi)))
	if r1 == 0 {
		if callErr == nil {
			return -1, fmt.Errorf("CreateProcessWithLogonW returned r1=0 with nil lastErr (errno unknown)")
		}
		return probe.ErrnoFromError(callErr), callErr
	}
	// 诊断面：等子进程退出+取退出码（S-266-04 排障——创建成功≠运行成功；B 相另以落盘证据实锤子进程真实执行）
	windows.WaitForSingleObject(pi.Process, 8000)
	var exitCode uint32
	_ = windows.GetExitCodeProcess(pi.Process, &exitCode)
	fmt.Printf("[winlogon-dbg] child exit=0x%08X\n", exitCode)
	windows.CloseHandle(pi.Process)
	windows.CloseHandle(pi.Thread)
	return 0, nil
}

// runWinLogonPhasesABAndCollect 执行共享的 setup + A（管理员基线硬断言）+ A2（对照日志）+
// B（子进程 TokenElevation=0 硬断言）+ 子进程嵌套数字 errno 采集。任何 A/B 失败立即 t.Fatalf。
func runWinLogonPhasesABAndCollect(t *testing.T) test_pyramid.ChildEvidence {
	t.Helper()
	user := fmt.Sprintf("glsp-%d", time.Now().UnixNano()%100000000)
	password := fmt.Sprintf("Gl!%08x", time.Now().UnixNano()%0xFFFFFFFF) // 复杂度+≤14 字符（Home 密码策略实证：>14 拒绝）
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// 映像面：新账户 token 打开 image——私有 home 不可读=Access denied（实机实锤）。复制到 Public 再作为子进程目标。
	publicSelf := `C:\Users\Public\` + fmt.Sprintf("s266_%d.exe", time.Now().UnixNano()%100000000)
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(publicSelf, data, 0755); err != nil {
		t.Fatalf("映像复制到 Public 失败: %v", err)
	}
	defer os.Remove(publicSelf)
	self = publicSelf

	// setup：建临时受限账户（net.exe=setup 面非断言面）+defer 清理
	if out, err := exec.Command("net", "user", user, password, "/add").CombinedOutput(); err != nil {
		t.Fatalf("建账户失败: %v out=%s", err, out)
	}
	defer exec.Command("net", "user", user, "/delete").Run()
	t.Logf("临时受限账户=%s（USER_PRIV_USER——非管理员）", user)

	// A：管理员态 caller 基线（硬断言——创建必须成功且数字 errno=0）
	childCmd := fmt.Sprintf(`"%s" --child-mode`, self)
	aErrno, err := createProcessWithLogon(user, ".", password, childCmd, 1, cWDPublicPath, nil)
	if err != nil || aErrno != 0 {
		t.Fatalf("A 相：管理员态 CreateProcessWithLogonW 失败: errno=%d err=%v", aErrno, err)
	}
	t.Log("A 相绿：管理员态调用成功（基线）")
	fmt.Println("S266_A_ADMIN=PASS")

	// A2 最小子进程对照：cmd.exe 落盘标记——分离「logon 机制」vs「Go 二进制」变量
	cmdMark := `C:\Users\Public\s266_cmd_` + user + ".mark"
	defer os.Remove(cmdMark)
	if _, err := createProcessWithLogon(user, ".", password,
		`C:\Windows\System32\cmd.exe /c echo ok> "`+cmdMark+`"`, 1, cWDPublicPath, nil); err != nil {
		t.Fatalf("A2 相：cmd.exe 最小子进程创建失败: %v", err)
	}
	cmdOK := false
	for i := 0; i < 20; i++ {
		if _, err := os.Stat(cmdMark); err == nil {
			cmdOK = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Logf("A2 相：cmd.exe 子进程落盘=%v（false=logon 上下文面坏/非 Go 二进制因素）", cmdOK)

	// B+C：子进程（受限 token）内自证非管理员+嵌套再登录，证据原子落盘后由父读取。
	marker := `C:\Users\Public\s266_` + user + ".mark" // Public=跨账户可写（子进程是另一账户）
	defer os.Remove(marker)
	defer os.Remove(marker + ".tmp")
	if err := os.Setenv("GLSP_USER", user); err != nil {
		t.Fatalf("设置 GLSP_USER 失败: %v", err)
	}
	if err := os.Setenv("GLSP_PWD", password); err != nil {
		t.Fatalf("设置 GLSP_PWD 失败: %v", err)
	}
	defer os.Unsetenv("GLSP_USER")
	defer os.Unsetenv("GLSP_PWD")
	childCmd2 := fmt.Sprintf(`"%s" --child-mode "%s"`, self, marker)
	bErrno, err := createProcessWithLogon(user, ".", password, childCmd2, 1, cWDPublicPath, []string{"GLSP_USER=" + user, "GLSP_PWD=" + password})
	if err != nil || bErrno != 0 {
		t.Fatalf("B 相：创建证据子进程失败: errno=%d err=%v", bErrno, err)
	}
	deadline := time.Now().Add(30 * time.Second) // 原 30s 等待上限不变
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil {
			t.Logf("子进程证据:\n%s", data)
			ev, perr := test_pyramid.ParseChildEvidence(string(data))
			if perr != nil {
				t.Fatalf("子进程证据格式非法（fail-closed）: %v", perr)
			}
			// B 硬断言：子进程 token TokenElevation 必须显式等于 0（缺失/查询失败/=1 全部硬失败）
			if ev.Elevated != "0" {
				t.Fatalf("B 相红：子进程 token 非非管理员或 TokenElevation 取证失败: ELEVATED=%q ELEVATED_QUERY_ERR=%q——嵌套裁决上下文无效",
					ev.Elevated, ev.ElevatedQueryErr)
			}
			t.Log("B 相绿：子进程非管理员实锤（ELEVATED=0）")
			fmt.Println("S266_B_ELEVATED=0")
			fmt.Printf("S266_NESTED_OK=%s\n", ev.NestedOK)
			fmt.Printf("S266_FLAGS1_ERRNO=%s\n", ev.Flags1Errno)
			fmt.Printf("S266_FLAGS0_ERRNO=%s\n", ev.Flags0Errno)
			return ev
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatal("子进程证据文件 30s 未出现")
	return test_pyramid.ChildEvidence{}
}

// TestWinLogonZeroPrivilege S-266-04 原「零特权」严格假设检验（管理员态运行——setup 建账户需要）。
// lane=specialized（例行车道排除）。保留严格 C 相断言：非管理员嵌套 CreateProcessWithLogonW 必须成功；
// errno=127 或其他失败一律红（绝不把 127 改写成 PASS）。历史闭环存证见
// scripts/red-evidence/2026-09-07-s266-04-winlogon-adjudication.txt；本测试保留为显式严格假设复核通道。
func TestWinLogonZeroPrivilege(t *testing.T) {
	if os.Getenv("GOALOS_S266_SPIKE") != "1" {
		t.Skip("环境门禁：GOALOS_S266_SPIKE=1 管理员专项复核窗口（lane=specialized，例行 CI 排除）")
	}
	ev := runWinLogonPhasesABAndCollect(t)
	class, err := test_pyramid.ClassifyS266Nested(ev.Flags1Errno, ev.Flags0Errno)
	if err != nil {
		t.Fatalf("C 相结果未分类（未知 errno 或标记自相矛盾，fail-closed）: %v", err)
	}
	if ev.NestedOK != "1" || class.Outcome != test_pyramid.S266OutcomeAvailable {
		t.Fatalf("C 相红：非管理员子进程嵌套 CreateProcessWithLogonW 失败（NESTED_OK=%s flags1_errno=%s flags0_errno=%s errno=%d）——「需管理员」税目成立，原零特权假设不成立",
			ev.NestedOK, ev.Flags1Errno, ev.Flags0Errno, class.Errno)
	}
	t.Log("B 相绿：子进程非管理员实锤；C 相绿：嵌套自登录成功——零特权性在本上下文实锤（严格原假设成立）")
	fmt.Println("S266_HYPOTHESIS_ZERO_PRIVILEGE=" + test_pyramid.S266HypothesisSupported)
}

// TestWinLogonS266Characterization S-266 专项特征化（lane=specialized，例行 CI 排除）。
// 硬断言 A（管理员基线）与 B（ELEVATED=0）与严格测试同源同断言；C 相按数字 errno 诚实分类：
//   - available：本上下文非管理员嵌套自登录可用（HYPOTHESIS=SUPPORTED_IN_THIS_CONTEXT）；
//   - unavailable + S266_ERRNO=127：两形态均 127，本上下文已知不可用（HYPOTHESIS=REFUTED_IN_THIS_CONTEXT）——
//     测试作为「特征化完成」PASS，但绝不声称零特权能力成立；
//   - 未知/混合 errno 或标记不一致：t.Fatalf（测试与 CI 均红）。
func TestWinLogonS266Characterization(t *testing.T) {
	if os.Getenv("GOALOS_S266_CHARACTERIZATION") != "1" {
		t.Skip("环境门禁：GOALOS_S266_CHARACTERIZATION=1 专项特征化窗口（lane=specialized，CI 中只由 windows-daily s266-characterization job 开启）")
	}
	ev := runWinLogonPhasesABAndCollect(t)
	class, err := test_pyramid.ClassifyS266Nested(ev.Flags1Errno, ev.Flags0Errno)
	if err != nil {
		t.Fatalf("S-266 未知/未分类嵌套结果（fail-closed——既不是可确认可用也不是已知 127）: %v", err)
	}
	switch class.Outcome {
	case test_pyramid.S266OutcomeAvailable:
		fmt.Println("S266_OUTCOME=" + test_pyramid.S266OutcomeAvailable)
		fmt.Println("S266_HYPOTHESIS_ZERO_PRIVILEGE=" + class.Hypothesis)
		t.Logf("S-266 特征化分类=available（%s）——本上下文嵌套能力可用", class.Reason)
	case test_pyramid.S266OutcomeUnavailable:
		if class.Errno != test_pyramid.ErrnoProcNotFound {
			t.Fatalf("内部一致性错误：unavailable 分类 errno=%d 非 127", class.Errno)
		}
		fmt.Println("S266_OUTCOME=" + test_pyramid.S266OutcomeUnavailable)
		fmt.Printf("S266_ERRNO=%d\n", class.Errno)
		fmt.Println("S266_HYPOTHESIS_ZERO_PRIVILEGE=" + class.Hypothesis)
		t.Logf("S-266 特征化分类=unavailable errno=127（%s）——A/B 硬断言已绿；127 为已知不可用证据，绝非零特权成功", class.Reason)
	default:
		t.Fatalf("未知分类 outcome=%q（fail-closed）", class.Outcome)
	}
}

// TestMain 拦截子进程模式（re-exec 自身——零外部二进制依赖，R-1666 同构）。
func TestMain(m *testing.M) {
	if len(os.Args) >= 2 && os.Args[1] == "__goalos-probe" {
		os.Exit(probe.Main(os.Args[2:]))
	}
	if len(os.Args) >= 2 && os.Args[1] == "--child-mode" {
		childMain()
		return // childMain 不返回
	}
	if len(os.Args) >= 2 && os.Args[1] == "--grandchild-mode" {
		os.Exit(0) // 孙进程=存在即证据（C 相 spawn 成功即可，无需产出）
	}
	// --nest-probe <user> <pwd> <marker>：任务计划程序实验载体——批处理登录会话
	// （非嵌套的非管理员上下文）直调嵌套 CreateProcessWithLogonW，结果落盘。
	if len(os.Args) >= 5 && os.Args[1] == "--nest-probe" {
		self, errSelf := os.Executable()
		if errSelf != nil {
			_ = os.WriteFile(os.Args[4], []byte("NEST_PROBE_OK=0 err=self_executable_failed"), 0600)
			os.Exit(1)
		}
		errno, err := createProcessWithLogon(os.Args[2], ".", os.Args[3],
			fmt.Sprintf(`"%s" --grandchild-mode`, self), 1, cWDPublicPath, nil)
		result := "NEST_PROBE_OK=1"
		if err != nil || errno != 0 {
			result = fmt.Sprintf("NEST_PROBE_OK=0 err=%v errno=%d", err, errno)
		}
		_ = os.WriteFile(os.Args[4], []byte(result), 0600)
		os.Exit(0)
	}
	if err := preparePrototypeBinaries(); err != nil {
		cleanupPrototypeBinaries()
		fmt.Fprintf(os.Stderr, "prepare prototype binaries: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanupPrototypeBinaries()
	cleanupDynamicBinary()
	os.Exit(code)
}

// childMain 受限子进程证据面：写出严格 KEY=VALUE 数字证据（临时文件 + rename 原子替换，防父侧读到半写文件）：
// (1) TokenElevation 自证非管理员（ELEVATED=0；查询失败写 ELEVATED_QUERY_ERR，B 硬断言仍必红）；
// (2) 嵌套再调 flags=1，失败则 fallback flags=0，记录两形态数字 errno 与 NESTED_OK。
func childMain() {
	var lines []string
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err == nil {
		var elevation uint32
		var retLen uint32
		if err := windows.GetTokenInformation(token, windows.TokenElevation,
			(*byte)(unsafe.Pointer(&elevation)), 4, &retLen); err == nil {
			lines = append(lines, fmt.Sprintf("ELEVATED=%d", elevation))
		} else {
			lines = append(lines, fmt.Sprintf("ELEVATED_QUERY_ERR=%d", probe.ErrnoFromError(err)))
		}
		token.Close()
	} else {
		lines = append(lines, fmt.Sprintf("ELEVATED_QUERY_ERR=%d", probe.ErrnoFromError(err)))
	}

	self, errSelf := os.Executable()
	if errSelf != nil {
		lines = append(lines, "NESTED_OK=0", "NESTED_FLAGS1_ERRNO=NONE", "NESTED_FLAGS0_ERRNO=NA")
	} else {
		nestedCmd := fmt.Sprintf(`"%s" --grandchild-mode`, self)
		nestedUser := os.Getenv("GLSP_USER")
		nestedPwd := os.Getenv("GLSP_PWD")
		if nestedUser == "" || nestedPwd == "" {
			lines = append(lines, "NESTED_OK=0", "NESTED_FLAGS1_ERRNO=NONE", "NESTED_FLAGS0_ERRNO=NA")
		} else {
			errno1, err1 := createProcessWithLogon(nestedUser, ".", nestedPwd, nestedCmd, 1, cWDPublicPath, nil)
			if err1 == nil && errno1 == 0 {
				lines = append(lines, "NESTED_OK=1", "NESTED_FLAGS1_ERRNO=0", "NESTED_FLAGS0_ERRNO=NA")
			} else {
				lines = append(lines, fmt.Sprintf("NESTED_FLAGS1_ERRNO=%d", errno1))
				// 变体：不载 profile 蜂巢（嵌套场景同账户蜂巢可能已被本进程占用——排除蜂巢冲突变量）
				errno0, err0 := createProcessWithLogon(nestedUser, ".", nestedPwd, nestedCmd, 0, cWDPublicPath, nil)
				if err0 == nil && errno0 == 0 {
					lines = append(lines, "NESTED_OK=1", "NESTED_FLAGS0_ERRNO=0")
				} else {
					lines = append(lines, "NESTED_OK=0", fmt.Sprintf("NESTED_FLAGS0_ERRNO=%d", errno0))
				}
			}
		}
	}

	content := strings.Join(lines, "\n") + "\n"
	if len(os.Args) >= 3 {
		marker := os.Args[2]
		tmpFile := marker + ".tmp"
		if err := os.WriteFile(tmpFile, []byte(content), 0600); err != nil {
			fmt.Fprintf(os.Stderr, "childMain write tmp marker failed: %v\n", err)
			os.Exit(2)
		}
		if err := os.Rename(tmpFile, marker); err != nil {
			fmt.Fprintf(os.Stderr, "childMain rename marker failed: %v\n", err)
			os.Exit(2)
		}
	} else {
		fmt.Print(content)
	}
	os.Exit(0)
}
