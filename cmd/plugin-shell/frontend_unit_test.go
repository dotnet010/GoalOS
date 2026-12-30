package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/pkg/seccomp"
)

type mockExitSignal struct{ code int }

type frontendMockResult struct {
	exitCode       int
	exited         bool
	frames         []map[string]interface{}
	rawFrames      [][]byte
	order          []string
	closeCalls     int
	workerRequests []workerRequest
	workerSpawned  bool
}

// runFrontendMock 在单 goroutine 内以同步队列驱动 bootstrapFrontend（exitProcess 通过 panic/recover 模拟进程退出）。
func runFrontendMock(
	t *testing.T,
	token string,
	profile *seccomp.Profile,
	sandboxOK bool,
	followups [][]byte,
	workerFn func(req workerRequest) (workerResponse, bool), // bool=false 表示 worker 不发响应直接 EOF
	applyErr error,
) (res frontendMockResult) {
	t.Helper()
	initJSON, err := json.Marshal(map[string]interface{}{
		"type": "init", "protocol_version": "v2.0-two-line-hmac",
		"session_token": token, "seccomp_profile": profile,
		"workspace": `C:\ws-test`, "tmp": `C:\tmp-test`,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := [][]byte{initJSON}
	for _, f := range followups {
		for _, l := range strings.Split(string(f), "\n") {
			if l != "" {
				lines = append(lines, []byte(l))
			}
		}
	}
	idx := 0
	var wQueue [][]byte

	tr := frontendTransport{
		readDaemonLine: func(maxBytes int) ([]byte, error) {
			if idx >= len(lines) {
				return nil, io.EOF
			}
			b := lines[idx]
			idx++
			if len(b) > maxBytes {
				return nil, errors.New("line too large")
			}
			return append([]byte(nil), b...), nil
		},
		writeDaemon: func(b []byte) error {
			res.rawFrames = append(res.rawFrames, append([]byte(nil), b...))
			return nil
		},
		applySeccomp: func(p *seccomp.Profile) error {
			res.order = append(res.order, "apply_seccomp")
			return applyErr
		},
		exitProcess: func(code int) {
			panic(mockExitSignal{code: code})
		},
	}
	core := &frontendCore{
		tr: tr,
		attestFn: func() (string, bool, string) {
			return "bwrap", sandboxOK, "mock unit sandbox"
		},
	}

	defer func() {
		if r := recover(); r != nil {
			me, ok := r.(mockExitSignal)
			if !ok {
				panic(r)
			}
			res.exitCode = me.code
			res.exited = true
		}
		// 解析所有帧并验签。
		for _, raw := range res.rawFrames {
			s := string(raw)
			parts := strings.Split(s, "\n")
			if len(parts) != 3 || parts[2] != "" || len(parts[0]) != 64 {
				t.Errorf("输出非精确两行协议（sig\\njson\\n）: %q", s)
				continue
			}
			if computeHMAC([]byte(parts[1]), token) != parts[0] {
				t.Errorf("输出帧 HMAC 验签失败: %s", s)
			}
			var m map[string]interface{}
			if err := json.Unmarshal([]byte(parts[1]), &m); err != nil {
				t.Errorf("输出帧 JSON 非法: %v", err)
			} else {
				if _, hasHMAC := m["hmac"]; hasHMAC {
					t.Errorf("JSON payload 内不得含 hmac 字段: %s", parts[1])
				}
				res.frames = append(res.frames, m)
			}
		}
	}()

	firstLine, err := tr.readDaemonLine(maxIncomingLineBytes)
	if err != nil {
		t.Fatalf("mock 读取首行 init 失败: %v", err)
	}
	bootstrapFrontend(core, firstLine, func() (workerAttachments, error) {
		res.order = append(res.order, "attach_worker")
		res.workerSpawned = true
		return workerAttachments{
			writeWorker: func(b []byte) error {
				var req workerRequest
				if err := json.Unmarshal(b, &req); err != nil {
					return err
				}
				res.workerRequests = append(res.workerRequests, req)
				if workerFn == nil {
					wr := workerResponse{ActionID: req.ActionID, Status: "success", Output: "mock-out"}
					wb, _ := json.Marshal(wr)
					wQueue = append(wQueue, wb)
					return nil
				}
				wr, sendResp := workerFn(req)
				if sendResp {
					wb, err := json.Marshal(wr)
					if err != nil {
						return err
					}
					wQueue = append(wQueue, wb)
				}
				return nil
			},
			readWorkerLine: func(maxBytes int) ([]byte, error) {
				if len(wQueue) == 0 {
					return nil, io.EOF
				}
				b := wQueue[0]
				wQueue = wQueue[1:]
				return b, nil
			},
			closeWorker: func() {
				res.closeCalls++
			},
		}, nil
	})
	return res
}

func signedJSONForTest(t *testing.T, token string, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(computeHMAC(b, token) + "\n" + string(b) + "\n")
}

// TestBootstrapFrontend_WorkerBeforeSeccompAndSignedExec — layer: contract, lane: routine。
func TestBootstrapFrontend_WorkerBeforeSeccompAndSignedExec(t *testing.T) {
	token := "unit-frontend-token-0123456789"
	res := runFrontendMock(t, token, seccomp.Default(), true, [][]byte{
		signedJSONForTest(t, token, map[string]interface{}{
			"type": "execute", "action_id": "act-1", "action_type": "shell.execute", "target": "echo hi  there", "timeout_ms": 3000,
		}),
		signedJSONForTest(t, token, map[string]interface{}{"type": "shutdown"}),
	}, nil, nil)

	if !res.exited || res.exitCode != 0 {
		t.Fatalf("shutdown 应触发 exit(0): %+v", res)
	}
	if len(res.order) < 2 || res.order[0] != "attach_worker" || res.order[1] != "apply_seccomp" {
		t.Fatalf("顺序契约被破坏：worker 必须在 seccomp Apply 之前拉起: order=%v", res.order)
	}
	if len(res.workerRequests) != 1 || res.workerRequests[0].Command != "echo hi  there" || res.workerRequests[0].ActionID != "act-1" {
		t.Fatalf("worker 请求命令未原样经 JSON 送达: %+v", res.workerRequests)
	}
	if len(res.frames) != 1 || res.frames[0]["type"] != "result" || res.frames[0]["action_id"] != "act-1" || res.frames[0]["status"] != "success" {
		t.Fatalf("daemon 收到的签名 result 不符: %+v", res.frames)
	}
	if res.closeCalls != 1 {
		t.Fatalf("shutdown 应关闭 worker 管道恰好一次: %d", res.closeCalls)
	}
}

// TestBootstrapFrontend_ApplyFailureFailClosed — layer: contract, lane: routine。
func TestBootstrapFrontend_ApplyFailureFailClosed(t *testing.T) {
	token := "unit-seccomp-fail-token"
	res := runFrontendMock(t, token, seccomp.Default(), true, [][]byte{
		signedJSONForTest(t, token, map[string]interface{}{
			"type": "execute", "action_id": "must-not-run", "action_type": "shell.execute", "target": "echo pwned > pwned.txt",
		}),
	}, nil, errors.New("injected seccomp bpf load failure"))

	if !res.exited || res.exitCode == 0 {
		t.Fatalf("Apply 失败必须非零退出（fail-closed），实际 exited=%v code=%d", res.exited, res.exitCode)
	}
	if len(res.workerRequests) != 0 {
		t.Fatalf("Apply 失败后竟有 execute 被下发给 worker（继续开放！）: %+v", res.workerRequests)
	}
	if len(res.frames) != 1 || res.frames[0]["type"] != "error" || res.frames[0]["code"] != "seccomp_apply_failed" {
		t.Fatalf("Apply 失败必须输出签名的 seccomp_apply_failed error: %+v", res.frames)
	}
	if res.closeCalls != 1 {
		t.Fatalf("Apply 失败退出前必须关闭 worker 管道: closeCalls=%d", res.closeCalls)
	}
}

// TestFrontend_UnsignedAndBadHMACRejected — layer: contract, lane: routine。
func TestFrontend_UnsignedAndBadHMACRejected(t *testing.T) {
	token := "unit-auth-token"
	unsigned := []byte(`{"type":"execute","action_id":"u1","action_type":"shell.execute","target":"touch u1"}`)
	badPayload := []byte(`{"type":"execute","action_id":"b1","action_type":"shell.execute","target":"touch b1"}`)
	badHMAC := computeHMAC(badPayload, "attacker-token") + "\n" + string(badPayload)
	goodShutdown := signedJSONForTest(t, token, map[string]interface{}{"type": "shutdown"})

	res := runFrontendMock(t, token, seccomp.Default(), true, [][]byte{unsigned, []byte(badHMAC), goodShutdown}, nil, nil)
	if !res.exited || res.exitCode != 0 {
		t.Fatalf("干净 shutdown 应退出 0: %+v", res)
	}
	if len(res.workerRequests) != 0 {
		t.Fatalf("未签名/坏 HMAC execute 进入了 worker（命令未执行断言失败）: %+v", res.workerRequests)
	}
	if len(res.frames) != 2 {
		t.Fatalf("期望两条拒绝 error 帧: %+v", res.frames)
	}
	for _, m := range res.frames {
		if m["type"] != "error" || m["code"] != "ipc_security_violation" {
			t.Fatalf("期望 ipc_security_violation error: %v", m)
		}
	}
}

// TestFrontend_WorkerEOFAndActionIDMismatchFailPromptly — layer: contract, lane: routine。
func TestFrontend_WorkerEOFAndActionIDMismatchFailPromptly(t *testing.T) {
	token := "unit-worker-fail-token"
	followups := [][]byte{
		signedJSONForTest(t, token, map[string]interface{}{"type": "execute", "action_id": "a-ok", "action_type": "shell.execute", "target": "x"}),
	}

	// 子例 1：worker EOF（worker 崩溃/被杀）——立即回签名 worker_exited 并非零退出（<1s，不 30s 挂起）。
	start := time.Now()
	r1 := runFrontendMock(t, token, seccomp.Default(), true, followups,
		func(req workerRequest) (workerResponse, bool) { return workerResponse{}, false }, nil)
	if time.Since(start) > time.Second {
		t.Fatalf("worker EOF 处理超过 1s（不应挂起）: %v", time.Since(start))
	}
	if !r1.exited || r1.exitCode == 0 || len(r1.frames) != 1 || r1.frames[0]["code"] != "worker_exited" {
		t.Fatalf("worker EOF 应签名 worker_exited 并非零退出: %+v", r1)
	}

	// 子例 2：worker 返回其他 action_id——拒绝并 fail-closed 退出。
	r2 := runFrontendMock(t, token, seccomp.Default(), true, followups,
		func(req workerRequest) (workerResponse, bool) {
			return workerResponse{ActionID: "stale-other", Status: "success", Output: "wrong"}, true
		}, nil)
	if !r2.exited || r2.exitCode == 0 {
		t.Fatalf("worker action_id 不匹配必须非零退出: %+v", r2)
	}
	if len(r2.frames) != 1 || r2.frames[0]["code"] != "ipc_security_violation" {
		t.Fatalf("worker action_id 不匹配应发签名 ipc_security_violation error: %+v", r2.frames)
	}
	for _, m := range r2.frames {
		if m["status"] == "success" {
			t.Fatalf("action_id 不匹配不得向 daemon 发送 success result")
		}
	}
}

// TestFrontend_OutsideSandboxRefusesShellWithValidProtocol — layer: contract, lane: routine。
// 模拟 check-plugin-protocol.sh 直接裸跑二进制（非沙箱）场景：前两行输出必须是 64hex HMAC + 合法无 hmac 字段 JSON，
// 且绝不在沙箱外执行 shell。
func TestFrontend_OutsideSandboxRefusesShellWithValidProtocol(t *testing.T) {
	token := "test123"
	plainExec := []byte(`{"type":"execute","action_id":"test","action_type":"shell.execute","target":"echo ok","params":{},"timeout_ms":3000}`)
	plainShutdown := []byte(`{"type":"shutdown","reason":"completed"}`)
	res := runFrontendMock(t, token, nil, false, [][]byte{plainExec, plainShutdown}, nil, nil)

	if !res.exited || res.exitCode != 0 {
		t.Fatalf("裸跑拒绝 shell 后 shutdown 应 exit 0: %+v", res)
	}
	if res.workerSpawned || len(res.workerRequests) != 0 {
		t.Fatalf("非沙箱模式竟拉起 worker 或执行命令: spawned=%v reqs=%v", res.workerSpawned, res.workerRequests)
	}
	if len(res.frames) != 1 || res.frames[0]["type"] != "result" {
		t.Fatalf("非沙箱 execute 应返回两行 HMAC result（含 status=failure）: %+v", res.frames)
	}
	m := res.frames[0]
	if m["status"] != "failure" || !strings.Contains(fmt.Sprint(m["error"]), "sandbox_required") {
		t.Fatalf("期望 sandbox_required failure: %v", m)
	}
	for _, raw := range res.rawFrames {
		lines := strings.Split(string(raw), "\n")
		if len(lines[0]) != 64 || len(lines[1]) >= 65536 {
			t.Fatalf("帧首行非 64hex 或行超 64KiB: %v", lines)
		}
	}
}

// TestFrontend_RejectsNonShellActionTypes — layer: contract, lane: routine。
// 治理边界：fs.read/fs.write 等低风险动作不得被 plugin-shell 当成 shell 命令执行。
func TestFrontend_RejectsNonShellActionTypes(t *testing.T) {
	for _, actionType := range []string{"fs.read", "fs.write", "fs.create_dir", "fs.list", "shell.append", "web.search"} {
		t.Run(actionType, func(t *testing.T) {
			token := "unit-action-type-allowlist"
			res := runFrontendMock(t, token, seccomp.Default(), true, [][]byte{
				signedJSONForTest(t, token, map[string]interface{}{
					"type": "execute", "action_id": "forbidden-" + actionType,
					"action_type": actionType, "target": "touch governance-bypass",
				}),
				signedJSONForTest(t, token, map[string]interface{}{"type": "shutdown"}),
			}, nil, nil)
			if len(res.workerRequests) != 0 {
				t.Fatalf("%s 被错误下发为 shell 命令: %+v", actionType, res.workerRequests)
			}
			if len(res.frames) != 1 {
				t.Fatalf("%s 应恰好返回一个失败 result: %+v", actionType, res.frames)
			}
			frame := res.frames[0]
			if frame["type"] != "result" || frame["status"] != "failure" || !strings.Contains(fmt.Sprint(frame["error"]), "unsupported action type") {
				t.Fatalf("%s 拒绝结果不符合旧协议契约: %+v", actionType, frame)
			}
		})
	}
}
