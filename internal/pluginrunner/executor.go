// Package pluginrunner — IPC 子进程执行器（round41：沙箱保持 + 真实 HMAC stdin/stdout 管道）。
// os/exec 启动受沙箱包裹的插件子进程（Linux=非特权 bwrap userns+netns allowlist 挂载；Windows=WinAC AppContainer）。
// 禁止裸跑回退：沙箱/Precheck 前置失败即返回 error。
// seccomp profile 经 init 消息下发，由 plugin-shell 前端在拉起 shell worker 之后、锁定 OS 线程自加载。
// HMAC Zero Trust IPC：插件→daemon 两行 HMAC；daemon→插件 execute 亦以两行 HMAC 签名（shell 命令在签名 JSON 内）。
//
// 设计依据：08 沙箱与 IPC 规范 §2-§3、R137、R197、会议 #63，round41 shell runtime 修复。
package pluginrunner

import (
	"bufio"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/goalos/goalos/pkg/seccomp"
)

const (
	defaultExecTimeout = 30 * time.Second
	// executeOuterGrace daemon 外层超时余量：worker 先按 timeout_ms 自超时并杀整树回传签名结果。
	// init→拉 worker→Apply seccomp→execute 往返在 worker 计时起点之前（含 -race 开销），
	// 2s 余量保证正常树杀路径拿到 worker 结构化 command timeout 结果，而非 daemon 外层超时抢先；
	// 余量耗尽仍未回传（插件/worker 真卡死）由 daemon 直接绞杀整个沙箱进程树。
	executeOuterGrace = 2 * time.Second
	// shutdownWaitBound 发送 shutdown 并关闭 stdin 后等待插件自然退出的上限。
	shutdownWaitBound = 5 * time.Second
)

// ExecConfig 子进程执行配置。
type ExecConfig struct {
	BinaryPath string
	Args       []string
	WorkDir    string
	TmpDir     string
	Timeout    time.Duration
	RiskLevel  string
}

// ExecResult 子进程执行结果。
type ExecResult struct {
	ActionID   string `json:"action_id"`
	Status     string `json:"status"`
	Output     string `json:"output"`
	Error      string `json:"error"`
	DurationMs int    `json:"cost_ms"`
}

// childEnv 子进程环境白名单构造（Kees N16——仅四键：PATH/HOME/GOALOS_WORKSPACE/GOALOS_TMP；
// 密钥材料永不入子进程环境——TC-RT-031c 构造侧隔离断言点，06 §X.8/R-1557）。
func childEnv(cfg ExecConfig) []string {
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/bin:/usr/bin:/bin"
	}
	homeEnv := os.Getenv("HOME")
	if homeEnv == "" {
		homeEnv = os.Getenv("USERPROFILE")
	}
	if homeEnv == "" {
		homeEnv = "/tmp"
	}
	env := []string{
		"PATH=" + pathEnv,
		"HOME=" + homeEnv,
		"GOALOS_WORKSPACE=" + cfg.WorkDir,
		"GOALOS_TMP=" + cfg.TmpDir,
	}
	// go test -cover 的父测试进程会设置 GOCOVERDIR；重 exec 的覆盖插桩 helper
	// 若拿不到该变量会向 stderr 报警，触发严格 Precheck 失败。只传这个非 secret
	// 测试变量，并把输出定向到子进程自己的可写沙箱 tmp；不透传父 coverage 目录。
	if os.Getenv("GOCOVERDIR") != "" {
		env = append(env, "GOCOVERDIR="+cfg.TmpDir)
	}
	return env
}

// newPluginCommand 模块内唯一 exec.Command 入口（TestSpawn_SingleEntryPoint / R-1086-3）。
func newPluginCommand(name string, args ...string) *exec.Cmd {
	return exec.Command(name, args...)
}

// pluginProcess 一次受沙箱包裹插件进程的句柄（stdin/stdout 为独立实时管道，stderr 单独排空不入 HMAC 流）。
type pluginProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser

	done       <-chan struct{} // reaper 完成（进程已退出并回收）后关闭
	cleanupErr <-chan error    // Linux reaper 在 close(done) 前投递的树清理失败（无错时无消息）
	abortFn    func()          // 立即绞杀整棵进程树（幂等安全；不等待长 grace）
	closeFn    func()          // 平台资源释放（关闭管道、Job/命名空间/ACE/profile 清理、回收等待）
	closeOne   sync.Once
	abortOne   sync.Once
	reapErrFn  func() error // Windows 直接读取 reaper 结果；写入先于 close(done)，避免通道读取竞态
}

