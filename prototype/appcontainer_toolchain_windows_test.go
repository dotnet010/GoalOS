//go:build prototype && windows

// appcontainer_toolchain_windows_test.go——顾问疑虑(1)（DLL/依赖加载断层）+
// 疑虑(2)（Loopback 硬阻断）实机裁决（2026-08-31，PM 指令：真机实测）。
//
// 疑虑(1)裁决设计：真实解释器双靶——python（用户目录驻留，依赖同目录
// python3xx.dll+Lib 树=运行期读面）与 node（Program Files 驻留），
// 各测「未授予/授予」两态——把「exe 能启动」与「工具链能跑通业务」分开钉。
//
// 疑虑(2)裁决设计：loopback 探针四场景——同进程自拨/同 AC 跨进程互连/
// 宿主听 AC 拨/AC 听宿主拨——全矩阵出数，不预设结论。
package prototype

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// loopbackSource 回环探针（三模式：selfdial 同进程自拨 / listen 监听一次 /
// dial 主动连接——跨进程场景由测试编排）。
const loopbackSource = `package main

import (
	"fmt"
	"net"
	"os"
	"time"
)

func main() {
	switch os.Args[1] {
	case "selfdial":
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Println("SELF-LISTEN-FAIL: " + err.Error())
			os.Exit(2)
		}
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("x"))
			c.Close()
		}()
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
		if err != nil {
			fmt.Println("SELF-DIAL-FAIL: " + err.Error())
			os.Exit(3)
		}
		buf := make([]byte, 1)
		conn.Read(buf)
		fmt.Println("LOOPBACK-SELF-OK")
	case "listen":
		ln, err := net.Listen("tcp", os.Args[2])
		if err != nil {
			fmt.Println("LISTEN-FAIL: " + err.Error())
			os.Exit(2)
		}
		fmt.Println("LISTENING")
		ln.(*net.TCPListener).SetDeadline(time.Now().Add(20 * time.Second))
		c, err := ln.Accept()
		if err != nil {
			fmt.Println("ACCEPT-TIMEOUT: " + err.Error())
			os.Exit(3)
		}
		fmt.Println("ACCEPT-OK")
		c.Close()
	case "dial":
		conn, err := net.DialTimeout("tcp", os.Args[2], 5*time.Second)
		if err != nil {
			fmt.Println("DIAL-FAIL: " + err.Error())
			os.Exit(3)
		}
		fmt.Println("DIAL-OK")
		conn.Close()
	}
}
`

// sleeperSource 长活进程（profile 生命周期测试用）。
const sleeperSource = `package main

import (
	"fmt"
	"time"
)

func main() {
	fmt.Println("SLEEPER-UP")
	time.Sleep(60 * time.Second)
}
`

const pythonRuntimeProbeScript = `import sys,sysconfig,json,os,locale,platform,encodings.utf_8_sig
home=os.path.dirname(sys.executable)
version=sysconfig.get_config_var("VERSION")
files=[os.path.basename(sys.executable)]
if version:
    files.append("python"+version+".dll")
files += [name for name in ("python3.dll","vcruntime140.dll","vcruntime140_1.dll") if os.path.exists(os.path.join(home,name))]
files.append("Lib/os.py")
for name,module in sorted(sys.modules.items()):
    source=getattr(module,"__file__",None)
    if (name=="encodings" or name.startswith("encodings.")) and source:
        files.append(os.path.relpath(source,home).replace(os.sep,"/"))
files=list(dict.fromkeys(files))
missing=[name for name in files if not os.path.isfile(os.path.join(home,name.replace("/",os.sep)))]
unsupported=""
if platform.python_implementation() != "CPython":
    unsupported="only CPython is supported, got "+platform.python_implementation()
elif os.path.normcase(os.path.realpath(home)) != os.path.normcase(os.path.realpath(sys.base_prefix)):
    unsupported="virtual/custom Python home layouts are not supported: "+home
print(json.dumps({"version":list(sys.version_info[:2]),"home":home,"files":files,"missing":missing,"unsupported":unsupported}))`

type pythonRuntimeProbe struct {
	Version     []int    `json:"version"`
	Home        string   `json:"home"`
	Files       []string `json:"files"`
	Missing     []string `json:"missing"`
	Unsupported string   `json:"unsupported"`
}

