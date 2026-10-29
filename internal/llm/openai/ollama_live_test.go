package openai_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/llm"
	llmopenai "github.com/goalos/goalos/internal/llm/openai"
	"github.com/goalos/goalos/test/ignitionkit"
)

// TestOllamaLive_PlanGoalStructuredCall 是真实模型车道，不进入默认回归。
// 它验证的是本地 httptest 无法证明的事情：Ollama 上的模型确实按标准协议
// 返回带 ID 的 plan_goal tool call，而不是仅在 Content 中模仿函数调用。
func TestOllamaLive_PlanGoalStructuredCall(t *testing.T) {
	if os.Getenv("GOALOS_OLLAMA_LIVE") != "1" {
		t.Skip("真实 Ollama 请求默认跳过；显式设置 GOALOS_OLLAMA_LIVE=1 启用")
	}
	baseURL := os.Getenv("GOALOS_OLLAMA_URL")
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	model := os.Getenv("GOALOS_OLLAMA_MODEL")
	if model == "" {
		model = "qwen3.8"
	}
	root, err := ignitionkit.DefaultRoot()
	if err != nil {
		t.Fatal(err)
	}
	pack, err := ignitionkit.Create(root, "plan-goal-structured-call", "goal_ignition_001")
	if err != nil {
		t.Fatal(err)
	}
	ignitionkit.RequireOllamaHealthy(t, pack, ignitionkit.LiveHealthConfig{BaseURL: baseURL, Model: model})
	t.Cleanup(func() {
		if err := pack.Seal(); err != nil {
			t.Errorf("封存 OpenAI live 证据: %v", err)
		}
	})
	tool, err := llm.PlanGoalTool()
	if err != nil {
		t.Fatalf("PlanGoalTool: %v", err)
	}
	client := llmopenai.NewClient(llmopenai.Config{
		BaseURL:    strings.TrimRight(baseURL, "/") + "/v1",
		APIKey:     "ollama",
		Model:      model,
		MaxTokens:  4096,
		HTTPClient: &http.Client{},
	})
	wire := ignitionkit.NewWireRecorder(pack)
	client.SetExchangeObserver(wire.Record)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	started := time.Now()
	response, err := client.Complete(ctx, &llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "你是目标规划器。仅通过提供的 plan_goal 工具返回可执行计划，不要用普通文本代替工具调用。"},
			{Role: llm.RoleUser, Content: "目标：创建 hello.txt 并写入 Hello World。只调用一次 plan_goal，生成一个 shell.execute action 节点，不要调用其它工具。"},
		},
		Tools:      []llm.Tool{tool},
		MaxTokens:  4096,
		ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	})
	if err != nil {
		t.Fatalf("真实 Ollama Complete: %v", err)
	}
	promptEvalCount := int64(response.Usage.PromptTokens)
	contextUsage := pack.ContextUsage(&promptEvalCount)
	if err := pack.WriteJSON("probe-context.json", contextUsage); err != nil {
		t.Fatalf("记录上下文占用: %v", err)
	}
	if contextUsage.RedAbove90Percent {
		t.Errorf("prompt_eval_count=%d 超过 num_ctx=%d 的 90%%", promptEvalCount, contextUsage.NumCtx)
	}
	t.Logf("live response: model=%s elapsed=%s content_len=%d tool_calls=%d stop=%q usage=%+v",
		model, time.Since(started).Round(time.Millisecond), len(response.Content), len(response.ToolCalls), response.StopReason, response.Usage)
	if len(response.ToolCalls) != 1 {
		t.Fatalf("真实规划必须恰好返回 1 个结构化 tool call，实得 %d；Content=%q", len(response.ToolCalls), response.Content)
	}
	call := response.ToolCalls[0]
	t.Logf("live tool call: id=%q name=%q arguments_len=%d", call.ID, call.Name, len(call.Arguments))
	if call.ID == "" {
		t.Error("真实 tool call 缺少 ID，tool 结果无法通过 tool_call_id 回灌")
	}
	if call.Name != llm.PlanGoalToolName {
		t.Fatalf("tool name = %q，期望 %q", call.Name, llm.PlanGoalToolName)
	}
	graph, err := llm.ParsePlanResponse(call.Arguments)
	if err != nil {
		t.Fatalf("结构化 arguments 不是有效 MissionGraph: %v；arguments=%s", err, call.Arguments)
	}
	if len(graph.Nodes) == 0 {
		t.Fatal("结构化 arguments 解析出空计划")
	}
	t.Logf("live plan parsed: nodes=%d edges=%d（仅使用 ToolCalls[0].Arguments，未读取 Content 作为计划）", len(graph.Nodes), len(graph.Edges))
}
