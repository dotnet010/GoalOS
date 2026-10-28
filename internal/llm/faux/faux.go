// Package faux 提供确定性、脚本化的 LLM Provider，供契约测试使用。
//
// 响应队列语义对齐 earendil-works/pi packages/ai/src/providers/faux.ts
// （MIT，commit 71dca871bc80b6bc97be37f0ca3189399d651fff）；许可原文见 ../PI-LICENSE。
// 当前只实现非流式 Complete；不接入任何生产 Provider 注册或构造路径。
package faux

import (
	"context"
	"fmt"
	"sync"

	"github.com/goalos/goalos/internal/llm"
)

// Step 是一次脚本化响应。响应工厂可检查完整请求，包括 assistant ToolCall
// 与后续 tool 消息的 ID 关联，从而表达多轮交互。
type Step func(context.Context, *llm.ChatRequest) (*llm.ChatResponse, error)

// Provider 按队列顺序消费响应。所有状态按实例隔离，不使用包级可变集合。
type Provider struct {
	mu       sync.Mutex
	steps    []Step
	requests []llm.ChatRequest
}

var _ llm.Completer = (*Provider)(nil)

// New 创建一个 faux Provider。步骤只被这个实例消费，不影响其他测试。
func New(steps ...Step) *Provider {
	p := &Provider{}
	p.Append(steps...)
	return p
}

// Append 在现有脚本末尾追加响应。
func (p *Provider) Append(steps ...Step) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps = append(p.steps, steps...)
}

// Pending 返回尚未消费的响应数。
func (p *Provider) Pending() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.steps)
}

// Requests 返回截至目前的请求深拷贝，供测试断言 tools、ToolChoice 和工具历史。
func (p *Provider) Requests() []llm.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]llm.ChatRequest, len(p.requests))
	for i := range p.requests {
		out[i] = *cloneRequest(&p.requests[i])
	}
	return out
}

// Complete 消费一个脚本步骤。脚本耗尽是显式错误，不会静默生成成功响应。
func (p *Provider) Complete(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("faux: nil chat request")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.requests = append(p.requests, *cloneRequest(req))
	call := len(p.requests)
	if len(p.steps) == 0 {
		p.mu.Unlock()
		return nil, fmt.Errorf("faux: no more scripted responses at call %d", call)
	}
	step := p.steps[0]
	p.steps = p.steps[1:]
	p.mu.Unlock()

	if step == nil {
		return nil, fmt.Errorf("faux: nil scripted response at call %d", call)
	}
	response, err := step(ctx, cloneRequest(req))
	if err != nil {
		return nil, fmt.Errorf("faux: scripted response %d: %w", call, err)
	}
	if response == nil {
		return nil, fmt.Errorf("faux: scripted response %d is nil", call)
	}
	return cloneResponse(response), nil
}

// Static 把固定响应变成一个步骤。输入和每次输出均复制，避免测试间共享切片。
func Static(response llm.ChatResponse) Step {
	scripted := cloneResponse(&response)
	return func(context.Context, *llm.ChatRequest) (*llm.ChatResponse, error) {
		return cloneResponse(scripted), nil
	}
}

// Text 构造普通文本响应。
func Text(content string) Step {
	return Static(llm.ChatResponse{Content: content, StopReason: llm.StopReasonStop})
}

// ToolCall 构造一次结构化工具调用响应；ID 原样保留，不写入 Content。
func ToolCall(call llm.ToolCall) Step {
	return Static(llm.ChatResponse{
		ToolCalls:  []llm.ToolCall{call},
		StopReason: llm.StopReasonToolUse,
	})
}

func cloneRequest(req *llm.ChatRequest) *llm.ChatRequest {
	if req == nil {
		return nil
	}
	out := *req
	if req.Messages != nil {
		out.Messages = make([]llm.Message, len(req.Messages))
		for i, message := range req.Messages {
			out.Messages[i] = message
			out.Messages[i].ToolCalls = cloneToolCalls(message.ToolCalls)
		}
	}
	if req.Tools != nil {
		out.Tools = make([]llm.Tool, len(req.Tools))
		for i, tool := range req.Tools {
			out.Tools[i] = tool
			out.Tools[i].Parameters = append([]byte(nil), tool.Parameters...)
		}
	}
	return &out
}

func cloneResponse(response *llm.ChatResponse) *llm.ChatResponse {
	if response == nil {
		return nil
	}
	out := *response
	out.ToolCalls = cloneToolCalls(response.ToolCalls)
	return &out
}

func cloneToolCalls(calls []llm.ToolCall) []llm.ToolCall {
	if calls == nil {
		return nil
	}
	out := make([]llm.ToolCall, len(calls))
	copy(out, calls)
	return out
}