// abort 先关闭 IPC 管道再立即触发树绞杀（幂等）。
// 关闭顺序是超时契约的一部分：停读插件的阻塞写必须先被解阻，平台 reaper 才能收尾。
func (p *pluginProcess) abort() {
	p.abortOne.Do(func() {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.stdout != nil {
			_ = p.stdout.Close()
		}
		if p.abortFn != nil {
			p.abortFn()
		}
	})
}

// finish 幂等完整收尾（任何返回路径的 defer 兜底——进程必死、管道必关、沙箱资源必清）。
func (p *pluginProcess) finish() {
	p.closeOne.Do(func() {
		alreadyReaped := p.done == nil
		if p.done != nil {
			select {
			case <-p.done:
				alreadyReaped = true
			default:
			}
		}
		if !alreadyReaped && p.abortFn != nil {
			p.abortFn()
		}
		if p.closeFn != nil {
			p.closeFn()
		}
	})
}

// processCleanupError 只能在 finalizePluginProcess 完成资源收尾后读取。
// 通道可能分别携带 reaper 与 closeFn 的错误；全部取出并合并，不能只读第一条。
func (p *pluginProcess) processCleanupError() error {
	var errs []error
	for p.cleanupErr != nil {
		select {
		case err, ok := <-p.cleanupErr:
			if !ok {
				p.cleanupErr = nil
				continue
			}
			if err != nil {
				errs = append(errs, err)
			}
		default:
			p.cleanupErr = nil
		}
	}
	if p.reapErrFn != nil {
		if err := p.reapErrFn(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deliverProcessReapOutcome 汇总平台 reaper 的等待与树清理结果。
// 正常的非零进程退出由插件 result 表达；reaper 自身错误必须沿 cleanupErrCh 进入成功路径闸口。
func deliverProcessReapOutcome(platform string, cleanupErrCh chan<- error, waitErr, cleanupErr error) {
	var errs []error
	if waitErr != nil {
		log.Printf("[executor] %s plugin process wait finished: %v", platform, waitErr)
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			errs = append(errs, fmt.Errorf("executor: %s plugin process wait failed: %w", platform, waitErr))
		}
	}
	if cleanupErr != nil {
		log.Printf("[executor] %s plugin process-tree cleanup failed: %v", platform, cleanupErr)
		errs = append(errs, fmt.Errorf("executor: %s plugin process-tree cleanup failed: %w", platform, cleanupErr))
	}
	if err := errors.Join(errs...); err != nil {
		cleanupErrCh <- err
	}
}

// waitDone 有界等待进程回收。
func (p *pluginProcess) waitDone(d time.Duration) bool {
	if p.done == nil {
		return true
	}
	if d <= 0 {
		select {
		case <-p.done:
			return true
		default:
			return false
		}
	}
	select {
	case <-p.done:
		return true
	case <-time.After(d):
		return false
	}
}

// isShellExecutorPlugin 判定是否属于 shell-executor 沙箱插件（走 bwrap/WinAC 新 shell 沙箱路径）。
// 非 shell 插件（如 plugin-websearch 或任意自实现 legacy 插件）走 executeLegacyPlugin 旧执行路径，
// 绝不触发 shell-only 的 __goalos-probe precheck、seccomp 前端或沙箱自证。
func isShellExecutorPlugin(cfg ExecConfig, action ActionRequest) bool {
	// 路由判定必须识别目标平台路径，不能依赖当前宿主 filepath 的分隔符规则。
	// 例如 Linux 上运行跨平台单元测试时，Windows 反斜杠路径也必须取到 plugin-shell.exe。
	base := strings.ToLower(path.Base(strings.ReplaceAll(cfg.BinaryPath, `\`, "/")))
	base = strings.TrimSuffix(base, ".exe")
	if base == "plugin-shell" {
		return true
	}
	return strings.HasPrefix(action.ActionType, "shell.")
}

type pluginStartOutcome struct {
	proc *pluginProcess
	err  error
}

// startPluginProcessBounded 在首个沙箱启动操作之前建立统一期限。
// 启动实现自身仍有平台资源清理；若期限先到，晚到的进程句柄由独立收尾 goroutine 立即 finish，绝不裸跑或泄漏。
func startPluginProcessBounded(cfg ExecConfig, action ActionRequest, shellPlugin bool, budget time.Duration) (*pluginProcess, time.Time, error) {
	deadline := time.Now().Add(budget)
	startCh := make(chan pluginStartOutcome, 1)
	go func() {
		proc, err := startSandboxedPlugin(cfg, action.ActionID, shellPlugin)
		startCh <- pluginStartOutcome{proc: proc, err: err}
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case outcome := <-startCh:
		if outcome.err != nil {
			return nil, time.Time{}, fmt.Errorf("executor: sandboxed start failed: %w", outcome.err)
		}
		if outcome.proc == nil {
			return nil, time.Time{}, fmt.Errorf("executor: sandboxed start returned nil process")
		}
		return outcome.proc, deadline, nil
	case <-timer.C:
		go func() {
			outcome := <-startCh
			if outcome.proc != nil {
				outcome.proc.finish()
			}
		}()
		return nil, time.Time{}, fmt.Errorf("executor: timeout after %v during sandbox start", cfg.Timeout)
	}
}

// closePluginInputBounded 有界发送 shutdown 并关闭 stdin。
// 返回 true 仅表示 shutdown 帧完整写入，可进入优雅退出等待；超时/写失败立即 abort 解阻管道。
func closePluginInputBounded(proc *pluginProcess, sessionToken string, signed bool) bool {
	writeDone := make(chan error, 1)
	go func() {
		var err error
		if signed {
			err = writeSignedJSON(proc.stdin, sessionToken, map[string]interface{}{"type": "shutdown", "reason": "completed"})
		} else {
			err = writeJSON(proc.stdin, map[string]interface{}{"type": "shutdown", "reason": "completed"})
		}
		writeDone <- err
	}()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case err := <-writeDone:
		if err != nil {
			log.Printf("[executor] shutdown message write failed (process may have exited): %v", err)
			return false
		}
		if err := proc.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			log.Printf("[executor] stdin close warning: %v", err)
		}
		return true
	case <-timer.C:
		log.Printf("[executor] shutdown message write exceeded 1s; aborting plugin process tree")
		proc.abort()
		return false
	}
}

// completeExecuteWriteBeforeResult 在收到 result 时确认 execute 帧已完整写入。
// 写调用完成与写 goroutine 投递通知之间存在合法调度窗口，不能用非阻塞 default 误判。
// 若插件真正提前回包且停读，等待仍由本次 Execute 的原 outerTimer 收口，不新增或延长预算。
func completeExecuteWriteBeforeResult(proc *pluginProcess, writeCh <-chan error, outerTimer *time.Timer) error {
	select {
	case err := <-writeCh:
		return err
	case <-outerTimer.C:
		proc.abort()
		return fmt.Errorf("executor: plugin result arrived before execute request was fully written (outer deadline reached)")
	}
}

// finalizePluginProcess 在 result 后完成回收与平台资源清理，再允许成功返回。
// deferred finish 只能兜底早期错误路径；成功路径必须显式执行并读取 closeFn 投递的错误。
func finalizePluginProcess(proc *pluginProcess, shutdownBound, abortBound time.Duration) error {
	if !proc.waitDone(shutdownBound) {
		proc.abort()
		proc.waitDone(abortBound)
	}
	proc.finish()
	var errs []error
	if !proc.waitDone(0) {
		errs = append(errs, fmt.Errorf("executor: plugin process reaping is unconfirmed after %v + %v and resource cleanup", shutdownBound, abortBound))
	}
	if err := proc.processCleanupError(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Execute 启动受沙箱子进程并执行一次 Action（v2.0 两行 HMAC 双向校验）。
// seccomp profile 通过 InitMessage 传给子进程前端（前端在拉起 worker 后加载）。
// 非 shell 插件分流到 executeLegacyPlugin（同一 OS 沙箱边界，但不使用 shell precheck/seccomp/attestation）。
func Execute(cfg ExecConfig, action ActionRequest) (*ExecResult, error) {
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		return nil, fmt.Errorf("executor: BinaryPath 为空")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultExecTimeout
	}
	if !isShellExecutorPlugin(cfg, action) {
		return executeLegacyPlugin(cfg, action)
	}
	// 统一规范化 workspace/tmp 为已存在的规范绝对路径——保证 bwrap/WinAC 挂载路径与 init.workspace/tmp 完全一致。
	wsCanon, err := absEvalDir(cfg.WorkDir, 0o755)
	if err != nil {
		return nil, fmt.Errorf("executor: workspace 准备失败: %w", err)
	}
	cfg.WorkDir = wsCanon
	tmpCanon, err := absEvalDir(normalizePluginTmpDir(cfg.TmpDir), 0o700)
	if err != nil {
		return nil, fmt.Errorf("executor: tmp 目录准备失败: %w", err)
	}
	cfg.TmpDir = tmpCanon

	startTime := time.Now()
	proc, deadline, err := startPluginProcessBounded(cfg, action, true, cfg.Timeout+executeOuterGrace)
	if err != nil {
		return nil, err
	}
	defer proc.finish()

	sessionToken, err := GenerateSessionToken()
	if err != nil {
		return nil, fmt.Errorf("executor: session_token crypto/rand 失败（fail-closed）: %w", err)
	}
	seccompProfile := seccomp.ForRiskLevel(cfg.RiskLevel)
	resultCh := make(chan *ExecResult, 1)
	errCh := make(chan error, 1)
	go readStdout(proc.stdout, resultCh, errCh, sessionToken)

	// init 与 execute 共用可取消写入路径；插件停读 stdin 时，统一期限会 finish 进程并关闭管道解阻写操作。
	writeDone := make(chan error, 1)
	go func() {
		if err := writeJSON(proc.stdin, map[string]interface{}{
			"type": "init", "protocol_version": "v2.0-two-line-hmac",
			"session_token": sessionToken, "seccomp_profile": seccompProfile,
			"capabilities": action.RequiredCapabilities, "workspace": cfg.WorkDir, "tmp": cfg.TmpDir,
		}); err != nil {
			writeDone <- fmt.Errorf("executor: init message write failed: %w", err)
			return
		}
		if err := writeSignedJSON(proc.stdin, sessionToken, map[string]interface{}{
			"type": "execute", "action_id": action.ActionID, "action_type": action.ActionType,
			"target": action.Target, "params": action.Params, "timeout_ms": cfg.Timeout.Milliseconds(),
		}); err != nil {
			writeDone <- fmt.Errorf("executor: signed execute message write failed: %w", err)
			return
		}
		writeDone <- nil
	}()

	outerTimer := time.NewTimer(time.Until(deadline))
	defer outerTimer.Stop()
	var writeCh <-chan error = writeDone
	var result *ExecResult
	for {
		select {
		case werr := <-writeCh:
			if werr != nil {
				return nil, werr
			}
			writeCh = nil
		case r := <-resultCh:
			if writeCh != nil {
				if err := completeExecuteWriteBeforeResult(proc, writeCh, outerTimer); err != nil {
					return nil, err
				}
				writeCh = nil
			}
			if r == nil {
				return nil, fmt.Errorf("executor: plugin returned nil result")
			}
			if r.ActionID != action.ActionID {
				return nil, fmt.Errorf("executor: action_id mismatch: plugin returned %q for request %q (action_id 不符拒绝)", r.ActionID, action.ActionID)
			}
			result = r
			goto resultReady
		case e := <-errCh:
			if e == nil {
				e = fmt.Errorf("unknown ipc error")
			}
			return nil, fmt.Errorf("executor: %w", e)
		case <-outerTimer.C:
			proc.abort()
			return nil, fmt.Errorf("executor: timeout after %v (process tree kill issued)", cfg.Timeout)
		}
	}

resultReady:
	// 优雅关闭写也有独立上限；停读插件不能让 result 后的 shutdown 绕过 outer timeout。
	closePluginInputBounded(proc, sessionToken, true)
	if err := finalizePluginProcess(proc, shutdownWaitBound, 3*time.Second); err != nil {
		return nil, err
	}
	result.DurationMs = int(time.Since(startTime).Milliseconds())
	return result, nil
}

// readStdout 从插件 stdout 管道读取两行 HMAC 消息（非阻塞投递至 buffered 通道）。
// 关键契约：EOF 无 result 必须立即向 errCh 投递错误，绝不静默 return 让调用方挂到超时。
func readStdout(stdout io.Reader, resultCh chan<- *ExecResult, errCh chan<- error, sessionToken string) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 65536), 65536)
	deliverErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}
	for scanner.Scan() {
		line := scanner.Bytes()

		var msg map[string]interface{}
		if sessionToken != "" && isHexLine(line) {
			// 两行 HMAC：第一行 HMAC hex，第二行 JSON payload。
			hmacLine := string(line)
			if !scanner.Scan() {
				if err := scanner.Err(); err != nil {
					deliverErr(fmt.Errorf("stdout read after HMAC line: %w", err))
				} else {
					deliverErr(fmt.Errorf("plugin stdout closed (EOF) before result: expected JSON payload after HMAC line"))
				}
				return
			}
			jsonLine := append([]byte(nil), scanner.Bytes()...)
			if err := json.Unmarshal(jsonLine, &msg); err != nil {
				deliverErr(fmt.Errorf("ipc_security_violation: invalid JSON after HMAC line: %w", err))
				return
			}
			if err := verifyTwoLineHMAC(hmacLine, jsonLine, sessionToken); err != nil {
				log.Printf("[executor] HMAC verification failed: %v", err)
				deliverErr(fmt.Errorf("ipc_security_violation: HMAC verification failed"))
				return
			}
		} else {
			// 兼容单行 JSON——session_token 存在时必须含合法内嵌 hmac 字段，否则拒绝。
			if err := json.Unmarshal(line, &msg); err != nil {
				continue
			}
			if sessionToken != "" {
				if err := verifyHMAC(line, msg, sessionToken); err != nil {
					log.Printf("[executor] HMAC verification failed (legacy protocol): %v", err)
					deliverErr(fmt.Errorf("ipc_security_violation: HMAC verification failed"))
					return
				}
			}
		}

		msgType, _ := msg["type"].(string)
		switch msgType {
		case "result":
			r := &ExecResult{
				ActionID: str(msg["action_id"]),
				Status:   str(msg["status"]),
			}
			if v, ok := msg["output"].(string); ok {
				r.Output = v
			}
			if v, ok := msg["error"].(string); ok {
				r.Error = v
			}
			select {
			case resultCh <- r:
			default:
			}
			return
		case "error":
			code := str(msg["code"])
			if code != "" {
				deliverErr(fmt.Errorf("plugin error: %s: %v", code, msg["message"]))
			} else {
				deliverErr(fmt.Errorf("plugin error: %v", msg["message"]))
			}
			return
		}
	}
	if err := scanner.Err(); err != nil {
		deliverErr(fmt.Errorf("stdout read: %w", err))
		return
	}
	deliverErr(fmt.Errorf("plugin stdout closed (EOF) before result"))
}

// verifyHMAC 验证旧版单行 JSON 消息中的 HMAC-SHA256 签名（会议 #63）。
// v0.3.0 fix (M3): 委托给 fd3_protocol.SignMessage——统一 HMAC 实现。
// @Deprecated: 新版 Plugin 使用两行协议（verifyTwoLineHMAC）。
func verifyHMAC(rawJSON []byte, msg map[string]interface{}, token string) error {
	receivedHMAC, _ := msg["hmac"].(string)
	if receivedHMAC == "" {
		return fmt.Errorf("missing hmac field")
	}
	// 重新解析原始 JSON 以保留字段顺序
	var raw map[string]interface{}
	if err := json.Unmarshal(rawJSON, &raw); err != nil {
		return fmt.Errorf("invalid raw JSON: %w", err)
	}
	delete(raw, "hmac")
	payload, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshal canonical payload: %w", err)
	}
	expectedHMAC := SignMessage(token, payload)
	if !hmac.Equal([]byte(expectedHMAC), []byte(receivedHMAC)) {
		return fmt.Errorf("hmac mismatch")
	}
	return nil
}

// generateSessionToken 生成 64 字符随机 hex token（测试辅助；生产 Execute 直接用 GenerateSessionToken 并 fail-closed）。
func generateSessionToken() string {
	token, err := GenerateSessionToken()
	if err != nil {
		log.Printf("[executor] GenerateSessionToken crypto/rand failed: %v — falling back to timestamp token (test helper only)", err)
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return token
}

func str(v interface{}) string {
	s, _ := v.(string)
	return s
}

// ActionRequest 发送给子进程的 Action 描述。
type ActionRequest struct {
	ActionID             string
	ActionType           string
	Target               string
	Params               map[string]interface{}
	RequiredCapabilities []string
}

// writeAll 完整写出字节序列（处理短写与 nil 进度防死循环）。
func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func writeJSON(w io.Writer, v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAll(w, data)
}

// writeSignedJSON 以两行协议（HMAC hex 行 + JSON 行）发送签名消息。
func writeSignedJSON(w io.Writer, token string, v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if token == "" {
		return fmt.Errorf("sign message with empty session token")
	}
	frame := SignMessage(token, data) + "\n" + string(data) + "\n"
	return writeAll(w, []byte(frame))
}

// isHexLine 判断一行是否是 HMAC hex 签名行（64 字符 hex）。
func isHexLine(line []byte) bool {
	if len(line) != 64 {
		return false
	}
	for _, c := range line {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// verifyTwoLineHMAC 验证 v0.2.0 两行协议的 HMAC 签名。
func verifyTwoLineHMAC(hmacHex string, payload []byte, token string) error {
	result := VerifyHMAC(token, payload, hmacHex)
	if !result.Valid {
		return fmt.Errorf("HMAC verification failed: %s", result.ErrorType)
	}
	return nil
}
