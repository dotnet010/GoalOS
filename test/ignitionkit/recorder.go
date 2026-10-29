package ignitionkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/goalos/goalos/internal/llm"
	llmopenai "github.com/goalos/goalos/internal/llm/openai"
)

// ChatClient 与 missionengine.LLMClient 同形，避免测试证据包反向依赖生产引擎。
type ChatClient interface {
	Chat(context.Context, *llm.ChatRequest) (*llm.ChatResponse, error)
	ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error)
}

// LLMRecorder 在真实 GoalAgent 的调用边界记录完整结构化请求/响应。
// 它不是 Provider，也不改变响应；证据写失败时以错误中止本次 LLM 调用。
type LLMRecorder struct {
	mu    sync.Mutex
	next  ChatClient
	pack  *Pack
	calls int
}

func NewLLMRecorder(pack *Pack, next ChatClient) *LLMRecorder {
	return &LLMRecorder{pack: pack, next: next}
}

func (r *LLMRecorder) nextCall() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.calls
}

func (r *LLMRecorder) record(name string, value interface{}) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("evidence: 编码 LLM %s: %w", name, err)
	}
	if err := r.pack.WriteSensitive(name, data); err != nil {
		return fmt.Errorf("evidence: LLM 原始记录写失败，本次运行无效: %w", err)
	}
	return nil
}

func (r *LLMRecorder) recordContext(prefix string, response *llm.ChatResponse) error {
	var prompt *int64
	if response != nil {
		value := int64(response.Usage.PromptTokens)
		prompt = &value
	}
	usage := r.pack.ContextUsage(prompt)
	if err := r.pack.RecordContextUsage(prefix+"-context.json", prompt); err != nil {
		return fmt.Errorf("evidence: 上下文占用记录写失败，本次运行无效: %w", err)
	}
	if usage.RedAbove90Percent {
		return fmt.Errorf("evidence: prompt_eval_count=%d 超过 num_ctx=%d 的 90%%，本次请求标红", *prompt, usage.NumCtx)
	}
	return nil
}

func (r *LLMRecorder) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	call := r.nextCall()
	prefix := fmt.Sprintf("llm/%03d", call)
	if err := r.record(prefix+"-request.json", req); err != nil {
		return nil, err
	}
	resp, chatErr := r.next.Chat(ctx, req)
	if chatErr != nil {
		if err := r.record(prefix+"-response.json", map[string]interface{}{"error": chatErr.Error()}); err != nil {
			return nil, errors.Join(chatErr, err)
		}
		if err := r.recordContext(prefix, resp); err != nil {
			return nil, errors.Join(chatErr, err)
		}
		return nil, chatErr
	}
	if err := r.record(prefix+"-response.json", resp); err != nil {
		return nil, err
	}
	if err := r.recordContext(prefix, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (r *LLMRecorder) ChatStream(context.Context, *llm.ChatRequest) (<-chan llm.ChatStreamEvent, error) {
	// 当前迁移与点火均为非流式；遇到未覆盖路径必须失败，不能静默漏证据。
	return nil, errors.New("evidence: ChatStream 原始响应记录尚未实现，本次运行无效")
}

// WireRecorder 记录实际 HTTP 原始交换，与上面的结构化调用记录互为补充。
// 每次重试都有独立编号；任一写入失败都会经 observer 回调中止该次 Complete。
type WireRecorder struct {
	mu    sync.Mutex
	pack  *Pack
	calls int
}

func NewWireRecorder(pack *Pack) *WireRecorder {
	return &WireRecorder{pack: pack}
}

func (r *WireRecorder) Record(exchange llmopenai.Exchange) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	prefix := fmt.Sprintf("llm/wire-%03d", r.calls)
	if err := r.pack.WriteSensitive(prefix+"-request.json", exchange.RequestBody); err != nil {
		return fmt.Errorf("evidence: 原始 wire 请求写失败: %w", err)
	}
	if err := r.pack.WriteSensitive(prefix+"-response.json", exchange.ResponseBody); err != nil {
		return fmt.Errorf("evidence: 原始 wire 响应写失败: %w", err)
	}
	meta, err := json.Marshal(map[string]interface{}{
		"status_code": exchange.StatusCode, "transport_error": exchange.TransportError,
	})
	if err != nil {
		return fmt.Errorf("evidence: 编码 wire 元数据: %w", err)
	}
	if err := r.pack.WriteSensitive(prefix+"-meta.json", meta); err != nil {
		return fmt.Errorf("evidence: wire 元数据写失败: %w", err)
	}
	return nil
}
