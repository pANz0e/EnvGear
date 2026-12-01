package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// -----------------------------------------------------------------------------
// 后端选择：换服务商只改配置
// -----------------------------------------------------------------------------

func TestResolveKind(t *testing.T) {
	cases := []struct {
		kind, provider, baseURL, want string
	}{
		{"deepseek", "x", "https://api.deepseek.com/v1", "deepseek"},
		{"responses", "x", "https://api.deepseek.com/v1", "responses"},
		// auto：认工作空间域名
		{"", "bailian", "https://ws-abc.cn-beijing.maas.aliyuncs.com/compatible-mode/v1", "responses"},
		{"auto", "any", "https://dashscope.aliyuncs.com/compatible-mode/v1", "responses"},
		// auto：DeepSeek 保持历史行为
		{"", "deepseek", "https://api.deepseek.com/v1", "deepseek"},
		// 认不出来按 deepseek（历史默认）
		{"", "custom", "https://example.com/v1", "deepseek"},
		{"none", "x", "https://x/v1", "none"},
	}
	for _, c := range cases {
		got := ResolveKind(c.kind, c.provider, c.baseURL)
		if got != c.want {
			t.Errorf("ResolveKind(%q,%q,%q) = %q, 期望 %q", c.kind, c.provider, c.baseURL, got, c.want)
		}
	}
}

// responses 形状必须有模型名，否则无法构造。
func TestNewRetrieverRequiresModelForResponses(t *testing.T) {
	_, _, err := NewRetriever(RetrievalOptions{
		Kind:    KindResponses,
		BaseURL: "https://x/v1",
	})
	if err == nil {
		t.Fatal("responses 后端缺少 model 应当报错")
	}
	if !strings.Contains(err.Error(), "模型名") {
		t.Errorf("错误信息应说明缺少模型名: %v", err)
	}
}