func unsupportedPythonRuntime(t *testing.T, reason string) {
	t.Helper()
	for _, key := range []string{"CI", "GITHUB_ACTIONS"} {
		value := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
		if value != "" && value != "0" && value != "false" {
			t.Fatalf("unsupported Python runtime: %s", reason)
		}
	}
	t.Skipf("unsupported Python runtime: %s", reason)
}

// stagePythonRuntime 从实际解释器的版本、home 和已加载编码模块生成最小文件清单。
// 不支持的布局本地显式 SKIP（不计 PASS）；CI 直接失败，防止无真实探针却显示成功。
func stagePythonRuntime(t *testing.T, installedExe string) (stagedExe, stagedRoot string, fileCount int) {
	t.Helper()
	cmd := exec.Command(installedExe, "-B", "-c", pythonRuntimeProbeScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("Python interpreter probe failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	var probe pythonRuntimeProbe
	if err := json.Unmarshal(output, &probe); err != nil {
		t.Fatalf("invalid interpreter probe JSON: %v; stderr=%q", err, strings.TrimSpace(stderr.String()))
	}
	if probe.Unsupported != "" {
		unsupportedPythonRuntime(t, probe.Unsupported)
	}
	if len(probe.Missing) > 0 {
		unsupportedPythonRuntime(t, "required files missing: "+strings.Join(probe.Missing, ", "))
	}
	if len(probe.Files) == 0 {
		t.Fatal("interpreter returned an empty runtime file list")
	}
	if !filepath.IsAbs(probe.Home) {
		t.Fatalf("interpreter returned non-absolute home %q", probe.Home)
	}
	stagedRoot = filepath.Join(t.TempDir(), "python-runtime")
	for _, name := range probe.Files {
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") || strings.HasPrefix(name, `..\`) {
			t.Fatalf("unsafe interpreter-provided runtime path %q", name)
		}
		source := filepath.Join(probe.Home, filepath.FromSlash(name))
		target := filepath.Join(stagedRoot, filepath.FromSlash(name))
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatalf("read required Python runtime file %s: %v", name, err)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatalf("mkdir staged Python runtime: %v", err)
		}
		if err := os.WriteFile(target, data, 0644); err != nil {
			t.Fatalf("write staged Python runtime file %s: %v", name, err)
		}
	}
	t.Logf("Python probe version=%v files=%d", probe.Version, len(probe.Files))
	return filepath.Join(stagedRoot, probe.Files[0]), stagedRoot, len(probe.Files)
}

// TestAppContainer_DependencyLoad 疑虑(1)裁决——真实解释器依赖加载面。
func TestAppContainer_DependencyLoad(t *testing.T) {
	const profile = "GoalOS-Spike-AC-Dep"
	deleteAppContainer(profile)
	sid := createAppContainer(t, profile)
	defer deleteAppContainer(profile)
	defer windows.FreeSid(sid)
	sidStr := sidString(t, sid)

	pythonExe, pyErr := exec.LookPath("python")
	nodeExe, ndErr := exec.LookPath("node")
	if pyErr != nil {
		unsupportedPythonRuntime(t, "python executable not found: "+pyErr.Error())
	}
	pythonExe, pyRoot, runtimeFiles := stagePythonRuntime(t, pythonExe)
	t.Logf("靶标: staged-python=%s runtime-files=%d node=%v", pythonExe, runtimeFiles, nodeExe)

	// —— A1. python 未授予：loader 面裁决（预期=启动即死，记录精确失败签名）——
	code, out := runInAppContainer(t, sid, `"`+pythonExe+`" -c "print('py-ac-ok')"`, 60*time.Second)
	if code == 0 && strings.Contains(out, "py-ac-ok") {
		t.Fatalf("A1 CRITICAL-隔离反例：python 未授予即跑通——专用运行目录读面越界: %q", strings.TrimSpace(out))
	} else {
		t.Logf("A1 python 未授予=失败（exit=%d 0x%08X）out=%q", code, uint32(code), strings.TrimSpace(out))
	}

	// —— A2. 只授予专用小目录 RX：工具链完整跑通 ——
	icaclsGrantTree(t, sidStr, pyRoot, "(OI)(CI)(RX)", false)
	defer icaclsGrantTree(t, sidStr, pyRoot, "", true)
	code, out = runInAppContainer(t, sid, `"`+pythonExe+`" -c "import sys; print('py-ac-ok', sys.version_info[0], sys.version_info[1])"`, 60*time.Second)
	if code != 0 || !strings.Contains(out, "py-ac-ok") {
		t.Fatalf("A2：授予后 python 仍失败——「最小运行时授权集」解法存疑: exit=%d %q", code, out)
	}
	t.Logf("A2 python 授予后=跑通（%q）", strings.TrimSpace(out))

	// —— B1. node 未授予（Program Files 驻留——系统目录读面是否覆盖 Program Files）——
	if ndErr == nil {
		code, out = runInAppContainer(t, sid, `"`+nodeExe+`" -e "console.log('node-ac-ok')"`, 60*time.Second)
		if code == 0 && strings.Contains(out, "node-ac-ok") {
			t.Logf("B1 node 未授予=跑通（Program Files 在默认读面内）")
		} else {
			t.Logf("B1 node 未授予=失败（exit=%d 0x%08X）out=%q——Program Files 不在默认读面", code, uint32(code), strings.TrimSpace(out))
		}
	}
}

