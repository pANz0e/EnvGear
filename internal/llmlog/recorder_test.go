package llmlog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"envgear/internal/llm"
)

// fakeClient 是最小的 llm.Client 替身。
type fakeClient struct {
	resp *llm.ChatResponse
	err  error
}

func (f *fakeClient) Chat(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	return f.resp, f.err
}
func (f *fakeClient) Info() llm.ProviderInfo { return llm.ProviderInfo{Name: "fake", Model: "m1"} }
func (f *fakeClient) Timeout() time.Duration { return 0 }

func newFakeOK() *fakeClient {
	return &fakeClient{resp: &llm.ChatResponse{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: "好的",
			ToolCalls: []llm.ToolCall{
				{ID: "call_1", Name: "fs_list", Arguments: `{"path":"."}`},
			},
		},
		Usage:        llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		FinishReason: "tool_calls",
		Extra:        map[string]json.RawMessage{"reasoning_content": json.RawMessage(`"我在想"`)},
	}}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取日志失败: %v", err)
	}
	var out []string
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(ln) != "" {
			out = append(out, ln)
		}
	}
	return out
}

func TestRecorderWritesOneLinePerCall(t *testing.T) {
	dir := t.TempDir()
	rec, err := New(Options{Enabled: true, Dir: dir, Redact: true})
	if err != nil {
		t.Fatalf("创建记录器失败: %v", err)
	}
	client := Wrap(newFakeOK(), rec, "planner")

	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "system prompt"},
		{Role: llm.RoleUser, Content: "task"},
	}
	if _, err := client.Chat(context.Background(), llm.ChatRequest{Messages: msgs}); err != nil {
		t.Fatalf("第一次调用失败: %v", err)
	}
	// 第二次上下文更长：assistant + tool 结果追加在尾部。
	msgs = append(msgs,
		llm.Message{Role: llm.RoleAssistant, Content: "好的"},
		llm.Message{Role: llm.RoleTool, ToolCallID: "call_1", Name: "fs_list", Content: "a.txt"},
	)
	if _, err := client.Chat(context.Background(), llm.ChatRequest{Messages: msgs}); err != nil {
		t.Fatalf("第二次调用失败: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}

	lines := readLines(t, filepath.Join(dir, "calls-000.jsonl"))
	if len(lines) != 2 {
		t.Fatalf("应有 2 行日志，实际 %d", len(lines))
	}

	var first, second CallEntry
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("第一行不是合法 JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("第二行不是合法 JSON: %v", err)
	}

	if first.Seq != 1 || second.Seq != 2 {
		t.Errorf("序号应为 1/2，实际 %d/%d", first.Seq, second.Seq)
	}
	if len(first.Request.NewMessages) != 2 {
		t.Errorf("首次调用应把全部消息算作新增，实际 %d 条", len(first.Request.NewMessages))
	}
	if len(second.Request.NewMessages) != 2 {
		t.Errorf("第二次调用只应记录尾部 2 条新增，实际 %d 条", len(second.Request.NewMessages))
	}
	if second.Request.NewFrom != 2 {
		t.Errorf("第二行 new_from 应为 2，实际 %d", second.Request.NewFrom)
	}
	if second.Request.MessagesTotal != 4 {
		t.Errorf("消息总数应为 4，实际 %d", second.Request.MessagesTotal)
	}
}

func TestResponseFieldsAreRecorded(t *testing.T) {
	dir := t.TempDir()
	rec, _ := New(Options{Enabled: true, Dir: dir, Redact: true})
	client := Wrap(newFakeOK(), rec, "planner")

	if _, err := client.Chat(context.Background(), llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
	}); err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	_ = rec.Close()

	lines := readLines(t, filepath.Join(dir, "calls-000.jsonl"))
	if len(lines) != 1 {
		t.Fatalf("应有 1 行，实际 %d", len(lines))
	}
	var e CallEntry
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatalf("不是合法 JSON: %v", err)
	}
	if e.Response == nil {
		t.Fatal("响应不应为空")
	}
	if e.Response.Content != "好的" {
		t.Errorf("响应文本应为「好的」，实际 %q", e.Response.Content)
	}
	if len(e.Response.ToolCalls) != 1 || e.Response.ToolCalls[0].Name != "fs_list" {
		t.Errorf("工具调用未正确记录: %+v", e.Response.ToolCalls)
	}
	if e.Response.Usage.TotalTokens != 15 {
		t.Errorf("用量应为 15，实际 %d", e.Response.Usage.TotalTokens)
	}
	// 未建模字段（思考内容）必须被保留下来，而不是丢掉。
	if _, ok := e.Response.Extra["reasoning_content"]; !ok {
		t.Errorf("reasoning_content 应被记录到 extra 里，实际 %+v", e.Response.Extra)
	}
}

