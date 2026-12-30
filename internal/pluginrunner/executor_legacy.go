// executor_legacy.go — 通用非 shell 插件的单行 IPC 执行路径。
//
// 边界契约：
//   - 非 shell 插件与 shell 一样必须进入平台 OS 沙箱（Linux bwrap、Windows WinAC、Darwin Seatbelt），绝不宿主裸跑；
//   - 不运行 shell 专用 __goalos-probe、seccomp frontend、worker 或沙箱自证，保持 plugin-websearch 的单行 JSON 输入协议；
//   - init 携带 session_token，不注入 shell-only seccomp_profile；输出仍由 readStdout 强制验 HMAC；
//   - 启动、init 和大帧 execute 共用统一期限，插件停读 stdin 不能使 Timeout 失效。
package pluginrunner

import (
	"fmt"
	"time"
)

func executeLegacyPlugin(cfg ExecConfig, action ActionRequest) (*ExecResult, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultExecTimeout
	}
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
	proc, deadline, err := startPluginProcessBounded(cfg, action, false, cfg.Timeout+executeOuterGrace)
	if err != nil {
		return nil, err
	}
	defer proc.finish()

	sessionToken, err := GenerateSessionToken()
	if err != nil {
		return nil, fmt.Errorf("executor: session_token crypto/rand 失败（fail-closed）: %w", err)
	}
	resultCh := make(chan *ExecResult, 1)
	errCh := make(chan error, 1)
	go readStdout(proc.stdout, resultCh, errCh, sessionToken)

	writeDone := make(chan error, 1)
	go func() {
		if err := writeJSON(proc.stdin, map[string]interface{}{
			"type": "init", "protocol_version": "v2.0-two-line-hmac", "session_token": sessionToken,
			"capabilities": action.RequiredCapabilities, "workspace": cfg.WorkDir, "tmp": cfg.TmpDir,
		}); err != nil {
			writeDone <- fmt.Errorf("executor: init message write failed: %w", err)
			return
		}
		if err := writeJSON(proc.stdin, map[string]interface{}{
			"type": "execute", "action_id": action.ActionID, "action_type": action.ActionType,
			"target": action.Target, "params": action.Params, "timeout_ms": cfg.Timeout.Milliseconds(),
		}); err != nil {
			writeDone <- fmt.Errorf("executor: execute message write failed: %w", err)
			return
		}
		writeDone <- nil
	}()

	outerTimer := time.NewTimer(time.Until(deadline))
	defer outerTimer.Stop()
	var writeCh <-chan error = writeDone
	var result *ExecResult
	for result == nil {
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
				return nil, fmt.Errorf("executor: action_id mismatch: plugin returned %q for request %q", r.ActionID, action.ActionID)
			}
			result = r
		case e := <-errCh:
			if e == nil {
				e = fmt.Errorf("unknown ipc error")
			}
			return nil, fmt.Errorf("executor: %w", e)
		case <-outerTimer.C:
			proc.abort()
			return nil, fmt.Errorf("executor: timeout (%v)", cfg.Timeout)
		}
	}

	closePluginInputBounded(proc, sessionToken, false)
	if err := finalizePluginProcess(proc, shutdownWaitBound, 3*time.Second); err != nil {
		return nil, err
	}
	result.DurationMs = int(time.Since(startTime).Milliseconds())
	return result, nil
}
