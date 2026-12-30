package main

import (
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"io"

	"github.com/goalos/goalos/pkg/seccomp"
)

const (
	maxIncomingLineBytes = 4 * 1024 * 1024
	maxActionIDBytes     = 4096
	maxErrorMsgBytes     = 8192
)

// frontendTransport 前端 I/O 抽象：Linux 实现为锁定 OS 线程上的纯阻塞 raw syscall.Read/Write，
// 非 Linux 实现为普通管道 bufio/io。二者共享同一份鉴权/状态机/预算逻辑。
type frontendTransport struct {
	readDaemonLine func(maxBytes int) ([]byte, error)
	writeDaemon    func(b []byte) error
	writeWorker    func(b []byte) error
	readWorkerLine func(maxBytes int) ([]byte, error)
	closeWorker    func() // 幂等关闭 worker 输入管道（worker 收到 EOF 自退出）
	exitProcess    func(code int)
	applySeccomp   func(*seccomp.Profile) error
}

type frontendCore struct {
	tr          frontendTransport
	token       string
	workspace   string
	tmpDir      string
	sandboxOK   bool
	sandboxKind string
	sandboxInfo string

	workerReady  bool
	attestFn     func() (string, bool, string) // nil=默认内核级 sandboxAttestation；测试可注入纯逻辑夹具
	keepAlive    func()                        // 保持 *os.File / *exec.Cmd 引用存活，防 GC finalizer 提前关闭 raw fd
	workerClosed bool
}

func (c *frontendCore) closeWorkerOnce() {
	if !c.workerClosed {
		c.workerClosed = true
		if c.tr.closeWorker != nil {
			c.tr.closeWorker()
		}
	}
}

func (c *frontendCore) shutdownExit(code int) {
	c.closeWorkerOnce()
	c.tr.exitProcess(code)
}

func (c *frontendCore) emit(v interface{}) {
	data, err := json.Marshal(v)
	if err != nil {
		c.shutdownExit(1)
		return
	}
	frame := []byte(computeHMAC(data, c.token) + "\n" + string(data) + "\n")
	if err := c.tr.writeDaemon(frame); err != nil {
		c.shutdownExit(1)
	}
}

func (c *frontendCore) emitError(code, msg string) {
	if len(msg) > maxErrorMsgBytes {
		msg = msg[:maxErrorMsgBytes] + "..."
	}
	c.emit(errorMessage{Type: "error", Code: code, Message: msg})
}

func (c *frontendCore) emitResult(actionID, status, output, errStr string, costMs int) {
	o, e := fitResultFields(actionID, status, output, errStr, costMs, maxSafeJSONLineBytes)
	c.emit(resultMessage{Type: "result", ActionID: actionID, Status: status, Output: o, Error: e, CostMs: costMs})
}

// initCore 处理 init：记录 workspace/sessionToken 并做内核级沙箱承载自证（不加载 seccomp——由调用方在拉起 worker 后加载）。
func (c *frontendCore) initCore(msg *ipcMessage) error {
	if msg.Workspace == "" {
		c.token = msg.SessionToken
		c.emitError("init_failed", "missing workspace path")
		return fmt.Errorf("missing workspace")
	}
	if msg.SessionToken == "" {
		c.emitError("init_failed", "missing session_token")
		return fmt.Errorf("missing session_token")
	}
	c.token = msg.SessionToken
	sessionToken = msg.SessionToken // 仅前端持有；worker 进程在 main 首行分流，永不执行本函数。
	c.workspace = msg.Workspace
	c.tmpDir = msg.Tmp
	if c.tmpDir == "" {
		c.tmpDir = defaultTmpDir(c.workspace)
	}
	attest := c.attestFn
	if attest == nil {
		attest = sandboxAttestation
	}
	kind, ok, detail := attest()
	c.sandboxKind, c.sandboxOK, c.sandboxInfo = kind, ok, detail
	return nil
}

