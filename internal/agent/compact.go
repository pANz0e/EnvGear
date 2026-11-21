package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"envgear/internal/llm"
	"envgear/internal/prompts"
)

// estimateChars 粗略估算上下文体积。按字符计比按 token 计更好实现，
// 阈值取「字符数」即可（约 4 字符 = 1 token）。
func estimateChars(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += len(m.Content) + 32
		for _, tc := range m.ToolCalls {
			total += len(tc.Name) + len(tc.Arguments) + 16
		}
	}
	return total
}

func leadingSystem(msgs []llm.Message) int {
	n := 0
	for n < len(msgs) && msgs[n].Role == llm.RoleSystem {
		n++
	}
	return n
}

// compactIfNeeded 在超过阈值时压缩历史。
func (a *Agent) compactIfNeeded(ctx context.Context, msgs *[]llm.Message) (bool, error) {
	if estimateChars(*msgs) <= a.opts.MaxContextChar {
		return false, nil
	}
	return a.compact(ctx, msgs, a.opts.KeepRecent)
}

// forceCompact 是上下文超长报错后的补救：先削工具输出，再压缩历史。
func (a *Agent) forceCompact(ctx context.Context, msgs *[]llm.Message) (bool, error) {
	changed := false
	for i := range *msgs {
		if (*msgs)[i].Role == llm.RoleTool && len((*msgs)[i].Content) > 1500 {
			(*msgs)[i].Content = (*msgs)[i].Content[:1500] + "\n...[为降低上下文体积已截断]"
			changed = true
		}
	}
	if estimateChars(*msgs) <= a.opts.MaxContextChar {
		return changed, nil
	}
	compacted, err := a.compact(ctx, msgs, 2)
	return changed || compacted, err
}

// compact 把中间一段历史替换成摘要。
func (a *Agent) compact(ctx context.Context, msgs *[]llm.Message, keepRecent int) (bool, error) {
	if keepRecent < 1 {
		keepRecent = 1
	}
	cur := *msgs
	if len(cur) < 4 {
		return false, nil
	}

	head := leadingSystem(cur)
	// 保留第一条用户消息（任务原文），避免压缩把需求压没了。
	if head < len(cur) && cur[head].Role == llm.RoleUser {
		head++
	}
	cut := pickCut(cur, head, keepRecent)
	if cut <= head+1 {
		return false, nil
	}

	chunk := cur[head:cut]
	summary, err := a.summarize(ctx, chunk)
	if err != nil {
		return false, err
	}

	next := make([]llm.Message, 0, len(cur)-len(chunk)+1)
	next = append(next, cur[:head]...)
	next = append(next, llm.Message{
		Role: llm.RoleUser,
		Content: "[此前的执行过程已压缩为摘要，任务要求见上文]\n" +
			summary + "\n[摘要结束，请基于摘要与后续消息继续]",
	})
	next = append(next, cur[cut:]...)
	*msgs = next

	a.log.Info("上下文已压缩",
		"before_chars", estimateChars(cur),
		"after_chars", estimateChars(next),
		"dropped_messages", len(chunk))
	return true, nil
}

// pickCut 找一个安全的切点：切点之后的消息不能以工具消息开头，
// 否则会留下没有对应调用的工具结果，导致请求非法。
func pickCut(msgs []llm.Message, head, keepRecent int) int {
	latest := len(msgs) - keepRecent
	if latest > len(msgs)-1 {
		latest = len(msgs) - 1
	}
	for i := latest; i > head+1; i-- {
		if msgs[i].Role != llm.RoleTool {
			return i
		}
	}
	return 0
}

// summarize 让模型把一段历史压成摘要。
func (a *Agent) summarize(ctx context.Context, chunk []llm.Message) (string, error) {
	note, err := a.opts.Prompts.Get(prompts.CompactionNote)
	if err != nil {
		return "", err
	}
	transcript := renderTranscript(chunk)
	req := llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: note},
			{Role: llm.RoleUser, Content: transcript},
		},
		Temperature: 0,
		MaxTokens:   1800,
	}

	var lastErr error
	for i := 0; i < 2; i++ {
		resp, callErr := a.opts.Client.Chat(ctx, req)
		if callErr == nil {
			out := strings.TrimSpace(resp.Message.Content)
			if out == "" {
				return "", fmt.Errorf("摘要为空")
			}
			return out, nil
		}
		lastErr = callErr
		if !llm.IsTransient(callErr) {
			break
		}
		select {
		case <-time.After(time.Duration(i+1) * time.Second):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "", fmt.Errorf("生成摘要失败: %w", lastErr)
}

// renderTranscript 把消息渲染成适合喂给摘要模型的纯文本。
func renderTranscript(chunk []llm.Message) string {
	var b strings.Builder
	for _, m := range chunk {
		switch m.Role {
		case llm.RoleAssistant:
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(&b, "### 助手\n%s\n\n", clip(m.Content, 2000))
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "### 助手调用工具 %s\n参数: %s\n\n", tc.Name, clip(tc.Arguments, 500))
			}
		case llm.RoleTool:
			fmt.Fprintf(&b, "### 工具 %s 结果\n%s\n\n", m.Name, clip(m.Content, 900))
		case llm.RoleUser:
			fmt.Fprintf(&b, "### 用户\n%s\n\n", clip(m.Content, 3000))
		default:
			fmt.Fprintf(&b, "### %s\n%s\n\n", m.Role, clip(m.Content, 1000))
		}
	}
	return b.String()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(截断)"
}