// 未知 kind 不能被静默改写。
func TestNewRetrieverRejectsUnknownKind(t *testing.T) {
	_, _, err := NewRetriever(RetrievalOptions{Kind: "gemini", BaseURL: "https://x/v1"})
	if err == nil {
		t.Fatal("未知 kind 应当报错")
	}
	if !strings.Contains(err.Error(), "未知的检索后端种类") {
		t.Errorf("错误信息应指出种类未知: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Responses 检索：请求形状与结果解析
// -----------------------------------------------------------------------------

// fakeResponses 起一个假服务端，把收到的请求体传回给调用方断言。
func fakeResponses(t *testing.T, respBody string, status int) (*httptest.Server, *map[string]any) {
	t.Helper()
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("请求路径应为 /responses，实际 %s", r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("缺少 Bearer 鉴权头")
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

const searchRespJSON = `{
  "id": "resp_1", "status": "completed", "model": "deepseek-v4.1-flash",
  "output": [
    {"type": "reasoning", "id": "r1"},
    {"type": "web_search_call", "id": "ws1", "status": "completed",
     "action": {"query": "CVE-2021-22205", "type": "search", "sources": [
        {"type":"url","url":"https://nvd.nist.gov/vuln/detail/CVE-2021-22205"},
        {"type":"url","url":"https://github.com/vulhub/vulhub/tree/master/gitlab/CVE-2021-22205"},
        {"type":"url","url":"https://nvd.nist.gov/vuln/detail/CVE-2021-22205"}
     ]}},
    {"type": "message", "id": "m1", "role": "assistant", "content": [
       {"type":"output_text","text":"- NVD GitLab ExifTool RCE — https://nvd.nist.gov/vuln/detail/CVE-2021-22205\n- Vulhub 复现环境 — https://github.com/vulhub/vulhub/tree/master/gitlab/CVE-2021-22205"}
    ]}
  ],
  "usage": {"input_tokens": 100, "output_tokens": 20, "total_tokens": 120,
            "x_tools": {"web_search": {"count": 1}}}
}`

// Search 要拿到结构化来源，并把模型给的标题对齐上去；重复 URL 去重。
func TestResponsesSearchParsesSourcesAndTitles(t *testing.T) {
	srv, got := fakeResponses(t, searchRespJSON, http.StatusOK)

	r := &ResponsesRetrieval{
		BaseURL: srv.URL,
		APIKey:  "k",
		Model:   "deepseek-v4.1-flash",
		Count:   8,
	}
	res, err := r.Search(context.Background(), "CVE-2021-22205", 8)
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("应去重后返回 2 条，实际 %d: %+v", len(res), res)
	}
	if res[0].URL != "https://nvd.nist.gov/vuln/detail/CVE-2021-22205" {
		t.Errorf("第一条 URL 不对: %s", res[0].URL)
	}
	if !strings.Contains(res[0].Title, "NVD") {
		t.Errorf("标题应从模型文本对齐出来，实际 %q", res[0].Title)
	}
	if res[1].URL == "" {
		t.Error("第二条缺少 URL")
	}

	// 请求形状：必须带 web_search 工具与模型名
	if (*got)["model"] != "deepseek-v4.1-flash" {
		t.Errorf("请求应带 model，实际 %v", (*got)["model"])
	}
	toolsRaw, _ := json.Marshal((*got)["tools"])
	if !strings.Contains(string(toolsRaw), "web_search") {
		t.Errorf("请求 tools 里应有 web_search: %s", toolsRaw)
	}
}

// 模型没给「标题 — URL」文本时，用 URL 推断标题，不能留空。
func TestResponsesSearchFallsBackToURLTitle(t *testing.T) {
	body := `{"status":"completed","output":[
	  {"type":"web_search_call","action":{"query":"q","sources":[{"type":"url","url":"https://www.example.com/a/b/page.html"}]}}]}`
	srv, _ := fakeResponses(t, body, http.StatusOK)

	r := &ResponsesRetrieval{BaseURL: srv.URL, APIKey: "k", Model: "m"}
	res, err := r.Search(context.Background(), "q", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 {
		t.Fatalf("应有 1 条结果，实际 %d", len(res))
	}
	if !strings.Contains(res[0].Title, "example.com") {
		t.Errorf("标题应由 URL 推断，实际 %q", res[0].Title)
	}
}

// Fetch 必须同时声明 web_search 与 web_extractor，并取 web_extractor_call.output。
func TestResponsesFetchUsesExtractor(t *testing.T) {
	body := `{"status":"completed","output":[
	  {"type":"web_extractor_call","urls":["https://x/y"],"goal":"g","output":"EXTRACTED BODY TEXT"},
	  {"type":"message","content":[{"type":"output_text","text":"摘要版"}]}
	]}`
	srv, got := fakeResponses(t, body, http.StatusOK)

	r := &ResponsesRetrieval{BaseURL: srv.URL, APIKey: "k", Model: "m"}
	page, err := r.Fetch(context.Background(), "https://x/y")
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	if page.Content != "EXTRACTED BODY TEXT" {
		t.Errorf("应取 extractor 正文，实际 %q", page.Content)
	}
	if page.Backend != "bailian-responses" {
		t.Errorf("backend 应为 bailian-responses，实际 %q", page.Backend)
	}

	toolsRaw, _ := json.Marshal((*got)["tools"])
	if !strings.Contains(string(toolsRaw), "web_extractor") || !strings.Contains(string(toolsRaw), "web_search") {
		t.Errorf("抓取必须同时声明 web_search 与 web_extractor: %s", toolsRaw)
	}
	if (*got)["enable_thinking"] != true {
		t.Errorf("抓取应开启思考模式: %v", (*got)["enable_thinking"])
	}
}

// 服务端错误要把 message 透出来，而不是只报 HTTP 状态码。
func TestResponsesErrorSurfaced(t *testing.T) {
	body := `{"error":{"type":"InvalidParameter","message":"The web_extractor tool must be executed with web_search tool."}}`
	srv, _ := fakeResponses(t, body, http.StatusBadRequest)

	r := &ResponsesRetrieval{BaseURL: srv.URL, APIKey: "k", Model: "m"}
	_, err := r.Fetch(context.Background(), "https://x/y")
	if err == nil {
		t.Fatal("应当返回错误")
	}
	if !strings.Contains(err.Error(), "web_extractor") {
		t.Errorf("错误信息应包含服务端原文: %v", err)
	}
}

// -----------------------------------------------------------------------------
// 保底降级
// -----------------------------------------------------------------------------

type stubBackend struct {
	name   string
	res    []SearchResult
	err    error
	called int
}

func (s *stubBackend) Name() string { return s.name }
func (s *stubBackend) Search(context.Context, string, int) ([]SearchResult, error) {
	s.called++
	return s.res, s.err
}

// 主后端失败 → 用保底后端；名字里要能看出两个后端。
func TestFallbackUsesSecondaryOnError(t *testing.T) {
	primary := &stubBackend{name: "bailian-responses", err: errors.New("boom")}
	secondary := &stubBackend{name: "duckduckgo", res: []SearchResult{{Title: "t", URL: "u"}}}

	fb := WithFallback(primary, secondary)
	if fb.Name() != "bailian-responses+duckduckgo" {
		t.Errorf("未调用前应列出两个后端，实际 %q", fb.Name())
	}
	res, err := fb.Search(context.Background(), "q", 5)
	if fb.Name() != "duckduckgo" {
		t.Errorf("降级后 Name() 应只报实际后端，实际 %q", fb.Name())
	}
	if err != nil {
		t.Fatalf("应降级成功: %v", err)
	}
	if len(res) != 1 || secondary.called != 1 {
		t.Errorf("应使用保底后端结果，实际 res=%v secondary.called=%d", res, secondary.called)
	}
}

// 主后端返回空也算「没拿到」，要降级。
func TestFallbackUsesSecondaryOnEmpty(t *testing.T) {
	primary := &stubBackend{name: "p", res: nil}
	secondary := &stubBackend{name: "s", res: []SearchResult{{Title: "t", URL: "u"}}}

	fb := WithFallback(primary, secondary)
	res, err := fb.Search(context.Background(), "q", 5)
	if err != nil || len(res) != 1 {
		t.Fatalf("空结果应触发降级: res=%v err=%v", res, err)
	}
	if fb.Name() != "s" {
		t.Errorf("降级后应报告保底后端，实际 %q", fb.Name())
	}
}

// 主后端成功时，Name() 只报主后端——这样工具输出里的 backend= 才是准的。
func TestFallbackNameReportsPrimaryOnSuccess(t *testing.T) {
	primary := &stubBackend{name: "bailian-responses", res: []SearchResult{{Title: "t", URL: "u"}}}
	secondary := &stubBackend{name: "duckduckgo"}

	fb := WithFallback(primary, secondary)
	if _, err := fb.Search(context.Background(), "q", 5); err != nil {
		t.Fatal(err)
	}
	if fb.Name() != "bailian-responses" {
		t.Errorf("主后端成功时 Name() 应只报它，实际 %q", fb.Name())
	}
	if secondary.called != 0 {
		t.Errorf("主后端成功时不该调用保底后端，实际调用了 %d 次", secondary.called)
	}
}

// 两边都失败时要说清各自的原因，不能只报一个。
func TestFallbackReportsBothFailures(t *testing.T) {
	primary := &stubBackend{name: "p", err: errors.New("primary down")}
	secondary := &stubBackend{name: "s", err: errors.New("secondary down")}

	_, err := WithFallback(primary, secondary).Search(context.Background(), "q", 5)
	if err == nil {
		t.Fatal("两边都失败应当返回错误")
	}
	if !strings.Contains(err.Error(), "primary down") || !strings.Contains(err.Error(), "secondary down") {
		t.Errorf("错误应同时包含两个后端的原因: %v", err)
	}
}

// 只有一边可用时直接返回那一边，不要包一层。
func TestWithFallbackSingleSide(t *testing.T) {
	b := &stubBackend{name: "only"}
	if WithFallback(nil, b) != SearchBackend(b) {
		t.Error("只有保底后端时应直接返回它")
	}
	if WithFallback(b, nil) != SearchBackend(b) {
		t.Error("只有主后端时应直接返回它")
	}
}
