// Package openai 实现 OpenAI Chat Completions 兼容协议。
//
// 请求/响应模型对齐 earendil-works/pi packages/ai/src/api/openai-completions.ts
// （MIT，commit 71dca871bc80b6bc97be37f0ca3189399d651fff）；许可原文见 ../PI-LICENSE。
// 当前只实现非流式 Complete；ToolCall 的流式归并不在此阶段引入。
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	sdk "github.com/sashabaranov/go-openai"

	"github.com/goalos/goalos/internal/llm"
)

// HTTPDoer 允许复用 go-openai 配置的传输层以及 ZoneDialer 包装。
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// Config 是 OpenAI 兼容端点的连接配置。
type Config struct {
	BaseURL     string   // API 根地址，须包含 /v1（如 http://localhost:11434/v1）
	APIKey      string   // 非空时发送 Authorization: Bearer
	Model       string   // 请求使用的模型 ID
	MaxTokens   int      // 默认输出预算；请求可下调但不能超过它
	Temperature float32  // 0 时省略；CloudLLM 用它保留既有采样配置
	Seed        *int     // 可选确定性种子；nil 时省略
	HTTPClient  HTTPDoer // 可选；用于注入 ZoneDialer 或测试传输层
}

// Exchange 是一次实际 HTTP 调用的原始请求/响应体；不包含 Authorization 头。
// TransportError 非空时 ResponseBody 可能为空，调用方必须保留该失败事实。
type Exchange struct {
	RequestBody    []byte
	ResponseBody   []byte
	StatusCode     int
	TransportError string
}

// Client 调用 OpenAI Chat Completions 兼容端点。
// 它只暴露 Complete，不要求上层理解增量 tool_call 的组包规则。
type Client struct {
	baseURL     string
	apiKey      string
	model       string
	maxTokens   int
	temperature float32
	seed        *int
	httpClient  HTTPDoer
	onExchange  func(Exchange) error
}

var _ llm.Completer = (*Client)(nil)

// NewClient 创建客户端。配置错误在 Complete 返回，避免构造器静默 panic。
func NewClient(cfg Config) *Client {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		baseURL:     strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:      cfg.APIKey,
		model:       cfg.Model,
		maxTokens:   cfg.MaxTokens,
		temperature: cfg.Temperature,
		seed:        cfg.Seed,
		httpClient:  httpClient,
	}
}

// SetExchangeObserver 在并发调用前安装实例级原始交换记录器。
// 记录失败会中止 Complete，防止证据缺失时继续产生业务结果；nil 恢复原行为。
func (c *Client) SetExchangeObserver(observer func(Exchange) error) {
	c.onExchange = observer
}

func (c *Client) observeExchange(exchange Exchange) error {
	if c.onExchange == nil {
		return nil
	}
	if err := c.onExchange(exchange); err != nil {
		return fmt.Errorf("openai: raw exchange evidence: %w", err)
	}
	return nil
}

// Complete 执行一次非流式 Chat Completions 请求。
// 不设置 response_format：工具参数的结构由 tools/function schema 约束，
// 强制 json_object 会与标准 tool calling 协议竞争。
func (c *Client) Complete(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("openai: nil chat request")
	}
	payload, err := c.buildRequest(req)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("openai: encode request: %w", err)
	}
	endpoint, err := c.endpoint()
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("openai: build HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		// 保留 url.Error → context 的 Unwrap 链；A10 依赖 errors.Is 判定超时。
		requestErr := fmt.Errorf("openai: HTTP request: %w", err)
		if evidenceErr := c.observeExchange(Exchange{RequestBody: body, TransportError: err.Error()}); evidenceErr != nil {
			return nil, errors.Join(requestErr, evidenceErr)
		}
		return nil, requestErr
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("openai: read response: %w", err)
	}
	if err := c.observeExchange(Exchange{RequestBody: body, ResponseBody: responseBody, StatusCode: resp.StatusCode}); err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeAPIError(resp, responseBody)
	}

	var decoded chatResponse
	if err := json.Unmarshal(responseBody, &decoded); err != nil {
		return nil, fmt.Errorf("openai: decode response: %w", err)
	}
	if len(decoded.Choices) == 0 {
		return nil, fmt.Errorf("openai: empty choices")
	}
	choice := decoded.Choices[0]
	reasoning := choice.Message.Reasoning
	if reasoning == "" {
		reasoning = choice.Message.ReasoningContent
	}
	result := &llm.ChatResponse{
		Content:   choice.Message.Content,
		Reasoning: reasoning,
		Usage: llm.TokenUsage{
			PromptTokens:     decoded.Usage.PromptTokens,
			CompletionTokens: decoded.Usage.CompletionTokens,
			TotalTokens:      decoded.Usage.TotalTokens,
		},
	}
	result.ToolCalls = make([]llm.ToolCall, len(choice.Message.ToolCalls))
	for i, call := range choice.Message.ToolCalls {
		if call.Function.Name == "" {
			return nil, fmt.Errorf("openai: tool call %d has empty function name", i)
		}
		if !json.Valid([]byte(call.Function.Arguments)) {
			return nil, fmt.Errorf("openai: tool call %q has invalid JSON arguments", call.ID)
		}
		result.ToolCalls[i] = llm.ToolCall{
			ID:        call.ID,
			Name:      call.Function.Name,
			Arguments: call.Function.Arguments,
		}
	}
	result.StopReason = normalizeStopReason(choice.FinishReason, len(result.ToolCalls) > 0)
	return result, nil
}

func (c *Client) endpoint() (string, error) {
	if c.baseURL == "" {
		return "", fmt.Errorf("openai: empty base URL")
	}
	if c.model == "" {
		return "", fmt.Errorf("openai: empty model")
	}
	endpoint := c.baseURL + "/chat/completions"
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("openai: invalid base URL %q", c.baseURL)
	}
	return endpoint, nil
}

// decodeAPIError 保留 go-openai.APIError 形态，使现有 ClassifyLLMError/WithRetry
// 继续按 HTTP 状态分类，而不另造一套不可兼容的错误层级。
func decodeAPIError(resp *http.Response, body []byte) error {
	var envelope sdk.ErrorResponse
	_ = json.Unmarshal(body, &envelope)
	if envelope.Error == nil {
		envelope.Error = &sdk.APIError{Message: strings.TrimSpace(string(body))}
	}
	if envelope.Error.Message == "" {
		envelope.Error.Message = resp.Status
	}
	envelope.Error.HTTPStatus = resp.Status
	envelope.Error.HTTPStatusCode = resp.StatusCode
	return envelope.Error
}

func normalizeStopReason(raw string, hasToolCalls bool) llm.StopReason {
	switch raw {
	case "length":
		return llm.StopReasonLength
	case "error":
		return llm.StopReasonError
	case "aborted":
		return llm.StopReasonAborted
	}
	if hasToolCalls || raw == "tool_calls" || raw == "tool_use" {
		return llm.StopReasonToolUse
	}
	switch raw {
	case "stop":
		return llm.StopReasonStop
	default:
		// 不抹掉 Provider 的新结束原因；未知值仍可由调用方诊断。
		return llm.StopReason(raw)
	}
}
