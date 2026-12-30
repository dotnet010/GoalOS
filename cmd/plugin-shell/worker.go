package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/goalos/goalos/internal/execsafe"
)

const (
	workerMarker = "__goalos-shell-worker"
	// maxSafeJSONLineBytes JSON 行安全预算——严格低于 bufio.Scanner 65536 上限（含充足余量）。
	maxSafeJSONLineBytes = 60000
	// maxWorkerInputLineBytes 前端→worker 请求行上限（命令经签名 JSON 传输；超限拒绝绝不执行半行）。
	maxWorkerInputLineBytes = 4 * 1024 * 1024
	// maxWorkerRespReadBytes 前端读取 worker 响应行的硬上限（超出视为协议破坏 fail-closed）。
	maxWorkerRespReadBytes = 4 * 1024 * 1024
	// maxStreamRawCapture 单路 stdout/stderr 原始捕获软预算（最终序列化长度再由 fitResultFields 精确保证）。
	maxStreamRawCapture = 24 * 1024
)

// workerRequest 前端→worker 私有管道请求（结构性不含 session_token 字段——worker 协议不可携带密钥）。
type workerRequest struct {
	Type      string `json:"type"`
	ActionID  string `json:"action_id"`
	Command   string `json:"command,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Tmp       string `json:"tmp,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

// workerResponse worker→前端响应（不含 HMAC——HMAC 仅由持有 sessionToken 的前端对 daemon 输出）。
type workerResponse struct {
	ActionID string `json:"action_id"`
	Status   string `json:"status"`
	Output   string `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
	CostMs   int    `json:"cost_ms"`
}

var errLineTooLong = fmt.Errorf("line exceeds maximum allowed size")

// readStreamLine 从 bufio.Reader 读取一行（不含 \n）；EOF 无字节返回 io.EOF，半行后 EOF 返回 io.ErrUnexpectedEOF。
// 半行绝不作为完整 JSON 执行——防止前端/daemon 写入中断时执行半截 shell 命令。
func readStreamLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(out)+len(frag) > maxBytes {
				return nil, errLineTooLong
			}
			out = append(out, frag...)
		}
		if err == nil {
			out = bytes.TrimSuffix(out, []byte{'\n'})
			out = bytes.TrimSuffix(out, []byte{'\r'})
			return out, nil
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			if len(out) == 0 {
				return nil, io.EOF
			}
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
}

// boundedStreamBuf 有界并发缓冲（io.Copy 持续排空管道防写满阻塞，超预算字节丢弃并标记截断）。
type boundedStreamBuf struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedStreamBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if n > 0 {
		b.truncated = true
	}
	return n, nil
}

func (b *boundedStreamBuf) snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.truncated
}

// fitResultFields 二分搜索精确序列化预算，保证 json.Marshal(resultMessage) <= limitBytes。
// 对含大量控制字符（JSON 转义 1→6 字节膨胀）或非 UTF-8 字节同样严格成立。
func fitResultFields(actionID, status, output, errStr string, costMs, limitBytes int) (string, string) {
	if status == "" {
		status = "failure"
	}
	marshalWith := func(outPart, errPart string) ([]byte, error) {
		return json.Marshal(resultMessage{
			Type: "result", ActionID: actionID, Status: status,
			Output: outPart, Error: errPart, CostMs: costMs,
		})
	}
	if data, err := marshalWith(output, errStr); err == nil && len(data) <= limitBytes {
		return output, errStr
	}
	const marker = "\n[goalos output truncated]"
	build := func(budget int) (string, string, []byte) {
		outBudget := budget * 3 / 4
		errBudget := budget - outBudget
		outPart := output
		outCut := len(output) > outBudget
		if outCut {
			outPart = output[:outBudget]
		}
		errPart := errStr
		errCut := len(errStr) > errBudget
		if errCut {
			errPart = errStr[:errBudget]
		}
		// 超限标记开销从对应路预算内预留，避免标记本身撑破。
		if outCut {
			outPart = output[:maxInt(0, outBudget-len(marker))] + marker
		}
		if errCut {
			errPart = errStr[:maxInt(0, errBudget-len(marker))] + marker
		}
		data, merr := marshalWith(outPart, errPart)
		if merr != nil {
			return outPart, errPart, nil
		}
		return outPart, errPart, data
	}
	lo, hi := 0, len(output)+len(errStr)
	bestOut, bestErr := "", ""
	found := false
	for lo <= hi {
		mid := (lo + hi) / 2
		o, e, data := build(mid)
		if len(data) > 0 && len(data) <= limitBytes {
			bestOut, bestErr = o, e
			found = true
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if !found {
		// 极端情况（如超长 action_id 本身占用预算）仍保证输出/错误为空并受控序列化。
		return "", ""
	}
	return bestOut, bestErr
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// shellEnvNonSecret 构造 shell 子进程环境——仅非 secret 白名单键（绝不透传 os.Environ 或 sessionToken）。
func shellEnvNonSecret(workspace, tmpDir string) []string {
	if workspace == "" {
		workspace = tmpDir
	}
	if tmpDir == "" {
		tmpDir = workspace
	}
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = defaultShellPath()
	}
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + workspace,
		"TMPDIR=" + tmpDir,
		"TMP=" + tmpDir,
		"TEMP=" + tmpDir,
		"GOALOS_WORKSPACE=" + workspace,
		"GOALOS_TMP=" + tmpDir,
	}
	return appendPlatformShellEnv(env, workspace, tmpDir)
}

// workerBaseEnv worker 进程自身环境（非 secret 白名单；绝不携带 sessionToken）。
func workerBaseEnv() []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = defaultShellPath()
	}
	homeVal := os.Getenv("HOME")
	if homeVal == "" {
		homeVal = os.TempDir()
	}
	env := []string{"PATH=" + pathVal, "HOME=" + homeVal}
	return appendPlatformWorkerEnv(env)
}

// runShellWorker 在 worker 进程内循环处理前端私有管道请求（无任何 seccomp 限制，外层 bwrap/WinAC 提供 OS 沙箱）。
// stdin EOF / stop 立即退出；响应一律写入 w（fd 1 私有管道），绝不写任何非协议字节到 w。
func runShellWorker(r io.Reader, w io.Writer) int {
	br := bufio.NewReaderSize(r, 32*1024)
	for {
		line, err := readStreamLine(br, maxWorkerInputLineBytes)
		if err != nil {
			// 正常 EOF 或半行中断（半行绝不执行）——worker 退出，前端会收到管道 EOF。
			return 0
		}
		var req workerRequest
		if jerr := json.Unmarshal(line, &req); jerr != nil {
			resp := workerResponse{Status: "failure", Error: "invalid worker request JSON: " + jerr.Error()}
			if werr := writeWorkerResponse(w, resp); werr != nil {
				return 1
			}
			continue
		}
		switch req.Type {
		case "run":
			resp := executeWorkerCommand(req)
			if werr := writeWorkerResponse(w, resp); werr != nil {
				return 1
			}
		case "stop":
			return 0
		default:
			resp := workerResponse{ActionID: req.ActionID, Status: "failure", Error: "unknown worker request type: " + req.Type}
			if werr := writeWorkerResponse(w, resp); werr != nil {
				return 1
			}
		}
	}
}

func writeWorkerResponse(w io.Writer, resp workerResponse) error {
	o, e := fitResultFields(resp.ActionID, resp.Status, resp.Output, resp.Error, resp.CostMs, maxSafeJSONLineBytes)
	resp.Output, resp.Error = o, e
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	// 兜底：即使极端字段异常也保证 worker 单行 < 64KiB。
	if len(data) > 65535 {
		data, err = json.Marshal(workerResponse{ActionID: resp.ActionID, Status: "failure", Error: "response budget exceeded", CostMs: resp.CostMs})
		if err != nil {
			return err
		}
	}
	data = append(data, '\n')
	for len(data) > 0 {
		n, werr := w.Write(data)
		if werr != nil {
			return werr
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

// shellTreeGuardAPI shell 进程树生命周期原语抽象。
// reap 把根退出与树清理错误分开返回；kill/close 的失败必须进入结构化结果。
type shellTreeGuardAPI interface {
	setup(cmd *exec.Cmd) error
	afterStart(cmd *exec.Cmd) error
	kill(cmd *exec.Cmd) error
	reap(cmd *exec.Cmd) (rootErr, cleanupErr error)
	close() error
}

type workerRootResult struct {
	rootErr    error
	cleanupErr error
}

func executeWorkerCommand(req workerRequest) workerResponse {
	return executeWorkerCommandWithGuard(req, &shellTreeGuard{})
}

// executeWorkerCommandWithGuard 执行单条 shell 命令：
//   - 根进程等待/回收统一由 guard.reap 负责（最终调用 cmd.Wait），与 stdout/stderr 管道排空（独立 drain goroutine）分离跟踪——
//     自管 *os.File 不经 Cmd 内部复制 goroutine 合并等待；finishRootExit 对 exec.ErrWaitDelay 防御性放行，避免根命令成功退出被误判 failure；
//   - Linux 在根进程回收前完成进程组清理；Windows 在等管道 EOF 前关闭 KILL_ON_JOB_CLOSE 句柄，
//     再有界等待管道 EOF（兜底关闭读端防脱管子进程吊死 worker）；
//   - 超时保持 guard.kill(cmd) 整树绞杀（pgid SIGKILL / TerminateJobObject），返回 worker 结构化超时结果。
func executeWorkerCommandWithGuard(req workerRequest, guard shellTreeGuardAPI) workerResponse {
	start := time.Now()
	fail := func(msg string) workerResponse {
		return workerResponse{ActionID: req.ActionID, Status: "failure", Error: msg, CostMs: int(time.Since(start).Milliseconds())}
	}
	if strings.TrimSpace(req.Command) == "" {
		return fail("no command specified")
	}
	if req.Workspace == "" {
		return fail("empty workspace")
	}
	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 30000
	}
	if timeoutMs < 100 {
		timeoutMs = 100
	}
	if guard == nil {
		guard = &shellTreeGuard{}
	}

	cmd := buildShellCommand(req.Command)
	cmd.Dir = req.Workspace
	cmd.Env = shellEnvNonSecret(req.Workspace, req.Tmp)
	// stdout/stderr 使用自管 *os.File 与有界读端；guard.reap 独占 cmd.Wait。
	// execsafe.Start 只补 nil stdin，不接管根等待、管道关闭或进程树清理。

	outR, outW, err := os.Pipe()
	if err != nil {
		return fail("stdout pipe create failed: " + err.Error())
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		if cerr := outR.Close(); cerr != nil {
			log.Printf("[plugin-shell worker] close outR warning: %v", cerr)
		}
		if cerr := outW.Close(); cerr != nil {
			log.Printf("[plugin-shell worker] close outW warning: %v", cerr)
		}
		return fail("stderr pipe create failed: " + err.Error())
	}
	closeFileQuiet := func(f *os.File) {
		if f == nil {
			return
		}
		if cerr := f.Close(); cerr != nil && !errors.Is(cerr, os.ErrClosed) {
			log.Printf("[plugin-shell worker] close pipe fd warning: %v", cerr)
		}
	}
	closeAllFour := func() {
		closeFileQuiet(outR)
		closeFileQuiet(outW)
		closeFileQuiet(errR)
		closeFileQuiet(errW)
	}

	cmd.Stdout = outW
	cmd.Stderr = errW

	if err := guard.setup(cmd); err != nil {
		closeAllFour()
		return fail("process group/job setup failed (fail-closed): " + err.Error())
	}
	if err := execsafe.Start(cmd); err != nil {
		closeErr := guard.close()
		closeAllFour()
		return fail("shell start failed: " + errors.Join(err, closeErr).Error())
	}
	defer func() {
		if err := guard.close(); err != nil {
			log.Printf("[plugin-shell worker] deferred guard close failed: %v", err)
		}
	}() // 幂等兜底；正常路径会把同一错误写入结构化结果。

	// 子进程已继承写端；父端必须立即关闭 outW/errW，否则父进程自身持有写端导致管道永不 EOF。
	closeFileQuiet(outW)
	closeFileQuiet(errW)

	if err := guard.afterStart(cmd); err != nil {
		killErr := guard.kill(cmd)
		rootCh := make(chan workerRootResult, 1)
		go func() {
			rootErr, cleanupErr := guard.reap(cmd)
			rootCh <- workerRootResult{rootErr: rootErr, cleanupErr: cleanupErr}
		}()
		var lifecycleErr error
		select {
		case rootResult := <-rootCh:
			lifecycleErr = errors.Join(rootResult.rootErr, rootResult.cleanupErr)
		case <-time.After(3 * time.Second):
			lifecycleErr = fmt.Errorf("reaping after job assign failure exceeded 3s")
		}
		closeErr := guard.close()
		closeFileQuiet(outR)
		closeFileQuiet(errR)
		return fail("sandbox job assign failed (fail-closed): " + errors.Join(err, killErr, lifecycleErr, closeErr).Error())
	}

	// 独立 Stdout/Stderr 有界缓冲（不用 CombinedOutput；stderr 不混入 stdout HMAC/输出流）。
	outBuf := &boundedStreamBuf{limit: maxStreamRawCapture}
	errBuf := &boundedStreamBuf{limit: maxStreamRawCapture}
	outDone := make(chan struct{})
	errDone := make(chan struct{})
	go func() {
		defer close(outDone)
		if _, cerr := io.Copy(outBuf, outR); cerr != nil && !errors.Is(cerr, os.ErrClosed) {
			log.Printf("[plugin-shell worker] stdout drain note: %v", cerr)
		}
	}()
	go func() {
		defer close(errDone)
		if _, cerr := io.Copy(errBuf, errR); cerr != nil && !errors.Is(cerr, os.ErrClosed) {
			log.Printf("[plugin-shell worker] stderr drain note: %v", cerr)
		}
	}()
	defer func() {
		closeFileQuiet(outR)
		closeFileQuiet(errR)
	}()

	rootDone := make(chan workerRootResult, 1)
	go func() {
		// stdout/stderr 是自管 *os.File；guard.reap 在 Linux 上先等根成为
		// 未回收 zombie、清组、再 Wait，Windows 则由 Job handle 提供树边界。
		rootErr, cleanupErr := guard.reap(cmd)
		rootDone <- workerRootResult{rootErr: rootErr, cleanupErr: cleanupErr}
	}()

	// drainPipesBounded 对 stdout/stderr 使用同一个总预算并发等待；不得顺序各等一次而耗尽 daemon outer grace。
	// 脱管子进程继续持有写端时，到期关闭两路读端解阻 io.Copy，根进程的结构化结果仍可及时回传。
	drainPipesBounded := func(d time.Duration) {
		outCh, errCh := (<-chan struct{})(outDone), (<-chan struct{})(errDone)
		timer := time.NewTimer(d)
		for outCh != nil || errCh != nil {
			select {
			case <-outCh:
				outCh = nil
			case <-errCh:
				errCh = nil
			case <-timer.C:
				closeFileQuiet(outR)
				closeFileQuiet(errR)
				settle := time.NewTimer(250 * time.Millisecond)
				for outCh != nil || errCh != nil {
					select {
					case <-outCh:
						outCh = nil
					case <-errCh:
						errCh = nil
					case <-settle.C:
						return
					}
				}
				if !settle.Stop() {
					select {
					case <-settle.C:
					default:
					}
				}
				return
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		closeFileQuiet(outR)
		closeFileQuiet(errR)
	}

	// finishRootExit 根进程已退出后的统一收尾：清理失败必须覆盖表面成功结果。
	finishRootExit := func(rootResult workerRootResult) workerResponse {
		closeErr := guard.close()
		cleanupErr := errors.Join(rootResult.cleanupErr, closeErr)
		drainPipesBounded(1 * time.Second)
		outS, outTrunc := outBuf.snapshot()
		errS, errTrunc := errBuf.snapshot()
		cost := int(time.Since(start).Milliseconds())
		if outTrunc {
			outS += "\n[output buffer full]"
		}
		rootErr := rootResult.rootErr
		// 防御性兼容：根正常退出后即使出现 exec.ErrWaitDelay 也不得映射为 failure；
		// 但树清理失败绝不能返回 success。
		if (rootErr == nil || errors.Is(rootErr, exec.ErrWaitDelay)) && cleanupErr == nil {
			o, e := fitResultFields(req.ActionID, "success", outS, "", cost, maxSafeJSONLineBytes)
			return workerResponse{ActionID: req.ActionID, Status: "success", Output: o, Error: e, CostMs: cost}
		}
		var errMsg string
		if rootErr != nil && !errors.Is(rootErr, exec.ErrWaitDelay) {
			errMsg = rootErr.Error()
		}
		if cleanupErr != nil {
			if errMsg != "" {
				errMsg += "; "
			}
			errMsg += "process tree cleanup failed: " + cleanupErr.Error()
		}
		if errS != "" || errTrunc {
			if errTrunc {
				errS += "\n[stderr truncated]"
			}
			errMsg = errMsg + ": " + errS
		}
		o, e := fitResultFields(req.ActionID, "failure", outS, errMsg, cost, maxSafeJSONLineBytes)
		return workerResponse{ActionID: req.ActionID, Status: "failure", Output: o, Error: e, CostMs: cost}
	}

	timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timer.Stop()

	select {
	case rootResult := <-rootDone:
		return finishRootExit(rootResult)

	case <-timer.C:
		// 计时边界竞态防护：若根进程已完成并先于本分支入队，按正常退出处理。
		select {
		case rootResult := <-rootDone:
			return finishRootExit(rootResult)
		default:
		}
		killErr := guard.kill(cmd) // 杀整个 shell 进程组/Job（含全部孙进程），而非只杀根进程。
		extraNote := ""
		var rootResult workerRootResult
		reaped := false
		select {
		case rootResult = <-rootDone:
			reaped = true
		case <-time.After(3 * time.Second):
			if kerr := cmd.Process.Kill(); kerr != nil && !errors.Is(kerr, os.ErrProcessDone) {
				extraNote = " (root kill note: " + kerr.Error() + ")"
			}
			select {
			case rootResult = <-rootDone:
				reaped = true
			case <-time.After(2 * time.Second):
				extraNote += " (reap exceeded grace; outer sandbox job/pidns teardown active)"
			}
		}
		closeErr := guard.close()
		terminationErr := errors.Join(killErr, rootResult.cleanupErr, closeErr)
		treeState := "process tree killed"
		if terminationErr != nil {
			treeState = "process tree termination failed: " + terminationErr.Error()
		} else if !reaped {
			treeState = "process tree termination unconfirmed"
		}
		// 清理成功后管道应立即 EOF；脱管持有者仍由短界读端关闭兜底。
		drainPipesBounded(500 * time.Millisecond)
		cost := int(time.Since(start).Milliseconds())
		return workerResponse{
			ActionID: req.ActionID, Status: "failure",
			Error:  fmt.Sprintf("command timeout after %dms (%s)%s", timeoutMs, treeState, extraNote),
			CostMs: cost,
		}
	}
}
