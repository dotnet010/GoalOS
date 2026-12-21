// Package llm 提供 GoalOS 的 LLM 抽象层。
// 包含共享类型、错误分类、重试逻辑和结构化输出定义。
// 所有 LLM Provider（Cloud API、Ollama、Anthropic）均通过此包定义的接口访问。
//
// 工具调用模型对齐 earendil-works/pi packages/ai/src/types.ts（MIT，
// commit 71dca871bc80b6bc97be37f0ca3189399d651fff）；许可原文见 PI-LICENSE。
// 设计依据：05 架构文档 §A.8、R242、ADR-014。
package llm

import (
	"context"
	"encoding/json"
	"math"
)

// Role 是消息在对话协议中的角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolChoiceMode 是 Provider 无关的工具选择模式。
type ToolChoiceMode string

const (
	ToolChoiceAuto     ToolChoiceMode = "auto"
	ToolChoiceNone     ToolChoiceMode = "none"
	ToolChoiceRequired ToolChoiceMode = "required"
	ToolChoiceNamed    ToolChoiceMode = "named"
)

// ToolChoice 控制模型如何选择工具。零值等价于 ToolChoiceAuto。
// Mode 为 ToolChoiceNamed 时，Name 指定必须调用的函数；其余模式不得设置 Name。
// Tools 与 ToolChoice 是正交字段：选择 none 不意味着从请求中删除工具历史。
type ToolChoice struct {
	Mode ToolChoiceMode
	Name string
}

// NamedToolChoice 构造 OpenAI tool_choice={"type":"function","function":{"name":...}}
// 所对应的 Provider 无关表示。
func NamedToolChoice(name string) ToolChoice {
	return ToolChoice{Mode: ToolChoiceNamed, Name: name}
}

// Tool 是一个可提供给模型的函数定义。
// Parameters 必须是 JSON Schema 的原始 JSON；保留原始形式可避免 Provider 间
// 先解码为 map 再编码所造成的 schema 类型损失。
type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// Completer 是新 Provider 适配器的唯一公开调用入口。
// 流式组包属于适配器内部实现，不要求调用方消费增量的 ToolCall。
type Completer interface {
	Complete(ctx context.Context, req *ChatRequest) (*ChatResponse, error)
}

// ChatRequest 是一次 LLM 对话请求。
type ChatRequest struct {
	Messages   []Message  // 完整对话消息列表（含 assistant 调用与 tool 结果）
	Tools      []Tool     // 本次可调用的工具；nil 与非 nil 空切片语义不同
	MaxTokens  int        // 最大生成 Token 数
	ToolChoice ToolChoice // 默认 auto；与 Tools 独立传递
}

// ChatResponse 是一次 LLM 对话响应。
type ChatResponse struct {
	Content    string     // 响应文本；结构化工具参数只放在 ToolCalls
	Reasoning  string     // Provider 返回的推理文本；不能替代 ToolCalls
	ToolCalls  []ToolCall // Function Calling 返回的 Tool Call 列表
	StopReason StopReason // Provider 归一化后的结束原因
	Usage      TokenUsage // Token 消耗统计
}

// Message 是一条对话消息。
// assistant 消息通过 ToolCalls 回放上轮调用；tool 消息通过 ToolCallID 关联结果。
// 没有 ID 的 ToolCall 无法可靠地组成下一轮请求。
type Message struct {
	Role       Role       // system | user | assistant | tool
	Content    string     // 文本内容或工具执行结果
	ToolCalls  []ToolCall // assistant 产生的结构化调用
	ToolCallID string     // RoleTool 必填：对应 assistant ToolCall.ID
	ToolName   string     // 工具名；供需要 tool name 的 Provider 使用
}

// ToolCall 表示一次 Function Calling 调用。
// Arguments 是 JSON 对象文本；ID 必须在 assistant/tool 往返中原样保留。
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// StopReason 是 Provider 归一化后的生成结束原因。
type StopReason string

const (
	StopReasonStop    StopReason = "stop"
	StopReasonLength  StopReason = "length"
	StopReasonToolUse StopReason = "toolUse"
	StopReasonError   StopReason = "error"
	StopReasonAborted StopReason = "aborted"
)

// TokenUsage 记录一次 LLM 调用的 Token 消耗。
type TokenUsage struct {
	PromptTokens     int // 输入 Token 数
	CompletionTokens int // 输出 Token 数
	TotalTokens      int // 总 Token 数
}

// SafeTemperature 处理 Temperature 零值问题。
// go-openai 库中 Temperature float32 字段有 omitempty 标签，
// Temperature=0 会被 JSON 序列化省略，导致 OpenAI 默认使用 Temperature=1。
// 使用 math.SmallestNonzeroFloat32 代替 0，确保近似确定性输出。
//
// 参考：https://github.com/sashabaranov/go-openai/issues/9
func SafeTemperature(t float32) float32 {
	if t <= 0 {
		return math.SmallestNonzeroFloat32
	}
	return t
}