// workerAttachments worker 拉起后接入前端循环的传输闭包集合。
type workerAttachments struct {
	writeWorker    func(b []byte) error
	readWorkerLine func(maxBytes int) ([]byte, error)
	closeWorker    func()
	keepAlive      func()
}

// bootstrapFrontend 统一前端引导顺序（Linux 与非 Linux 共用同一实现，杜绝顺序分叉）：
//  1. 解析 init -> initCore（含内核沙箱自证）；
//  2. 沙箱自证通过则先拉起 worker（worker 不持 sessionToken）并接入私有管道；
//  3. 之后才允许调用 seccomp.Apply（worker 已在 Apply 前创建）；Apply 失败写签名 error 并 exit(1)，绝不继续开放；
//  4. 进入 execute/shutdown 循环。
func bootstrapFrontend(core *frontendCore, firstBytes []byte, attachWorker func() (workerAttachments, error)) {
	initMsg := &ipcMessage{}
	if err := json.Unmarshal(firstBytes, initMsg); err != nil || initMsg.Type != "init" {
		msg := `{"type":"error","code":"init_failed","message":"first message must be init JSON"}` + "\n"
		// token 尚未建立时无法签名——raw 写出后立刻退出（fail-closed）。
		_ = core.tr.writeDaemon([]byte(msg))
		core.shutdownExit(1)
	}
	if err := core.initCore(initMsg); err != nil {
		core.shutdownExit(1)
	}

	if core.sandboxOK {
		att, err := attachWorker()
		if err != nil {
			core.emitError("worker_spawn_failed", err.Error())
			core.shutdownExit(1)
		}
		core.tr.writeWorker = att.writeWorker
		core.tr.readWorkerLine = att.readWorkerLine
		core.tr.closeWorker = att.closeWorker
		core.keepAlive = att.keepAlive
		core.workerReady = true
	}

	if initMsg.SeccompProfile != nil {
		if err := core.tr.applySeccomp(initMsg.SeccompProfile); err != nil {
			// Apply 失败 fail-closed：发送带 session_token HMAC 签名的 error（或 Linux raw write），随后立即 exit(1)。
			core.emitError("seccomp_apply_failed", err.Error())
			core.shutdownExit(1)
		}
	}

	core.serve()
}

