// Package missionengine — Cloud LLM 客户端。
// 通过 OpenAI 兼容 API 调用云端 LLM（OpenAI、Anthropic、百炼、OpenRouter 等）。
// 使用 Function Calling（Tools）+ jsonschema 获取结构化 MissionGraph。
// 内置错误分类、指数退避重试和 Token 使用追踪。
//
// 设计依据：05架构 §A.8、R243-R246、go-openai best practices。
package missionengine

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/goalos/goalos/internal/llm"
	llmopenai "github.com/goalos/goalos/internal/llm/openai"
)

// CloudLLMClient 通过 OpenAI 兼容 API 调用云端 LLM。
// 支持 OpenAI、Anthropic、百炼、OpenRouter 以及任何兼容 Provider。
// 非流式使用 internal/llm/openai；旧 ChatStream 暂留 go-openai，尚未迁移。
type CloudLLMClient struct {
	model     string
	client    *openai.Client // 仅保留给尚未迁移的旧 ChatStream 入口
	provider  *llmopenai.Client
	baseURL   string
	apiKey    string
	maxTokens int
}

// NewCloudLLMClient 创建云端 LLM 客户端。
// 使用 go-openai 原生配置支持任意 OpenAI 兼容 Provider：
//   - OpenAI:    baseURL="" (使用 DefaultConfig)
//   - Anthropic: baseURL="" (使用 DefaultAnthropicConfig)
//   - 百炼:       baseURL="https://dashscope.aliyuncs.com/compatible-mode/v1"
//   - OpenRouter: baseURL="https://openrouter.ai/api/v1"
//   - 其他:       baseURL="自定义兼容端点"
//
// maxTokens 由调用方配置（常用值：4096, 8192, 16384, 32768, 128000）。
// [FIXED] 不再动态获取模型上下文长度——go-openai 不提供此 API，
// 且动态获取增加了不必要的复杂性和失败点。
func NewCloudLLMClient(baseURL, apiKey, model string, maxTokens int) *CloudLLMClient {
	var cfg openai.ClientConfig
	if baseURL == "" {
		// 默认使用 Anthropic 兼容端点
		cfg = openai.DefaultAnthropicConfig(apiKey, "https://api.anthropic.com/v1")
	} else {
		// 任意 OpenAI 兼容 Provider（百炼、OpenRouter、本地模型等）
		cfg = openai.DefaultConfig(apiKey)
		cfg.BaseURL = baseURL
	}

	return newCloudLLMClientWithHTTP(cfg, model, baseURL, apiKey, maxTokens, nil)
}

// NewCloudLLMClientWithZone 网域感知变体（R-1643 裁决(4)——D-2 蓝图 §2.4）：
// zoneDialer 非 nil 时 HTTP 传输层挂接网域感知拨号（DNS 重绑定防御=解析后直连锁定 IP；
// force_public_zone 覆盖=内网代理端点按公网标记）。
func NewCloudLLMClientWithZone(baseURL, apiKey, model string, maxTokens int, zoneDialer *llm.ZoneDialer) *CloudLLMClient {
	var cfg openai.ClientConfig
	if baseURL == "" {
		cfg = openai.DefaultAnthropicConfig(apiKey, "https://api.anthropic.com/v1")
	} else {
		cfg = openai.DefaultConfig(apiKey)
		cfg.BaseURL = baseURL
	}
	var httpClient *http.Client
	if zoneDialer != nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = zoneDialer.DialContext
		httpClient = &http.Client{Transport: transport}
	}
	return newCloudLLMClientWithHTTP(cfg, model, baseURL, apiKey, maxTokens, httpClient)
}

// newCloudLLMClientWithHTTP 共享构造尾段（两构造函数收敛点）。
func newCloudLLMClientWithHTTP(cfg openai.ClientConfig, model, baseURL, apiKey string, maxTokens int, httpClient *http.Client) *CloudLLMClient {
	if httpClient != nil {
		cfg.HTTPClient = httpClient
	}
	seed := 42
	return &CloudLLMClient{
		model:  model,
		client: openai.NewClientWithConfig(cfg),
		provider: llmopenai.NewClient(llmopenai.Config{
			BaseURL:     cfg.BaseURL,
			APIKey:      apiKey,
			Model:       model,
			MaxTokens:   maxTokens,
			Temperature: llm.SafeTemperature(0.3),
			Seed:        &seed,
			HTTPClient:  cfg.HTTPClient,
		}),
		baseURL:   baseURL,
		apiKey:    apiKey,
		maxTokens: maxTokens,
	}
}

