package openai

import (
	"encoding/json"
	"fmt"

	"github.com/goalos/goalos/internal/llm"
)

// chatRequest 是线上请求，而不是公共抽象类型。
// Tools 为指针切片：nil=省略字段；指向空切片=显式发送 "tools":[]。
// go-openai 的 []Tool+omitempty 无法表达后一种语义，故这里显式建模 wire。
type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature float32       `json:"temperature,omitempty"`
	Seed        *int          `json:"seed,omitempty"`
	Tools       *[]chatTool   `json:"tools,omitempty"`
	ToolChoice  any           `json:"tool_choice,omitempty"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	Name       string         `json:"name,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type namedToolChoice struct {
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

type chatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

func (c *Client) buildRequest(req *llm.ChatRequest) (*chatRequest, error) {
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("empty messages")
	}
	messages := make([]chatMessage, len(req.Messages))
	hasToolHistory := false
	for i, msg := range req.Messages {
		converted, hasCalls, err := convertMessage(msg)
		if err != nil {
			return nil, fmt.Errorf("message %d: %w", i, err)
		}
		messages[i] = converted
		hasToolHistory = hasToolHistory || hasCalls || msg.Role == llm.RoleTool
	}

	tools := make([]chatTool, len(req.Tools))
	toolNames := make(map[string]bool, len(req.Tools))
	for i, tool := range req.Tools {
		if tool.Name == "" {
			return nil, fmt.Errorf("tool %d: empty name", i)
		}
		if toolNames[tool.Name] {
			return nil, fmt.Errorf("duplicate tool %q", tool.Name)
		}
		toolNames[tool.Name] = true
		if len(tool.Parameters) > 0 && !json.Valid(tool.Parameters) {
			return nil, fmt.Errorf("tool %q: invalid JSON schema", tool.Name)
		}
		tools[i] = chatTool{
			Type: "function",
			Function: chatFunction{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  tool.Parameters,
			},
		}
	}

	choice, err := convertToolChoice(req.ToolChoice, toolNames)
	if err != nil {
		return nil, err
	}
	payload := &chatRequest{
		Model:       c.model,
		Messages:    messages,
		MaxTokens:   c.effectiveMaxTokens(req.MaxTokens),
		Temperature: c.temperature,
		Seed:        c.seed,
		ToolChoice:  choice,
	}
	// pi openai-completions.ts:840-848：有 tool 历史时，即使本轮无工具也显式发 []。
	// 同时保留公共类型的 nil/empty 区别：调用方显式给空切片时不擅自改成省略。
	if len(tools) > 0 || req.Tools != nil || hasToolHistory {
		payload.Tools = &tools
	}
	return payload, nil
}

func convertMessage(msg llm.Message) (chatMessage, bool, error) {
	converted := chatMessage{
		Role:       string(msg.Role),
		Content:    msg.Content,
		Name:       msg.ToolName,
		ToolCallID: msg.ToolCallID,
	}
	switch msg.Role {
	case llm.RoleSystem, llm.RoleUser, llm.RoleAssistant:
	case llm.RoleTool:
		if msg.ToolCallID == "" {
			return chatMessage{}, false, fmt.Errorf("tool result missing tool_call_id")
		}
	default:
		return chatMessage{}, false, fmt.Errorf("unsupported role %q", msg.Role)
	}
	if msg.Role != llm.RoleTool && msg.ToolCallID != "" {
		return chatMessage{}, false, fmt.Errorf("tool_call_id on non-tool message")
	}
	if msg.Role != llm.RoleAssistant && len(msg.ToolCalls) > 0 {
		return chatMessage{}, false, fmt.Errorf("tool calls on non-assistant message")
	}

	converted.ToolCalls = make([]chatToolCall, len(msg.ToolCalls))
	for i, call := range msg.ToolCalls {
		if call.ID == "" {
			return chatMessage{}, false, fmt.Errorf("assistant tool call %d missing ID", i)
		}
		if call.Name == "" {
			return chatMessage{}, false, fmt.Errorf("assistant tool call %d missing name", i)
		}
		if !json.Valid([]byte(call.Arguments)) {
			return chatMessage{}, false, fmt.Errorf("assistant tool call %q has invalid JSON arguments", call.ID)
		}
		converted.ToolCalls[i] = chatToolCall{
			ID:   call.ID,
			Type: "function",
			Function: chatFunctionCall{
				Name:      call.Name,
				Arguments: call.Arguments,
			},
		}
	}
	return converted, len(converted.ToolCalls) > 0, nil
}

func convertToolChoice(choice llm.ToolChoice, toolNames map[string]bool) (any, error) {
	mode := choice.Mode
	if mode == "" {
		// 零值等价于 auto，但省略字段让 Provider 使用自己的默认行为；
		// 也避免无工具的纯文本请求因 tool_choice 兼容性而失败。
		return nil, nil
	}
	if mode != llm.ToolChoiceNamed && choice.Name != "" {
		return nil, fmt.Errorf("tool choice %q must not name a tool", mode)
	}
	switch mode {
	case llm.ToolChoiceAuto, llm.ToolChoiceNone:
		return string(mode), nil
	case llm.ToolChoiceRequired:
		if len(toolNames) == 0 {
			return nil, fmt.Errorf("tool choice required without tools")
		}
		return string(mode), nil
	case llm.ToolChoiceNamed:
		if choice.Name == "" {
			return nil, fmt.Errorf("named tool choice has empty name")
		}
		if !toolNames[choice.Name] {
			return nil, fmt.Errorf("named tool %q is not in request tools", choice.Name)
		}
		wire := namedToolChoice{Type: "function"}
		wire.Function.Name = choice.Name
		return wire, nil
	default:
		return nil, fmt.Errorf("unsupported tool choice %q", mode)
	}
}

func (c *Client) effectiveMaxTokens(requested int) int {
	if requested <= 0 {
		return c.maxTokens
	}
	if c.maxTokens > 0 && requested > c.maxTokens {
		return c.maxTokens
	}
	return requested
}