// isHexLine64 判断是否为 64 字符 hex HMAC 行。
func isHexLine64(b []byte) bool {
	if len(b) != 64 {
		return false
	}
	for _, ch := range b {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

// serve 处理 init 之后的 execute/shutdown 循环。Linux 下调用方已在本 goroutine 锁定 OS 线程并完成 seccomp Apply。
func (c *frontendCore) serve() {
	for {
		line, err := c.tr.readDaemonLine(maxIncomingLineBytes)
		if c.keepAlive != nil {
			c.keepAlive()
		}
		if err != nil {
			if err == io.EOF {
				c.shutdownExit(0) // daemon 关闭 stdin 管道 -> 干净退出，worker 经管道 EOF 退出
			}
			c.emitError("ipc_protocol", "stdin read failed or line too large: "+err.Error())
			c.shutdownExit(1)
		}

		var payload []byte
		authed := false
		hmacBad := false
		hadHMAC := false
		if isHexLine64(line) {
			hadHMAC = true
			line2, rerr := c.tr.readDaemonLine(maxIncomingLineBytes)
			if rerr != nil {
				c.emitError("ipc_security_violation", "missing JSON line after HMAC line (EOF)")
				c.shutdownExit(1)
			}
			expected := computeHMAC(line2, c.token)
			authed = hmac.Equal([]byte(expected), line)
			hmacBad = !authed
			payload = line2
		} else {
			payload = line
		}

		var msg ipcMessage
		if jerr := json.Unmarshal(payload, &msg); jerr != nil {
			if hadHMAC {
				c.emitError("ipc_security_violation", "invalid JSON after HMAC line")
			} else {
				c.emitError("invalid_message", "cannot parse message as JSON")
			}
			continue
		}

		switch msg.Type {
		case "shutdown":
			// shutdown 无命令执行面——无论是否签名均允许关闭以配合旧脚本兼容。
			c.shutdownExit(0)
		case "init":
			c.emitError("invalid_message", "duplicate init message")
		case "execute":
			c.handleExecute(&msg, authed, hmacBad)
		default:
			c.emitError("invalid_message", "unknown message type: "+msg.Type)
		}
	}
}

func (c *frontendCore) handleExecute(msg *ipcMessage, authed, hmacBad bool) {
	if !c.sandboxOK {
		// 未在验证过的 OS 沙箱内——绝不裸跑 shell；返回合法两行 HMAC result failure（协议格式仍完整）。
		c.emitResult(msg.ActionID, "failure", "", "sandbox_required: "+c.sandboxInfo+" (bare shell execution refused)", 0)
		return
	}
	if msg.ActionID == "" || len(msg.ActionID) > maxActionIDBytes {
		c.emitError("invalid_message", "missing or oversized action_id")
		return
	}
	if hmacBad {
		c.emitError("ipc_security_violation", "execute HMAC verification failed")
		return
	}
	if !authed {
		c.emitError("ipc_security_violation", "unsigned execute rejected in sandboxed mode")
		return
	}
	// 与 HEAD 协议一致：仅 shell.execute/shell.run 可进入 worker。
	// plugin-shell 的 manifest 还承载低风险 fs.* 能力，绝不能把这些动作降级解释为任意 shell 命令。
	if msg.ActionType != "shell.execute" && msg.ActionType != "shell.run" {
		c.emitResult(msg.ActionID, "failure", "", "unsupported action type: "+msg.ActionType, 0)
		return
	}
	if !c.workerReady {
		c.emitError("worker_unavailable", "shell worker not running")
		return
	}

	cmdStr := msg.Target
	if cmdStr == "" && msg.Params != nil {
		if s, ok := msg.Params["command"].(string); ok {
			cmdStr = s
		}
	}
	if cmdStr == "" {
		c.emitResult(msg.ActionID, "failure", "", "no command specified", 0)
		return
	}

	// shell 命令经私有管道结构化 JSON 传给 worker——不进 worker argv、不含 sessionToken。
	wreq := workerRequest{
		Type: "run", ActionID: msg.ActionID, Command: cmdStr,
		Workspace: c.workspace, Tmp: c.tmpDir, TimeoutMs: msg.TimeoutMs,
	}
	wdata, err := json.Marshal(wreq)
	if err != nil {
		c.emitResult(msg.ActionID, "failure", "", "marshal worker request failed: "+err.Error(), 0)
		return
	}
	wdata = append(wdata, '\n')
	if err := c.tr.writeWorker(wdata); err != nil {
		c.emitError("worker_broken", "write to shell worker failed: "+err.Error())
		c.shutdownExit(1)
	}

	wline, err := c.tr.readWorkerLine(maxWorkerRespReadBytes)
	if err != nil {
		// worker 退出/被杀/管道 EOF——立即失败返回并退出，绝不空等 30s。
		c.emitError("worker_exited", "shell worker closed stdout before result: "+err.Error())
		c.shutdownExit(1)
	}
	var wresp workerResponse
	if err := json.Unmarshal(wline, &wresp); err != nil {
		c.emitError("worker_protocol", "invalid worker response JSON")
		c.shutdownExit(1)
	}
	if wresp.ActionID != msg.ActionID {
		c.emitError("ipc_security_violation", fmt.Sprintf("worker action_id mismatch: got %q want %q", wresp.ActionID, msg.ActionID))
		c.shutdownExit(1)
	}
	status := wresp.Status
	if status != "success" {
		status = "failure"
	}
	c.emitResult(msg.ActionID, status, wresp.Output, wresp.Error, wresp.CostMs)
}