// [DELETED] fetchContextLength — 已删除
// 原因：
// 1. go-openai SDK 不提供获取模型信息的 API
// 2. 自己构造 HTTP 请求脆弱（硬编码端点、忽略错误、格式不兼容）
// 3. 动态获取增加了不必要的失败点
// 4. maxTokens 应由调用方根据业务需求和模型能力配置

// Chat 调用云端 LLM，使用 Function Calling 获取结构化 MissionGraph。
// 实现 llm.Chat 接口。内置重试和错误分类。
// 非流式请求由 internal/llm/openai 发送。
func (c *CloudLLMClient) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	goalID := ""
	if ctx.Value("goalID") != nil {
		goalID = ctx.Value("goalID").(string)
	}
	log.Printf("[TRACE] %s ├─ LLM.Chat → %s (%s) msgs=%d", goalID, c.model, c.baseURL, len(req.Messages))

	cfg := llm.DefaultRetryConfig()
	result, err := llm.WithRetry(ctx, cfg, func(attempt int) (*llm.ChatResponse, error) {
		log.Printf("[TRACE] %s │  LLM attempt %d", goalID, attempt)
		return c.chatOnce(ctx, req)
	})
	if err != nil {
		log.Printf("[TRACE] %s ├─ LLM.Chat ❌ %v", goalID, err)
	} else {
		log.Printf("[TRACE] %s ├─ LLM.Chat ✅ (%d chars, %d tool calls)", goalID, len(result.Content), len(result.ToolCalls))
	}
	return result, err
}

// chatOnce 执行单次 LLM API 调用（不含重试）。
// 非流式统一走新 adapter：调用方 Tools/ToolChoice 与完整消息历史不再被
// 旧实现的硬编码 plan_goal + required 覆盖。
func (c *CloudLLMClient) chatOnce(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	response, err := c.provider.Complete(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("cloud llm: %w", err)
	}
	return response, nil
}

// legacyStreamPlanTool 仅供尚未迁移的 ChatStream 使用。
// 非流式请求必须使用调用方 req.Tools，不得再回退到这个硬编码工具。
func legacyStreamPlanTool() openai.Tool {
	return openai.Tool{
		Type: openai.ToolTypeFunction,
		Function: &openai.FunctionDefinition{
			Name:        llm.PlanGoalToolName,
			Description: "将用户目标拆解为可执行任务图。每个节点指定 action_type 和 target。",
			Parameters:  llm.GeneratePlanSchema(),
		},
	}
}

// ChatStream 返回流式 LLM 响应 channel。
// 使用 go-openai 的 CreateChatCompletionStream 方法。
// channel 管理是 GoalOS 业务逻辑，合理。
func (c *CloudLLMClient) ChatStream(ctx context.Context, req *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	msgs := make([]openai.ChatCompletionMessage, len(req.Messages))
	for i, m := range req.Messages {
		msgs[i] = openai.ChatCompletionMessage{
			Role:    string(m.Role),
			Content: m.Content,
		}
	}

	maxTokens := c.maxTokens
	if req.MaxTokens > 0 && req.MaxTokens < maxTokens {
		maxTokens = req.MaxTokens
	}

	stream, err := c.client.CreateChatCompletionStream(ctx, openai.ChatCompletionRequest{
		Model: c.model,
		Messages: []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: msgs[0].Content},
			{Role: openai.ChatMessageRoleUser, Content: msgs[1].Content},
		},
		MaxTokens:   maxTokens,
		Temperature: llm.SafeTemperature(0.3),
		Seed:        func() *int { s := 42; return &s }(),
		Stream:      true,
		Tools:       []openai.Tool{legacyStreamPlanTool()},
	})
	if err != nil {
		return nil, fmt.Errorf("cloud llm stream: %w", err)
	}

	ch := make(chan llm.ChatStreamEvent, 10)
	go func() {
		defer stream.Close()
		defer close(ch)
		for {
			response, err := stream.Recv()
			if err != nil {
				doneEvent := llm.ChatStreamEvent{Done: true}
				if err.Error() != "EOF" {
					doneEvent.Err = err
				}
				ch <- doneEvent
				return
			}
			if len(response.Choices) > 0 {
				delta := response.Choices[0].Delta
				event := llm.ChatStreamEvent{
					Content: delta.Content,
				}
				for _, tc := range delta.ToolCalls {
					event.ToolCalls = append(event.ToolCalls, llm.ToolCall{
						ID:        tc.ID,
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					})
				}
				ch <- event
			}
		}
	}()

	return ch, nil
}

// SetTimeout 设置 API 调用超时（用于兼容旧接口，暂不实现）。
// 调用者应通过 ctx 参数控制超时。
func (c *CloudLLMClient) SetTimeout(d time.Duration) {
	// ctx-based timeout 替代了此功能
}
