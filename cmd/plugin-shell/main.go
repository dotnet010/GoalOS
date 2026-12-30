// plugin-shell — GoalOS Capability Plugin: Shell Executor（v2.0 两行 HMAC + 外层沙箱 + 前端 seccomp/worker 分离）。
//
// 架构（round41）：
//   - __goalos-probe 子命令：原生数字 errno 探针（daemon 沙箱 Precheck 用；在 seccomp/HMAC 之前直接退出）。
//   - __goalos-shell-worker 子命令：shell worker——在 seccomp Apply 之前拉起、绝不持有 sessionToken、
//     只通过私有管道接收前端发来的非 secret 执行请求并执行 sh -c / cmd.exe /D /S /C。
//   - 默认（前端模式）：持有 sessionToken 与 daemon 进行双向 HMAC 校验；沙箱内模式强制校验 execute 签名。
//     Linux 前端在拉起 worker 后、锁定单一 OS 线程自加载字节不变的 seccomp profile，并用清除 O_NONBLOCK 的
//     管道 fds 做纯阻塞 syscall.Read/Write 循环（绝不 fmt.Println、绝不走 netpoll、失败即关闭退出）。
//
// Go 1.25 默认 decoratemappings=1：Apply 后的堆增长会额外调用 prctl(PR_SET_VMA)。
// 前端白名单刻意不含 prctl，因此只关闭这项诊断装饰，避免偶发 SIGSYS；不放宽任何系统调用过滤。
//go:debug decoratemappings=0
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"

	"github.com/goalos/goalos/internal/runtime/probe"
	"github.com/goalos/goalos/pkg/seccomp"
)

type ipcMessage struct {
	Type           string                 `json:"type"`
	SessionToken   string                 `json:"session_token,omitempty"`
	SeccompProfile *seccomp.Profile       `json:"seccomp_profile,omitempty"`
	Config         map[string]interface{} `json:"config,omitempty"`
	Capabilities   []string               `json:"capabilities,omitempty"`
	Workspace      string                 `json:"workspace,omitempty"`
	Tmp            string                 `json:"tmp,omitempty"`
	ActionID       string                 `json:"action_id,omitempty"`
	ActionType     string                 `json:"action_type,omitempty"`
	Target         string                 `json:"target,omitempty"`
	Params         map[string]interface{} `json:"params,omitempty"`
	TimeoutMs      int                    `json:"timeout_ms,omitempty"`
	Reason         string                 `json:"reason,omitempty"`
}

type resultMessage struct {
	Type     string `json:"type"`
	ActionID string `json:"action_id"`
	Status   string `json:"status"`
	Output   string `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
	CostMs   int    `json:"cost_ms"`
}

type errorMessage struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// sessionToken 仅前端进程使用；worker 子进程在 main 首行分流，永不赋值本变量。
var sessionToken string

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "__goalos-probe":
			os.Exit(probe.Main(os.Args[2:]))
		case workerMarker:
			os.Exit(runShellWorker(os.Stdin, os.Stdout))
		}
	}
	runFrontend()
}

// computeHMAC 计算 HMAC-SHA256，返回 hex 编码字符串（纯 Go 计算，无 syscall）。
func computeHMAC(payload []byte, token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}
