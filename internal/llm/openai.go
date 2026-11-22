package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAIOptions 构造一个 OpenAI 兼容客户端所需的参数。
type OpenAIOptions struct {
	Name               string
	BaseURL            string
	APIKey             string
	Model              string
	Timeout            time.Duration
	NativeWebSearch    bool
	ReturnsPageContent bool
	// UserAgent 便于服务商侧排查。
	UserAgent string
}

type openAIClient struct {
	opts   OpenAIOptions
	http   *http.Client
	info   ProviderInfo
	hadWeb bool
}

// NewOpenAI 创建一个 OpenAI 兼容协议的客户端。
func NewOpenAI(opts OpenAIOptions) Client {
	if opts.Timeout <= 0 {
		opts.Timeout = 180 * time.Second
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "envgear/0.1"
	}
	return &openAIClient{
		opts: opts,
		http: &http.Client{Timeout: opts.Timeout},
		info: ProviderInfo{
			Name:               opts.Name,
			Model:              opts.Model,
			BaseURL:            opts.BaseURL,
			NativeWebSearch:    opts.NativeWebSearch,
			ReturnsPageContent: opts.ReturnsPageContent,
		},
	}
}

func (c *openAIClient) Info() ProviderInfo { return c.info }

func (c *openAIClient) Timeout() time.Duration { return c.opts.Timeout }

// wire* 是 OpenAI 兼容协议的网络表示。
type wireToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function wireCallFunc `json:"function"`
}

// wireCallFunc 是模型发起工具调用时随调用返回的函数名与参数。
type wireCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

type wireTool struct {
	Type      string         `json:"type"`
	Function  *wireToolFunc  `json:"function,omitempty"`
	WebSearch *wireWebSearch `json:"web_search,omitempty"`
}

type wireToolFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type wireWebSearch struct {
	Enable       bool `json:"enable"`
	SearchResult bool `json:"search_result"`
}

type wireRequest struct {
	Model       string        `json:"model"`
	Messages    []wireMessage `json:"messages"`
	Tools       []wireTool    `json:"tools,omitempty"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Stream      bool          `json:"stream"`
}

type wireResponse struct {
	Choices []struct {
		Message struct {
			Role      string         `json:"role"`
			Content   string         `json:"content"`
			ToolCalls []wireToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

func (c *openAIClient) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	body := wireRequest{
		Model:       c.opts.Model,
		Messages:    toWireMessages(req.Messages),
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}

	for _, t := range req.Tools {
		body.Tools = append(body.Tools, wireTool{
			Type: "function",
			Function: &wireToolFunc{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	// 服务端检索工具与函数工具可以并存；是否加入由调用方按能力声明决定。
	if req.NativeWebSearch {
		body.Tools = append(body.Tools, wireTool{
			Type:      "web_search",
			WebSearch: &wireWebSearch{Enable: true, SearchResult: true},
		})
		c.hadWeb = true
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("编码请求失败: %w", err)
	}

	url := strings.TrimRight(c.opts.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.opts.APIKey)
	httpReq.Header.Set("User-Agent", c.opts.UserAgent)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if readErr != nil {
		return nil, fmt.Errorf("读取响应失败: %w", readErr)
	}

	var parsed wireResponse
	decodeErr := json.Unmarshal(payload, &parsed)

	if resp.StatusCode != http.StatusOK {
		apiErr := &APIError{Status: resp.StatusCode, Body: truncate(string(payload), 800)}
		if decodeErr == nil && parsed.Error != nil {
			apiErr.Message = parsed.Error.Message
			apiErr.Code = parsed.Error.Code
			if apiErr.Code == "" {
				apiErr.Code = parsed.Error.Type
			}
		} else {
			apiErr.Message = truncate(string(payload), 300)
		}
		return nil, apiErr
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("解析响应失败: %w; 原文=%s", decodeErr, truncate(string(payload), 300))
	}
	if len(parsed.Choices) == 0 {
		if parsed.Error != nil {
			return nil, &APIError{Status: resp.StatusCode, Code: parsed.Error.Code, Message: parsed.Error.Message}
		}
		return nil, fmt.Errorf("响应中没有 choices")
	}

	choice := parsed.Choices[0]
	msg := Message{
		Role:    RoleAssistant,
		Content: choice.Message.Content,
	}
	native := false
	for _, tc := range choice.Message.ToolCalls {
		// 服务端工具（如 web_search）是不透明的：我们不重放它，
		// 只记录「发生过检索」这一事实，交由调用方决定是否还需要自建检索。
		if tc.Type != "" && tc.Type != "function" {
			native = true
			continue
		}
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}

	return &ChatResponse{
		Message:          msg,
		Usage:            parsed.Usage,
		FinishReason:     choice.FinishReason,
		NativeSearchUsed: native,
		Extra:            extractMessageExtra(payload),
	}, nil
}

// extractMessageExtra 把 choices[0].message 里我们没有建模的字段原样取出。
//
// 典型例子是 reasoning_content（思考内容），以及各家自定义的引用/检索字段。
// 不建模不等于要丢弃：日志与调试都依赖这些原始信息。
func extractMessageExtra(payload []byte) map[string]json.RawMessage {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		return nil
	}
	rawChoices, ok := top["choices"]
	if !ok {
		return nil
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil || len(choices) == 0 {
		return nil
	}
	rawMsg, ok := choices[0]["message"]
	if !ok {
		return nil
	}
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(rawMsg, &msg); err != nil {
		return nil
	}
	delete(msg, "role")
	delete(msg, "content")
	delete(msg, "tool_calls")
	if len(msg) == 0 {
		return nil
	}
	return msg
}

func toWireMessages(msgs []Message) []wireMessage {
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		wm := wireMessage{
			Role:       string(m.Role),
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		for _, tc := range m.ToolCalls {
			wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: wireCallFunc{
					Name:      tc.Name,
					Arguments: tc.Arguments,
				},
			})
		}
		out = append(out, wm)
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(截断)"
}
