// 重启/停止端点诚实语义契约测试（P4 honest restart）。
//
// 契约：
//   - POST /api/system/restart 不支持自动重启：MUST 返回 HTTP 501，
//     error.code="RESTART_NOT_SUPPORTED"，error.message 含“不支持自动重启”，
//     MUST NOT 调用 shutdown hook，MUST NOT 停止当前进程或破坏健康状态与既有 Goal。
//   - POST /api/system/stop 保持原有优雅停机语义：HTTP 202 {"status":"stopping"} 并调用 shutdown hook。
package daemon_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/daemon"
	goalErr "github.com/goalos/goalos/pkg/errors"
)

func restartTestHealth(t *testing.T, h *daemon.Handler) (int, string, float64) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.HandleHealth(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var body struct {
		Status string  `json:"status"`
		PID    float64 `json:"pid"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health response not valid JSON: %v (body=%q)", err, rec.Body.String())
	}
	return rec.Code, body.Status, body.PID
}

func assertRestart501Contract(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("restart HTTP status = %d, want 501 Not Implemented (body=%q)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("restart Content-Type = %q, want application/json", ct)
	}
	var errResp goalErr.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Errorf("restart error body is not standard ErrorResponse JSON: %v (body=%q)", err, rec.Body.String())
	} else {
		if string(errResp.Error.Code) != "RESTART_NOT_SUPPORTED" {
			t.Errorf("restart error.code = %q, want %q", string(errResp.Error.Code), "RESTART_NOT_SUPPORTED")
		}
		if !strings.Contains(errResp.Error.Message, "不支持自动重启") {
			t.Errorf("restart error.message = %q, want clear Chinese containing %q", errResp.Error.Message, "不支持自动重启")
		}
	}
	if strings.Contains(rec.Body.String(), "restarting") {
		t.Errorf("restart body claims restarting: %q", rec.Body.String())
	}
}

func TestHandleDaemonRestart_Returns501WithoutShutdown(t *testing.T) {
	h := daemon.NewHandler()
	h.SetStartTime(time.Now().Add(-time.Minute))
	var hookCalls atomic.Int32
	h.SetShutdownHook(func() { hookCalls.Add(1) })

	// 预置既有 Goal，验证 restart 拒绝后状态保留。
	createRec := httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/api/goals", strings.NewReader(`{"goal":"restart 前置状态保留验证"}`))
	createReq.Header.Set("Content-Type", "application/json")
	h.HandleCreateGoal(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("seed goal status = %d, want 201 (body=%q)", createRec.Code, createRec.Body.String())
	}
	var created map[string]interface{}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode seed goal: %v", err)
	}
	goalID, _ := created["goal_id"].(string)
	if goalID == "" {
		t.Fatalf("seed goal_id missing: %v", created)
	}

	beforeCode, beforeStatus, beforePID := restartTestHealth(t, h)
	if beforeCode != http.StatusOK || beforeStatus != "ok" {
		t.Fatalf("pre-restart health = (%d, %q), want (200, ok)", beforeCode, beforeStatus)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		rec := httptest.NewRecorder()
		h.HandleDaemonRestart(rec, httptest.NewRequest(http.MethodPost, "/api/system/restart", nil))
		assertRestart501Contract(t, rec)
		if got := hookCalls.Load(); got != 0 {
			t.Errorf("attempt %d: restart invoked onShutdown hook %d times, want 0", attempt, got)
		}
	}

	// 当前 daemon 必须保持健康、PID 未变、既有 Goal 仍在且未被改写状态。
	afterCode, afterStatus, afterPID := restartTestHealth(t, h)
	if afterCode != http.StatusOK || afterStatus != "ok" {
		t.Errorf("post-restart health = (%d, %q), want (200, ok)", afterCode, afterStatus)
	}
	if afterPID != beforePID {
		t.Errorf("health pid changed across rejected restart: before=%v after=%v", beforePID, afterPID)
	}

	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/api/goals/"+goalID, nil)
	getReq.SetPathValue("id", goalID)
	h.HandleGetGoal(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Errorf("existing goal lost after rejected restart: status=%d body=%q", getRec.Code, getRec.Body.String())
	} else {
		var g daemon.GoalRecord
		if err := json.Unmarshal(getRec.Body.Bytes(), &g); err != nil {
			t.Errorf("decode existing goal after restart: %v", err)
		} else if g.ID != goalID || g.Status != "created" {
			t.Errorf("existing goal mutated by rejected restart: got id=%q status=%q, want id=%q status=%q", g.ID, g.Status, goalID, "created")
		}
	}

	// 对照正例：同一 Handler 上 stop 仍触发优雅停机回调（防止把 stop 一并改坏）。
	stopRec := httptest.NewRecorder()
	h.HandleDaemonStop(stopRec, httptest.NewRequest(http.MethodPost, "/api/system/stop", nil))
	if stopRec.Code != http.StatusAccepted || !strings.Contains(stopRec.Body.String(), "stopping") {
		t.Errorf("stop contract changed: status=%d body=%q, want 202 stopping", stopRec.Code, stopRec.Body.String())
	}
	if got := hookCalls.Load(); got != 1 {
		t.Errorf("stop onShutdown calls = %d, want 1 (restart must add 0, stop must add 1)", got)
	}
}

func TestHandleDaemonRestart_WithoutHookStill501AndStopSafe(t *testing.T) {
	h := daemon.NewHandler() // 未 SetShutdownHook：onShutdown == nil

	rec := httptest.NewRecorder()
	h.HandleDaemonRestart(rec, httptest.NewRequest(http.MethodPost, "/api/system/restart", nil))
	assertRestart501Contract(t, rec)

	stopRec := httptest.NewRecorder()
	h.HandleDaemonStop(stopRec, httptest.NewRequest(http.MethodPost, "/api/system/stop", nil))
	if stopRec.Code != http.StatusAccepted || !strings.Contains(stopRec.Body.String(), "stopping") {
		t.Errorf("stop without hook = %d %q, want 202 stopping", stopRec.Code, stopRec.Body.String())
	}
}

func TestHandleDaemonRestart_ConcurrentCallsNeverShutdown(t *testing.T) {
	h := daemon.NewHandler()
	var hookCalls atomic.Int32
	h.SetShutdownHook(func() { hookCalls.Add(1) })

	const workers = 8
	const perWorker = 5
	codes := make([]int, workers*perWorker)
	bodyErrs := make([]string, workers*perWorker)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				idx := w*perWorker + j
				rec := httptest.NewRecorder()
				h.HandleDaemonRestart(rec, httptest.NewRequest(http.MethodPost, "/api/system/restart", nil))
				codes[idx] = rec.Code
				var errResp goalErr.ErrorResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
					bodyErrs[idx] = err.Error()
					continue
				}
				if string(errResp.Error.Code) != "RESTART_NOT_SUPPORTED" || !strings.Contains(errResp.Error.Message, "不支持自动重启") {
					bodyErrs[idx] = fmt.Sprintf("unexpected body %s", rec.Body.String())
				}
			}
		}(w)
	}
	wg.Wait()

	for i := range codes {
		if codes[i] != http.StatusNotImplemented || bodyErrs[i] != "" {
			t.Errorf("concurrent restart[%d]: status=%d bodyErr=%q", i, codes[i], bodyErrs[i])
		}
	}
	if got := hookCalls.Load(); got != 0 {
		t.Errorf("concurrent restart hook calls = %d, want 0", got)
	}
	healthCode, healthStatus, _ := restartTestHealth(t, h)
	if healthCode != http.StatusOK || healthStatus != "ok" {
		t.Errorf("health after concurrent restart = (%d, %q), want (200, ok)", healthCode, healthStatus)
	}
}
