// Package llmlog 把每一次模型调用追加写入本地 JSONL 日志。
//
// 设计取向（方案 A）：
//   - 请求侧记录「本次新增的消息全文」+「完整上下文的结构摘要（角色/长度/哈希/预览）」；
//   - 响应侧记录完整文本、工具调用、用量、以及我们没建模的原始字段（如 reasoning_content）；
//   - `full_request` 打开时额外保存完整上下文，用于离线回放。
//
// 它只依赖 llm 包，不依赖 agent/planner，因此通过装饰器接入：
//
//	client := llmlog.Wrap(llm.NewOpenAI(...), recorder, "planner")
//
// 这样智能体代码一行都不用改。
package llmlog

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"envgear/internal/llm"
)

// Options 是日志参数。
type Options struct {
	Enabled      bool
	Dir          string
	FullRequest  bool
	MaxLineBytes int
	MaxFileMB    int
	Redact       bool
}

// RequestView 是一次请求的可记录视图。
type RequestView struct {
	Temperature     float64       `json:"temperature"`
	MaxTokens       int           `json:"max_tokens"`
	NativeWebSearch bool          `json:"native_web_search"`
	ToolCount       int           `json:"tool_count"`
	ContextChars    int           `json:"context_chars"`
	MessagesTotal   int           `json:"messages_total"`
	NewFrom         int           `json:"new_from"`
	ContextReset    bool          `json:"context_reset,omitempty"`
	NewMessages     []MessageView `json:"new_messages"`
	Messages        []MessageView `json:"messages,omitempty"`
}

// MessageView 是一条消息的视图。
type MessageView struct {
	Role       string         `json:"role"`
	Chars      int            `json:"chars"`
	SHA1       string         `json:"sha1"`
	Preview    string         `json:"preview,omitempty"`
	Content    string         `json:"content,omitempty"`
	ToolCalls  []ToolCallView `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

// ToolCallView 是一次工具调用。
type ToolCallView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ResponseView 是一次响应的视图。
type ResponseView struct {
	Content          string                     `json:"content"`
	ToolCalls        []ToolCallView             `json:"tool_calls,omitempty"`
	FinishReason     string                     `json:"finish_reason"`
	Usage            llm.Usage                  `json:"usage"`
	NativeSearchUsed bool                       `json:"native_search_used"`
	Extra            map[string]json.RawMessage `json:"extra,omitempty"`
}

// ErrorView 是一次调用失败。
type ErrorView struct {
	Status    int    `json:"status,omitempty"`
	Code      string `json:"code,omitempty"`
	Message   string `json:"message"`
	Transient bool   `json:"transient"`
}

// CallEntry 是日志里的一行。
type CallEntry struct {
	Seq       int           `json:"seq"`
	TS        string        `json:"ts"`
	Agent     string        `json:"agent"`
	Provider  string        `json:"provider"`
	Model     string        `json:"model"`
	Attempt   int           `json:"attempt"`
	LatencyMS int64         `json:"latency_ms"`
	Request   RequestView   `json:"request"`
	Response  *ResponseView `json:"response,omitempty"`
	Error     *ErrorView    `json:"error,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
}

// Recorder 负责把调用记录追加写入磁盘。
//
// 它容忍 nil 接收者：日志未启用时所有方法都是安全的空操作，
// 调用方不需要到处判断。
type Recorder struct {
	opts Options

	mu           sync.Mutex
	file         *os.File
	fileIdx      int
	written      int64
	seq          int
	toolsWritten bool
	closed       bool

	writeErrors int
	lastErr     string
}

// New 创建记录器。Enabled 为 false 时返回 (nil, nil)，后续调用都变成空操作。
func New(opts Options) (*Recorder, error) {
	if !opts.Enabled {
		return nil, nil
	}
	if opts.Dir == "" {
		return nil, fmt.Errorf("llm 日志目录为空")
	}
	if opts.MaxLineBytes <= 0 {
		opts.MaxLineBytes = 1 << 20
	}
	if opts.MaxFileMB <= 0 {
		opts.MaxFileMB = 64
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 llm 日志目录失败: %w", err)
	}
	return &Recorder{opts: opts}, nil
}

// Enabled 判断日志是否真的在记录。nil 接收者返回 false。
func (r *Recorder) Enabled() bool { return r != nil }

// Dir 返回日志目录。
func (r *Recorder) Dir() string {
	if r == nil {
		return ""
	}
	return r.opts.Dir
}

