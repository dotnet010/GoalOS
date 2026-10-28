package scheduler_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/goalos/goalos/internal/missionengine"
	"github.com/goalos/goalos/internal/scheduler"
)

// TestMultiLLMVerifier_DualProvider 验证双 Provider 并行审查。
// 需要设置环境变量 GOALOS_LLM_API_KEY 和 OPENROUTER_API_KEY。
// CI 中使用 -short 跳过。
func TestMultiLLMVerifier_DualProvider(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping multi-LLM integration test in short mode")
	}
	glmKey := os.Getenv("GOALOS_LLM_API_KEY")
	orKey := os.Getenv("OPENROUTER_API_KEY")
	if glmKey == "" || orKey == "" {
		t.Skip("skipping: GOALOS_LLM_API_KEY or OPENROUTER_API_KEY not set")
	}

	providers := []scheduler.ProviderClient{
		{
			Name:  "glm",
			Model: "glm-5.1",
			Client: missionengine.NewCloudLLMClient(
				"https://ws-hwiv1ueutcxpjuzq.cn-beijing.maas.aliyuncs.com/compatible-mode/v1",
				glmKey,
				"glm-5.1",
				4096,
			),
		},
		{
			Name:  "nemotron",
			Model: "nvidia/nemotron-3-ultra-550b-a55b:free",
			Client: missionengine.NewCloudLLMClient(
				"https://openrouter.ai/api/v1",
				orKey,
				"nvidia/nemotron-3-ultra-550b-a55b:free",
				4096,
			),
		},
	}

	verifier := scheduler.NewMultiLLMVerifier(providers)

	code := `package main
func add(a, b int) int { return a + b }
func main() { println(add(1, 2)) }`

	t.Log("Running Multi-LLM verification with 2 providers in parallel...")
	verdict, err := verifier.Verify(code, "test-action-001")
	if err != nil {
		t.Fatalf("MultiLLM verification failed: %v", err)
	}

	t.Logf("Verdict: %s (score=%.2f, consensus=%v, needs_meta=%v)",
		verdict.Result, verdict.WeightedScore, verdict.Consensus, verdict.NeedsMeta)
	for _, v := range verdict.Votes {
		t.Logf("  %s/%s: %s — %s", v.Provider, v.Model, v.Vote, v.Reasoning[:min(80, len(v.Reasoning))])
	}

	if len(verdict.Votes) == 0 {
		t.Error("No valid votes received from any provider")
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestMultiLLMVerifier_ToolChoiceNoneDoesNotForcePlanGoal(t *testing.T) {
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-review-1","choices":[{"message":{"role":"assistant","content":"VERDICT: PASS\nCONFIDENCE: 0.99\nFINDINGS:\nSUMMARY: 无问题"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`)
	}))
	t.Cleanup(server.Close)
	verifier := scheduler.NewMultiLLMVerifier([]scheduler.ProviderClient{{
		Name:  "local-compatible",
		Model: "review-model",
		Client: missionengine.NewCloudLLMClient(
			server.URL, "test-key", "review-model", 4096,
		),
	}})

	verdict, err := verifier.Verify("package example", "action-tool-choice-none")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(verdict.Votes) != 1 || verdict.Votes[0].Vote != "PASS" {
		t.Errorf("纯文本 PASS 投票被误改: %+v", verdict)
	}
	var payload struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		ToolChoice string `json:"tool_choice"`
	}
	if err := json.Unmarshal(<-captured, &payload); err != nil {
		t.Fatalf("解析 MultiLLM wire 请求: %v", err)
	}
	if payload.ToolChoice != "none" {
		t.Errorf("MultiLLM 的 ToolChoice none 未到达 wire: %q", payload.ToolChoice)
	}
	for _, tool := range payload.Tools {
		if tool.Function.Name == "plan_goal" {
			t.Errorf("投票请求不得被强制注入 plan_goal: %+v", payload.Tools)
		}
	}
}
