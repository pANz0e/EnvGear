package llmlog

import (
	"context"
	"errors"
	"time"

	"envgear/internal/llm"
)

// convState 记录某个会话上次被记录到的位置。
//
// 用「首条消息（系统提示词）的哈希」作为会话标识：规划器与子智能体的系统提示词不同，
// 因此共享同一个客户端也不会把两个会话的增量算混。
type convState struct {
	lastLen  int
	lastHash string
}

// recordingClient 是 llm.Client 的日志装饰器。
type recordingClient struct {
	inner llm.Client
	rec   *Recorder
	agent string
	convs map[string]*convState
}

// Wrap 用日志装饰器包住一个客户端。recorder 为 nil（日志关闭）时原样返回。
func Wrap(inner llm.Client, rec *Recorder, agent string) llm.Client {
	if inner == nil {
		return inner
	}
	if !rec.Enabled() {
		return inner
	}
	if agent == "" {
		agent = "agent"
	}
	return &recordingClient{
		inner: inner,
		rec:   rec,
		agent: agent,
		convs: map[string]*convState{},
	}
}

func (c *recordingClient) Info() llm.ProviderInfo { return c.inner.Info() }

func (c *recordingClient) Timeout() time.Duration { return c.inner.Timeout() }

func (c *recordingClient) Chat(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	start := time.Now()
	resp, err := c.inner.Chat(ctx, req)
	latency := time.Since(start)

	// 日志绝不能影响主流程：任何记录失败都只记内部统计。
	c.record(ctx, req, resp, err, latency)
	return resp, err
}

func (c *recordingClient) record(ctx context.Context, req llm.ChatRequest,
	resp *llm.ChatResponse, callErr error, latency time.Duration) {

	info := c.inner.Info()
	entry := CallEntry{
		Agent:     c.agent,
		Provider:  info.Name,
		Model:     info.Model,
		Attempt:   llm.AttemptFrom(ctx),
		LatencyMS: latency.Milliseconds(),
		Request:   c.buildRequestView(req),
	}
	if resp != nil {
		entry.Response = buildResponseView(resp)
	}
	if callErr != nil {
		entry.Error = buildErrorView(callErr)
	}

	c.rec.WriteTools(req.Tools)
	_ = c.rec.WriteCall(entry)
}

func (c *recordingClient) buildRequestView(req llm.ChatRequest) RequestView {
	v := RequestView{
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		NativeWebSearch: req.NativeWebSearch,
		ToolCount:       len(req.Tools),
		MessagesTotal:   len(req.Messages),
	}
	for _, m := range req.Messages {
		v.ContextChars += len(m.Content)
	}

	from, reset := c.locate(req.Messages)
	v.NewFrom = from
	v.ContextReset = reset

	for i, m := range req.Messages {
		mv := messageView(m, false)
		if i >= from {
			mv = messageView(m, true) // 新增消息记全文，这是排查时真正要看的东西
			v.NewMessages = append(v.NewMessages, mv)
		}
		if c.rec.opts.FullRequest {
			mv = messageView(m, true)
		}
		v.Messages = append(v.Messages, mv)
	}
	if len(v.Messages) == 0 {
		v.Messages = nil
	}
	return v
}

// locate 计算「本次新增从第几条开始」。
//
// 三种情况：
//  1. 首次调用该会话 → 全部算新增；
//  2. 上下文在增长且上一条消息没变 → 只记尾部新增；
//  3. 上下文被压缩过（长度变小或上一条消息变了）→ 视为重置，整段重记。
//
// 第 3 种情况会重复记录一些内容，但比「增量算错、日志失真」要好。
func (c *recordingClient) locate(msgs []llm.Message) (from int, reset bool) {
	key := convKey(msgs)

	prev, had := c.convs[key]
	if had && prev.lastLen > 0 && prev.lastLen <= len(msgs) {
		if hashMessage(msgs[prev.lastLen-1]) == prev.lastHash {
			from = prev.lastLen
		} else {
			reset = true
		}
	} else if had && prev.lastLen > len(msgs) {
		reset = true
	}

	lastHash := ""
	if len(msgs) > 0 {
		lastHash = hashMessage(msgs[len(msgs)-1])
	}
	c.convs[key] = &convState{lastLen: len(msgs), lastHash: lastHash}
	return from, reset
}

func convKey(msgs []llm.Message) string {
	if len(msgs) == 0 {
		return "empty"
	}
	return shortHash(string(msgs[0].Role) + "\x00" + msgs[0].Content)
}

func hashMessage(m llm.Message) string {
	return shortHash(string(m.Role) + "\x00" + m.Content + "\x00" + m.ToolCallID)
}

func messageView(m llm.Message, full bool) MessageView {
	v := MessageView{
		Role:       string(m.Role),
		Chars:      len(m.Content),
		SHA1:       shortHash(m.Content),
		ToolCallID: m.ToolCallID,
		Name:       m.Name,
	}
	if full {
		v.Content = clip(m.Content, 40000)
	} else {
		v.Preview = preview(m.Content, 120)
	}
	for _, tc := range m.ToolCalls {
		v.ToolCalls = append(v.ToolCalls, ToolCallView{
			ID:        tc.ID,
			Name:      tc.Name,
			Arguments: clip(tc.Arguments, 8000),
		})
	}
	return v
}

func buildResponseView(resp *llm.ChatResponse) *ResponseView {
	v := &ResponseView{
		Content:          clip(resp.Message.Content, 40000),
		FinishReason:     resp.FinishReason,
		Usage:            resp.Usage,
		NativeSearchUsed: resp.NativeSearchUsed,
		Extra:            resp.Extra,
	}
	for _, tc := range resp.Message.ToolCalls {
		v.ToolCalls = append(v.ToolCalls, ToolCallView{
			ID:        tc.ID,
			Name:      tc.Name,
			Arguments: clip(tc.Arguments, 8000),
		})
	}
	return v
}

func buildErrorView(err error) *ErrorView {
	view := &ErrorView{
		Message:   clip(err.Error(), 4000),
		Transient: llm.IsTransient(err),
	}
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) {
		view.Status = apiErr.Status
		view.Code = apiErr.Code
	}
	return view
}