// Stats 返回写入统计，供调用方在阶段结束时打印。
func (r *Recorder) Stats() (calls int, writeErrors int, lastErr string) {
	if r == nil {
		return 0, 0, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq, r.writeErrors, r.lastErr
}

// Close 关闭当前文件。
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}

// WriteCall 追加一条调用记录。
func (r *Recorder) WriteCall(e CallEntry) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.seq++
	e.Seq = r.seq
	if e.TS == "" {
		e.TS = time.Now().Format(time.RFC3339Nano)
	}
	line, err := r.render(e)
	if err != nil {
		r.noteError(err)
		return err
	}
	if err := r.appendLine(line); err != nil {
		r.noteError(err)
		return err
	}
	return nil
}

func (r *Recorder) noteError(err error) {
	r.writeErrors++
	r.lastErr = err.Error()
}

// render 序列化一行，超限时逐级收缩，保证日志写入不会因为超大内容失败。
func (r *Recorder) render(e CallEntry) ([]byte, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if len(b) <= r.opts.MaxLineBytes {
		return r.maybeRedact(b), nil
	}

	// 第一级收缩：把正文裁到 2000 字节。
	for i := range e.Request.NewMessages {
		e.Request.NewMessages[i].Content = clip(e.Request.NewMessages[i].Content, 2000)
	}
	for i := range e.Request.Messages {
		e.Request.Messages[i].Content = clip(e.Request.Messages[i].Content, 2000)
	}
	if e.Response != nil {
		e.Response.Content = clip(e.Response.Content, 2000)
		for i := range e.Response.ToolCalls {
			e.Response.ToolCalls[i].Arguments = clip(e.Response.ToolCalls[i].Arguments, 1000)
		}
	}
	b, err = json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if len(b) <= r.opts.MaxLineBytes {
		return r.maybeRedact(b), nil
	}

	// 第二级收缩：只留元信息。
	e.Truncated = true
	e.Request.NewMessages = nil
	e.Request.Messages = nil
	e.Response = nil
	b, err = json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if len(b) > r.opts.MaxLineBytes {
		b = b[:r.opts.MaxLineBytes]
	}
	return r.maybeRedact(b), nil
}

var (
	reSecretKey = regexp.MustCompile(`sk-[A-Za-z0-9_\-]{12,}`)
	reBearer    = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-]{12,}`)
)

func (r *Recorder) maybeRedact(b []byte) []byte {
	if !r.opts.Redact {
		return b
	}
	b = reSecretKey.ReplaceAll(b, []byte("sk-<REDACTED>"))
	b = reBearer.ReplaceAll(b, []byte("${1}<REDACTED>"))
	return b
}

func (r *Recorder) appendLine(line []byte) error {
	if err := r.ensureFile(); err != nil {
		return err
	}
	limit := int64(r.opts.MaxFileMB) << 20
	if r.written > 0 && r.written+int64(len(line))+1 > limit {
		r.rotate()
		if err := r.ensureFile(); err != nil {
			return err
		}
	}
	n, err := r.file.Write(append(line, '\n'))
	r.written += int64(n)
	return err
}

func (r *Recorder) ensureFile() error {
	if r.file != nil {
		return nil
	}
	path := filepath.Join(r.opts.Dir, fmt.Sprintf("calls-%03d.jsonl", r.fileIdx))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("打开日志文件失败: %w", err)
	}
	r.file = f
	return nil
}

func (r *Recorder) rotate() {
	if r.file != nil {
		_ = r.file.Close()
		r.file = nil
	}
	r.fileIdx++
	r.written = 0
}

// WriteTools 把本次会话的工具清单写一份到 tools.json（只写一次）。
func (r *Recorder) WriteTools(specs []llm.ToolSpec) {
	if r == nil || len(specs) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.toolsWritten {
		return
	}
	type toolView struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	views := make([]toolView, 0, len(specs))
	for _, s := range specs {
		views = append(views, toolView{Name: s.Name, Description: s.Description, Parameters: s.Parameters})
	}
	b, err := json.MarshalIndent(views, "", "  ")
	if err != nil {
		r.noteError(err)
		return
	}
	if err := os.WriteFile(filepath.Join(r.opts.Dir, "tools.json"), r.maybeRedact(b), 0o644); err != nil {
		r.noteError(err)
		return
	}
	r.toolsWritten = true
}

// -----------------------------------------------------------------------------
// 小工具
// -----------------------------------------------------------------------------

func shortHash(s string) string {
	if s == "" {
		return "empty"
	}
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

func preview(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func clip(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("…[截断，原始 %d 字节]", len(s))
}