func TestContextResetAfterCompaction(t *testing.T) {
	dir := t.TempDir()
	rec, _ := New(Options{Enabled: true, Dir: dir, Redact: true})
	client := Wrap(newFakeOK(), rec, "planner")

	long := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "task"},
		{Role: llm.RoleAssistant, Content: "a1"},
		{Role: llm.RoleTool, Content: "t1"},
	}
	if _, err := client.Chat(context.Background(), llm.ChatRequest{Messages: long}); err != nil {
		t.Fatal(err)
	}
	// 模拟压缩：条数变少，末尾消息也变了。
	short := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "task"},
		{Role: llm.RoleUser, Content: "[摘要] 之前做了什么"},
		{Role: llm.RoleAssistant, Content: "a2"},
	}
	if _, err := client.Chat(context.Background(), llm.ChatRequest{Messages: short}); err != nil {
		t.Fatal(err)
	}
	_ = rec.Close()

	lines := readLines(t, filepath.Join(dir, "calls-000.jsonl"))
	var e CallEntry
	if err := json.Unmarshal([]byte(lines[1]), &e); err != nil {
		t.Fatalf("不是合法 JSON: %v", err)
	}
	if !e.Request.ContextReset {
		t.Error("压缩后应标记 context_reset")
	}
	if len(e.Request.NewMessages) != len(short) {
		t.Errorf("压缩后应整段重记（%d 条），实际 %d 条", len(short), len(e.Request.NewMessages))
	}
}

func TestRedactsSecrets(t *testing.T) {
	dir := t.TempDir()
	rec, _ := New(Options{Enabled: true, Dir: dir, Redact: true})
	fake := newFakeOK()
	fake.resp.Message.Content = "你的密钥是 sk-abcdefghijklmnop1234 别泄漏"
	client := Wrap(fake, rec, "planner")

	if _, err := client.Chat(context.Background(), llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "key=sk-zzzzzzzzzzzzzzzz9999"}},
	}); err != nil {
		t.Fatal(err)
	}
	_ = rec.Close()

	raw, err := os.ReadFile(filepath.Join(dir, "calls-000.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, "sk-abcdefghijklmnop1234") || strings.Contains(s, "sk-zzzzzzzzzzzzzzzz9999") {
		t.Error("日志里不应出现明文密钥")
	}
	if !strings.Contains(s, "<REDACTED>") {
		t.Error("应当留下脱敏标记")
	}
}

func TestWrapDisabledReturnsInnerClient(t *testing.T) {
	inner := newFakeOK()
	got := Wrap(inner, nil, "planner")
	if got != llm.Client(inner) {
		t.Fatal("日志关闭时应原样返回内部客户端")
	}
}

func TestNilRecorderMethodsAreSafe(t *testing.T) {
	var rec *Recorder
	if rec.Enabled() {
		t.Error("nil 接收者应视为未启用")
	}
	if err := rec.WriteCall(CallEntry{}); err != nil {
		t.Errorf("nil 接收者写入应无错误: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Errorf("nil 接收者关闭应无错误: %v", err)
	}
	if calls, _, _ := rec.Stats(); calls != 0 {
		t.Error("nil 接收者统计应为 0")
	}
}

func TestOversizedLineIsShrunk(t *testing.T) {
	dir := t.TempDir()
	rec, _ := New(Options{Enabled: true, Dir: dir, Redact: false, MaxLineBytes: 512})
	client := Wrap(newFakeOK(), rec, "planner")

	huge := strings.Repeat("x", 20000)
	if _, err := client.Chat(context.Background(), llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: huge}},
	}); err != nil {
		t.Fatal(err)
	}
	_ = rec.Close()

	lines := readLines(t, filepath.Join(dir, "calls-000.jsonl"))
	if len(lines) != 1 {
		t.Fatalf("应有 1 行，实际 %d", len(lines))
	}
	if len(lines[0]) > 512 {
		t.Errorf("单行应被压到 512 字节以内，实际 %d", len(lines[0]))
	}
}

func TestErrorIsRecorded(t *testing.T) {
	dir := t.TempDir()
	rec, _ := New(Options{Enabled: true, Dir: dir, Redact: true})
	client := Wrap(&fakeClient{err: &llm.APIError{Status: 429, Code: "rate_limit", Message: "too many"}}, rec, "planner")

	if _, err := client.Chat(context.Background(), llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
	}); err == nil {
		t.Fatal("应当返回错误")
	}
	_ = rec.Close()

	lines := readLines(t, filepath.Join(dir, "calls-000.jsonl"))
	var e CallEntry
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatalf("不是合法 JSON: %v", err)
	}
	if e.Error == nil {
		t.Fatal("错误应被记录")
	}
	if e.Error.Status != 429 || !e.Error.Transient {
		t.Errorf("错误分类不对: %+v", e.Error)
	}
	if e.Response != nil {
		t.Error("失败时不应有响应体")
	}
}

func TestToolsAreWrittenOnce(t *testing.T) {
	dir := t.TempDir()
	rec, _ := New(Options{Enabled: true, Dir: dir, Redact: true})
	client := Wrap(newFakeOK(), rec, "planner")

	specs := []llm.ToolSpec{
		{Name: "fs_list", Description: "列出目录", Parameters: json.RawMessage(`{"type":"object"}`)},
	}
	for i := 0; i < 3; i++ {
		if _, err := client.Chat(context.Background(), llm.ChatRequest{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
			Tools:    specs,
		}); err != nil {
			t.Fatal(err)
		}
	}
	_ = rec.Close()

	raw, err := os.ReadFile(filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("tools.json 应当存在: %v", err)
	}
	if !strings.Contains(string(raw), "fs_list") {
		t.Error("tools.json 应包含工具名")
	}
}