// TestAppContainer_Loopback 疑虑(2)裁决——回环四场景矩阵。
func TestAppContainer_Loopback(t *testing.T) {
	const profile = "GoalOS-Spike-AC-Loop"
	deleteAppContainer(profile)
	sid := createAppContainer(t, profile)
	defer deleteAppContainer(profile)
	defer windows.FreeSid(sid)

	base := t.TempDir()
	probe := buildBinary(t, base, "loopback", loopbackSource)

	// —— S1. 同进程自拨（listen+dial 同一 AC 进程内）——
	code, out := runInAppContainer(t, sid, `"`+probe+`" selfdial`, 30*time.Second)
	s1 := "拒"
	if strings.Contains(out, "LOOPBACK-SELF-OK") {
		s1 = "通"
	}
	t.Logf("S1 同进程自拨 127.0.0.1 = %s（exit=%d out=%q）", s1, code, strings.TrimSpace(out))

	// —— S2. 同 AC 跨进程互连（listener + dialer 同 profile）——
	const addr = "127.0.0.1:18731"
	listenOut := filepath.Join(base, "listener.out")
	pi := spawnInAppContainer(t, sid, `"`+probe+`" listen `+addr, listenOut)
	defer killAndWait(t, pi)
	waitForFileContains(t, listenOut, "LISTENING", 2*time.Second) // 等监听就绪
	code, out = runInAppContainer(t, sid, `"`+probe+`" dial `+addr, 30*time.Second)
	s2 := "拒"
	if strings.Contains(out, "DIAL-OK") {
		s2 = "通"
	}
	t.Logf("S2 同 AC 跨进程互连 = %s（dialer exit=%d out=%q）", s2, code, strings.TrimSpace(out))
	killAndWait(t, pi)
	if data, _ := os.ReadFile(listenOut); true {
		t.Logf("S2 listener 侧输出=%q", strings.TrimSpace(string(data)))
	}

	// —— S3. 宿主听 + AC 拨 ——
	hostLn, err := net.Listen("tcp", "127.0.0.1:18732")
	if err != nil {
		t.Fatalf("宿主监听失败: %v", err)
	}
	defer hostLn.Close()
	go func() {
		c, _ := hostLn.Accept()
		if c != nil {
			c.Close()
		}
	}()
	code, out = runInAppContainer(t, sid, `"`+probe+`" dial 127.0.0.1:18732`, 30*time.Second)
	s3 := "拒"
	if strings.Contains(out, "DIAL-OK") {
		s3 = "通"
	}
	t.Logf("S3 宿主听+AC 拨 = %s（exit=%d out=%q）", s3, code, strings.TrimSpace(out))

	// —— S4. AC 听 + 宿主拨 ——
	const addr4 = "127.0.0.1:18733"
	listenOut4 := filepath.Join(base, "listener4.out")
	pi4 := spawnInAppContainer(t, sid, `"`+probe+`" listen `+addr4, listenOut4)
	defer killAndWait(t, pi4)
	waitForFileContains(t, listenOut4, "LISTENING", 2*time.Second)
	conn4, dialErr := net.DialTimeout("tcp", addr4, 5*time.Second)
	s4 := "拒"
	if dialErr == nil {
		s4 = "通"
		conn4.Close()
	}
	t.Logf("S4 AC 听+宿主拨 = %s（dialErr=%v）", s4, dialErr)
	killAndWait(t, pi4)
	if data, _ := os.ReadFile(listenOut4); true {
		t.Logf("S4 listener 侧输出=%q", strings.TrimSpace(string(data)))
	}
}
