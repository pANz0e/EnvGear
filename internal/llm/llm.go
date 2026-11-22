// Copyright 2026 EnvGear. All rights reserved.
// Package llm 定义与大模型服务商交互的最小契约。
//
// 设计约定：
//   - 只支持 OpenAI 兼容协议（DeepSeek / 智谱 GLM / 阿里云百炼 均兼容），
//     不实现多套 SDK，避免为每个服务商重复造轮子。
//   - 服务端工具（例如智谱的 web_search server tool）对我们是**不透明的**：
//     服务商在服务端执行完毕，我们只消费最终文本与函数工具调用。
//     因此这里刻意不定义「服务端工具结果」的数据结构。
package llm

import (
	"context"
	"encoding/json"
	"time"
)

// Role 是消息角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall 是模型发起的一次函数工具调用。
type ToolCall struct {
	ID        string
	Name      string
	Arguments string // 原样保留 JSON 文本，由工具自己解析
}

// Message 是一条对话消息。
type Message struct {
	Role Role

	// Content 是文本内容。助手发起工具调用时通常为空串。
	Content string

	// ToolCalls 仅在 Role == RoleAssistant 时非空。
	ToolCalls []ToolCall

	// ToolCallID 仅在 Role == RoleTool 时非空，指向被回应的那次调用。
	ToolCallID string

	// Name 是工具名，仅用于日志与转录展示。
	Name string
}

// ToolSpec 是给模型看的工具说明。
type ToolSpec struct {
	Name        string
	Description string
	// Parameters 是 JSON Schema 文本。
	Parameters json.RawMessage
}

// Usage 是本次调用的 token 统计。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatRequest 是一次模型调用请求。
type ChatRequest struct {
	Messages    []Message
	Tools       []ToolSpec
	Temperature float64
	MaxTokens   int

	// NativeWebSearch 表示本次调用允许服务商在服务端自行检索。
	// 只有服务商声明了 server_tool 能力的检索时才应置为 true。
	NativeWebSearch bool
}

// ChatResponse 是一次模型调用结果。
type ChatResponse struct {
	Message      Message
	Usage        Usage
	FinishReason string
	// NativeSearchUsed 表示本次响应里出现了服务端工具调用（我们无法干预其过程）。
	NativeSearchUsed bool
	// Extra 保存服务商返回、但我们没有建模的消息字段（例如 reasoning_content）。
	// 不做建模是有意的：不同服务商的思考/引用字段各不相同，硬编码会漏。
	// 调用方（尤其是日志）可以据此保留原始信息，而不是静默丢弃。
	Extra map[string]json.RawMessage
}

// ProviderInfo 描述当前客户端连接的服务商。
type ProviderInfo struct {
	Name    string
	Model   string
	BaseURL string
	// NativeWebSearch 表示服务商是否声明支持服务端检索。
	NativeWebSearch bool
	// ReturnsPageContent 表示服务端检索是否已带回正文（带回则不需要再抓一次）。
	ReturnsPageContent bool
}

// Client 是一个模型调用客户端。
type Client interface {
	// Chat 发起一次非流式调用。
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
	// Info 返回服务商信息。
	Info() ProviderInfo
	// Timeout 返回建议的单次调用超时。
	Timeout() time.Duration
}

// attemptKey 用于把「第几次尝试」透传给下层（重试时调用方逐次递增）。
type attemptKey struct{}

// WithAttempt 在上下文里标记这是本轮的第二次/第三次尝试。
// 客户端本身不关心重试，但日志需要区分「首次尝试失败」和「重试成功」。
func WithAttempt(ctx context.Context, attempt int) context.Context {
	return context.WithValue(ctx, attemptKey{}, attempt)
}

// AttemptFrom 读取上下文里的尝试序号，缺省返回 1。
func AttemptFrom(ctx context.Context) int {
	if v, ok := ctx.Value(attemptKey{}).(int); ok && v > 0 {
		return v
	}
	return 1
}
