package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/config"
	"github.com/goalos/goalos/internal/daemon"
	"github.com/goalos/goalos/internal/eventbus"
	goalErr "github.com/goalos/goalos/pkg/errors"
)

func TestDaemonShutdownContext_HTTPStopCancelsMainWait(t *testing.T) {
	api := daemon.NewHandler()
	ctx, stop := newDaemonShutdownContext(api)
	t.Cleanup(stop)

	recorder := httptest.NewRecorder()
	api.HandleDaemonStop(recorder, httptest.NewRequest(http.MethodPost, "/api/system/stop", nil))
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("HTTP stop status=%d, want 202", recorder.Code)
	}
	if body := recorder.Body.String(); !strings.Contains(body, "stopping") {
		t.Errorf("stop response body=%q, want status %q", body, "stopping")
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("HTTP stop hook did not cancel the main wait context")
	}
	// stop is idempotent: deferred cleanup and repeated HTTP requests are safe.
	stop()
	repeat := httptest.NewRecorder()
	api.HandleDaemonStop(repeat, httptest.NewRequest(http.MethodPost, "/api/system/stop", nil))
	if repeat.Code != http.StatusAccepted {
		t.Errorf("repeated HTTP stop status=%d, want 202", repeat.Code)
	}
	stop()
}

func TestDaemonShutdownContext_HTTPRestartKeepsMainWaitAndDaemonHealthy(t *testing.T) {
	api := daemon.NewHandler()
	api.SetStartTime(time.Now())
	ctx, stop := newDaemonShutdownContext(api)
	t.Cleanup(stop)

	bus := eventbus.New()
	t.Cleanup(bus.Shutdown)
	mux := buildHTTPMux(api, daemon.NewSSEManager(), config.Default(), bus, nil, t.TempDir())

	assertShutdownMuxHealth := func(label string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: /api/health status=%d, want 200", label, rec.Code)
			return
		}
		var health struct {
			Status string `json:"status"`
			PID    int    `json:"pid"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
			t.Errorf("%s: decode /api/health: %v", label, err)
			return
		}
		if health.Status != "ok" || health.PID <= 0 {
			t.Errorf("%s: /api/health body status=%q pid=%d, want ok and positive pid", label, health.Status, health.PID)
		}
	}

	assertShutdownMuxHealth("before restart")

	restartRec := httptest.NewRecorder()
	mux.ServeHTTP(restartRec, httptest.NewRequest(http.MethodPost, "/api/system/restart", nil))
	if restartRec.Code != http.StatusNotImplemented {
		t.Errorf("restart HTTP status=%d, want 501 (body=%q)", restartRec.Code, restartRec.Body.String())
	}
	var errResp goalErr.ErrorResponse
	if err := json.Unmarshal(restartRec.Body.Bytes(), &errResp); err != nil {
		t.Errorf("restart body not ErrorResponse JSON: %v (body=%q)", err, restartRec.Body.String())
	} else {
		if string(errResp.Error.Code) != "RESTART_NOT_SUPPORTED" {
			t.Errorf("restart error.code=%q, want RESTART_NOT_SUPPORTED", errResp.Error.Code)
		}
		if !strings.Contains(errResp.Error.Message, "不支持自动重启") {
			t.Errorf("restart error.message=%q, want containing 不支持自动重启", errResp.Error.Message)
		}
	}

	// 主等待 context 不得因 restart 被取消（立即检查 + 短窗口观察异步取消回归）。
	select {
	case <-ctx.Done():
		t.Error("HTTP restart cancelled main wait context; daemon must keep running")
	default:
	}
	select {
	case <-ctx.Done():
		t.Error("HTTP restart asynchronously cancelled main wait context")
	case <-time.After(50 * time.Millisecond):
	}
	assertShutdownMuxHealth("after rejected restart")

	select {
	case <-ctx.Done():
		t.Fatal("main wait context closed after health check following rejected restart")
	default:
	}

	// 同一 handler / 同一 main wait context 上 stop 仍保持优雅停机（不削弱 stop 断言）。
	stopRec := httptest.NewRecorder()
	mux.ServeHTTP(stopRec, httptest.NewRequest(http.MethodPost, "/api/system/stop", nil))
	if stopRec.Code != http.StatusAccepted || !strings.Contains(stopRec.Body.String(), "stopping") {
		t.Errorf("stop after restart status=%d body=%q, want 202 stopping", stopRec.Code, stopRec.Body.String())
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("HTTP stop after rejected restart did not cancel main wait context")
	}
	stop()
}
