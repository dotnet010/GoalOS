package ignitionkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/goalos/goalos/internal/llm"
)

type fakeLiveHealthT struct {
	skipped  bool
	fatal    string
	errors   []string
	cleanups []func()
}

func (f *fakeLiveHealthT) Helper()           {}
func (f *fakeLiveHealthT) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }
func (f *fakeLiveHealthT) Errorf(format string, args ...interface{}) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}
func (f *fakeLiveHealthT) Fatalf(format string, args ...interface{}) {
	f.fatal = fmt.Sprintf(format, args...)
}
func (f *fakeLiveHealthT) Skipf(format string, args ...interface{}) {
	f.skipped = true
}

type liveHealthFixture struct {
	sizeVRAM        int64
	size            int64
	tokensPerSecond float64
	promptEvalCount int64
	numCtx          int64
	psDigest        string
	omitPromptCount bool

	mu                sync.Mutex
	chatRequests      int
	throughputRequest map[string]interface{}
	businessRequests  int
}

func (f *liveHealthFixture) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0.40.12-test"}`))
		case "/api/tags":
			_, _ = fmt.Fprintf(w, `{"models":[{"name":"qwen3.8:latest","model":"qwen3.8:latest","digest":"test-digest","details":{"context_length":%d}}]}`, f.numCtx)
		case "/api/ps":
			psDigest := f.psDigest
			if psDigest == "" {
				psDigest = "test-digest"
			}
			_, _ = fmt.Fprintf(w, `{"models":[{"name":"qwen3.8:latest","model":"qwen3.8:latest","size":%d,"size_vram":%d,"digest":%q,"expires_at":"2026-10-30T00:00:00Z","context_length":%d,"processor":"100%% GPU","runner":"llamacpp"}]}`, f.size, f.sizeVRAM, psDigest, f.numCtx)
		case "/api/chat":
			var request map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("解码健康请求: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.chatRequests++
			options, _ := request["options"].(map[string]interface{})
			numPredict, _ := options["num_predict"].(float64)
			if int(numPredict) == LiveHealthProbeNumPredict {
				f.throughputRequest = request
			}
			f.mu.Unlock()
			evalCount := int64(numPredict)
			evalDuration := int64(1_000_000_000)
			if evalCount > 0 && f.tokensPerSecond > 0 {
				evalDuration = int64(float64(evalCount) / f.tokensPerSecond * 1_000_000_000)
			}
			if f.omitPromptCount {
				_, _ = fmt.Fprintf(w, `{"done":true,"eval_count":%d,"eval_duration":%d,"message":{"role":"assistant","content":"OK"}}`, evalCount, evalDuration)
				return
			}
			_, _ = fmt.Fprintf(w, `{"done":true,"prompt_eval_count":%d,"eval_count":%d,"eval_duration":%d,"message":{"role":"assistant","content":"OK"}}`, f.promptEvalCount, evalCount, evalDuration)
		default:
			f.mu.Lock()
			f.businessRequests++
			f.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"unexpected business request"}`))
		}
	}))
}

func healthyLiveHealthFixture() *liveHealthFixture {
	return &liveHealthFixture{size: 1000, sizeVRAM: 1000, tokensPerSecond: 50, promptEvalCount: 8, numCtx: 1000}
}

func runFakeLiveHealthGate(t *testing.T, fixture *liveHealthFixture, nvidia string, nvidiaErr error, lockHeld bool) (*Pack, LiveHealthReport, *fakeLiveHealthT) {
	t.Helper()
	server := fixture.server(t)
	t.Cleanup(server.Close)
	pack := newContractPack(t)
	lockPath := filepath.Join(t.TempDir(), "live.lock")
	if lockHeld {
		if err := os.WriteFile(lockPath, []byte("pid=other run_id=other"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fakeT := &fakeLiveHealthT{}
	report := RequireOllamaHealthy(fakeT, pack, LiveHealthConfig{
		BaseURL: server.URL, Model: "qwen3.8", HTTPClient: server.Client(), lockPath: lockPath,
		commandRunner: func(context.Context, string, ...string) ([]byte, error) {
			return []byte(nvidia), nvidiaErr
		},
	})
	if fakeT.fatal != "" {
		t.Fatalf("健康门意外 Fatal: %s", fakeT.fatal)
	}
	return pack, report, fakeT
}

func TestLiveHealthGate_RejectsAndAcceptsBothSides(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(*liveHealthFixture)
		nvidia      string
		nvidiaErr   error
		lockHeld    bool
		wantPass    bool
		wantChats   int
		wantFailure string
	}{
		{name: "GPU resident and high throughput passes", nvidia: "123, ollama.exe, 900", wantPass: true, wantChats: 2},
		{name: "zero VRAM skips even with high throughput", mutate: func(f *liveHealthFixture) { f.sizeVRAM = 0 }, nvidia: "123, ollama.exe, 900", wantFailure: "VRAM 驻留", wantChats: 2},
		{name: "partial VRAM below placeholder ratio skips", mutate: func(f *liveHealthFixture) { f.sizeVRAM = 500 }, nvidia: "123, ollama.exe, 500", wantFailure: "VRAM 驻留", wantChats: 2},
		{name: "GPU resident low throughput skips", mutate: func(f *liveHealthFixture) { f.tokensPerSecond = 2 }, nvidia: "123, ollama.exe, 900", wantFailure: "生成吞吐", wantChats: 2},
		{name: "available nvidia without Ollama process skips", nvidia: "123, other.exe, 900", wantFailure: "nvidia-smi", wantChats: 2},
		{name: "prompt above ninety percent skips", mutate: func(f *liveHealthFixture) { f.promptEvalCount = 901 }, nvidia: "123, ollama.exe, 900", wantFailure: "上下文预算", wantChats: 2},
		{name: "missing prompt eval count skips", mutate: func(f *liveHealthFixture) { f.omitPromptCount = true }, nvidia: "123, ollama.exe, 900", wantFailure: "上下文预算", wantChats: 2},
		{name: "loaded digest mismatch skips", mutate: func(f *liveHealthFixture) { f.psDigest = "different-digest" }, nvidia: "123, ollama.exe, 900", wantFailure: "digest 不一致", wantChats: 2},
		{name: "held lock skips before any inference", nvidia: "123, ollama.exe, 900", lockHeld: true, wantFailure: "独占锁", wantChats: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture := healthyLiveHealthFixture()
			if tc.mutate != nil {
				tc.mutate(fixture)
			}
			pack, report, fakeT := runFakeLiveHealthGate(t, fixture, tc.nvidia, tc.nvidiaErr, tc.lockHeld)
			for _, cleanup := range fakeT.cleanups {
				cleanup()
			}
			if report.Passed() != tc.wantPass || fakeT.skipped == tc.wantPass {
				t.Fatalf("pass=%t skipped=%t，期望 pass=%t；report=%+v", report.Passed(), fakeT.skipped, tc.wantPass, report)
			}
			if report.Thresholds.Basis != "placeholder_pending_healthy_T_needed" {
				t.Fatalf("占位阈值依据被改写: %s", report.Thresholds.Basis)
			}
			fixture.mu.Lock()
			chats := fixture.chatRequests
			business := fixture.businessRequests
			throughputRequest := fixture.throughputRequest
			fixture.mu.Unlock()
			if chats != tc.wantChats || business != 0 {
				t.Fatalf("健康请求=%d（期望 %d），业务请求=%d（必须 0）", chats, tc.wantChats, business)
			}
			if tc.wantFailure != "" && !strings.Contains(strings.Join(report.Failures, "\n"), tc.wantFailure) {
				t.Fatalf("失败原因 %q 未命中 %q", report.Failures, tc.wantFailure)
			}
			if !tc.wantPass {
				for _, name := range []string{LiveHealthGateFile, "run-invalid.json", manifestName} {
					if _, err := os.Stat(pack.EvidencePath(name)); err != nil {
						t.Errorf("环境 SKIP 缺封存证据 %s: %v", name, err)
					}
				}
			} else {
				if report.ModelDigest != "test-digest" || report.NumCtx != 1000 || report.Throughput.EvalTokensPerSecond < 10 {
					t.Fatalf("健康元数据/吞吐未记录: %+v", report)
				}
				if throughputRequest == nil || throughputRequest["stream"] != false {
					t.Fatalf("64-token 原生非流式请求未记录: %+v", throughputRequest)
				}
				opened, err := Open(pack.RunDir)
				if err != nil || !opened.LiveHealthPassed() {
					t.Fatalf("子进程 Open 未继承健康上下文: passed=%t err=%v", opened != nil && opened.LiveHealthPassed(), err)
				}
			}
		})
	}
}

func TestLiveHealthGate_NvidiaUnavailableDoesNotInventZeroVRAM(t *testing.T) {
	fixture := healthyLiveHealthFixture()
	_, report, fakeT := runFakeLiveHealthGate(t, fixture, "permission denied", fmt.Errorf("exit status 4"), false)
	for _, cleanup := range fakeT.cleanups {
		cleanup()
	}
	if !report.Passed() || report.Nvidia.Status != "UNAVAILABLE" || report.VRAMRatio != 1 {
		t.Fatalf("nvidia-smi 不可用应只标记无法核对，不得伪造 size_vram=0: %+v", report)
	}
}

func TestContextUsage_NinetyPercentBoundary(t *testing.T) {
	at := int64(900)
	above := int64(901)
	if contextUsage(1000, &at, "test").RedAbove90Percent {
		t.Fatal("恰好 90% 不属于‘超过 90%’")
	}
	if !contextUsage(1000, &above, "test").RedAbove90Percent {
		t.Fatal("超过 90% 必须标红")
	}
}

type contextRecorderClient struct{ response *llm.ChatResponse }

func (c contextRecorderClient) Chat(context.Context, *llm.ChatRequest) (*llm.ChatResponse, error) {
	return c.response, nil
}
func (c contextRecorderClient) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	return nil, fmt.Errorf("not implemented")
}

func TestLLMRecorder_ContextUsageFailClosed(t *testing.T) {
	pack := newContractPack(t)
	pack.markLiveHealthRequired()
	pack.setLiveHealth(LiveHealthReport{Status: LiveHealthStatusPass, NumCtx: 1000})
	recorder := NewLLMRecorder(pack, contextRecorderClient{response: &llm.ChatResponse{Usage: llm.TokenUsage{PromptTokens: 901}}})
	_, err := recorder.Chat(context.Background(), &llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "test"}}})
	if err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("超过上下文 90%% 必须让调用标红: %v", err)
	}
	data, err := os.ReadFile(pack.EvidencePath("llm/001-context.json"))
	if err != nil || !strings.Contains(string(data), `"red_above_90_percent": true`) {
		t.Fatalf("逐次上下文证据缺失或未标红: %s err=%v", data, err)
	}
}
