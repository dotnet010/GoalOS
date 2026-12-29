package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/daemon"
)

func TestDaemonShutdownContext_HTTPStopAndRestartCancelMainWait(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler func(*daemon.Handler, http.ResponseWriter, *http.Request)
		want    string
	}{
		{name: "stop", handler: (*daemon.Handler).HandleDaemonStop, want: "stopping"},
		{name: "restart", handler: (*daemon.Handler).HandleDaemonRestart, want: "restarting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := daemon.NewHandler()
			ctx, stop := newDaemonShutdownContext(api)
			t.Cleanup(stop)
			recorder := httptest.NewRecorder()
			tc.handler(api, recorder, httptest.NewRequest(http.MethodPost, "/api/system/"+tc.name, nil))
			if recorder.Code != http.StatusAccepted {
				t.Fatalf("HTTP status=%d, want 202", recorder.Code)
			}
			if body := recorder.Body.String(); !strings.Contains(body, tc.want) {
				t.Errorf("response body=%q, want status %q", body, tc.want)
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				t.Fatal("HTTP shutdown hook did not cancel the main wait context")
			}
			// stop is idempotent: deferred cleanup and repeated HTTP requests are safe.
			stop()
		})
	}
}
