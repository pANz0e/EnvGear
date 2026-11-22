package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeepSeekSearchRequestAndMapping(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody dsSearchRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"results":[
			{"rerank_score":2.4,"title":"Apache httpd 2.4.49 漏洞","url":"https://example.com/a",
			 "snippet":"短摘要","summary":"长摘要更适合给模型读","content":"","site_name":"Example News",
			 "date":"2026-01-02T00:00:00+00:00","authority":3}
		]}`)
	}))
	defer srv.Close()

	d := &DeepSeekRetrieval{BaseURL: srv.URL + "/v1", APIKey: "k-test", HTTP: srv.Client(), Count: 5}
	results, err := d.Search(context.Background(), "httpd 2.4.49 漏洞", 0)
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}

	if gotPath != "/v1/tools/search" {
		t.Errorf("请求路径应为 /v1/tools/search，实际 %s", gotPath)
	}
	if gotAuth != "Bearer k-test" {
		t.Errorf("鉴权头应为 Bearer k-test，实际 %q", gotAuth)
	}
	if gotBody.Query != "httpd 2.4.49 漏洞" {
		t.Errorf("query 未正确发送: %+v", gotBody)
	}
	if gotBody.Count != 5 {
		t.Errorf("count 应取配置值 5，实际 %d", gotBody.Count)
	}
	if gotBody.NeedContent {
		t.Error("默认不应请求正文")
	}

	if len(results) != 1 {
		t.Fatalf("应有 1 条结果，实际 %d", len(results))
	}
	r := results[0]
	// 官方建议给模型读的是 long summary，不是给前端用的 snippet。
	if r.Snippet != "长摘要更适合给模型读" {
		t.Errorf("应当优先使用 summary，实际 %q", r.Snippet)
	}
	if r.SiteName != "Example News" {
		t.Errorf("站点名未映射: %q", r.SiteName)
	}
	if r.PublishedAt != "2026-01-02T00:00:00+00:00" {
		t.Errorf("发布时间未映射: %q", r.PublishedAt)
	}
	if !r.HasAuthority || r.Authority != 3 {
		t.Errorf("权威度未映射: %+v", r)
	}
}

func TestDeepSeekSearchBaseURLWithoutV1(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()

	d := &DeepSeekRetrieval{BaseURL: srv.URL, APIKey: "k", HTTP: srv.Client()}
	if _, err := d.Search(context.Background(), "x", 3); err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if gotPath != "/v1/tools/search" {
		t.Errorf("base_url 未带 /v1 时应自动补上，实际路径 %s", gotPath)
	}
}

func TestDeepSeekSearchDoesNotRetryClientErrors(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":{"message":"no result","type":"not_found","code":"not_found"}}`)
	}))
	defer srv.Close()

	d := &DeepSeekRetrieval{BaseURL: srv.URL + "/v1", APIKey: "k", HTTP: srv.Client()}
	if _, err := d.Search(context.Background(), "x", 3); err == nil {
		t.Fatal("404 应当返回错误")
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("4xx 不应重试，实际请求 %d 次", n)
	}
}

func TestDeepSeekSearchRetriesServerErrors(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"error":{"message":"upstream timeout"}}`)
	}))
	defer srv.Close()

	d := &DeepSeekRetrieval{BaseURL: srv.URL + "/v1", APIKey: "k", HTTP: srv.Client()}
	if _, err := d.Search(context.Background(), "x", 3); err == nil {
		t.Fatal("持续 5xx 最终应当返回错误")
	}
	if n := atomic.LoadInt32(&hits); n != 3 {
		t.Errorf("5xx 应重试到 3 次，实际 %d 次", n)
	}
}

func TestDeepSeekFetchReturnsMarkdown(t *testing.T) {
	var gotPath string
	var gotBody dsFetchRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		io.WriteString(w, `{"title":"示例文章","content":"# 示例文章\n\n正文内容。"}`)
	}))
	defer srv.Close()

	d := &DeepSeekRetrieval{BaseURL: srv.URL + "/v1", APIKey: "k", HTTP: srv.Client()}
	page, err := d.Fetch(context.Background(), "https://example.com/post")
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	if gotPath != "/v1/tools/fetch" {
		t.Errorf("请求路径应为 /v1/tools/fetch，实际 %s", gotPath)
	}
	if gotBody.URL != "https://example.com/post" {
		t.Errorf("url 未正确发送: %+v", gotBody)
	}
	if page.Title != "示例文章" || !strings.Contains(page.Content, "正文内容") {
		t.Errorf("抓取结果未正确映射: %+v", page)
	}
	if page.Backend != "deepseek" {
		t.Errorf("backend 应为 deepseek，实际 %q", page.Backend)
	}
}

func TestDeepSeekFetchEmptyContentIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"title":"","content":""}`)
	}))
	defer srv.Close()

	d := &DeepSeekRetrieval{BaseURL: srv.URL + "/v1", APIKey: "k", HTTP: srv.Client()}
	if _, err := d.Fetch(context.Background(), "https://example.com/x"); err == nil {
		t.Fatal("空正文应当报错，以便上层回退本地抓取")
	}
}

// -----------------------------------------------------------------------------
// 以下两个用例会打真实接口，默认跳过。
//
// 运行方法（需要真实密钥，注意会产生少量费用）：
//
//	$env:ENVGEAR_LIVE_TEST="1"; $env:DEEPSEEK_API_KEY="sk-..."
//	go test ./internal/tools/ -run Live -v
//
// 它们存在的意义：官方文档里的字段名（summary / site_name / authority / date）
// 是照着文档实现的，必须用真实响应校验一次，否则只是「文档一致性测试」。
// -----------------------------------------------------------------------------

func liveClient(t *testing.T) *DeepSeekRetrieval {
	t.Helper()
	if os.Getenv("ENVGEAR_LIVE_TEST") != "1" {
		t.Skip("跳过真实接口测试（设置 ENVGEAR_LIVE_TEST=1 才运行）")
	}
	key := os.Getenv("DEEPSEEK_API_KEY")
	if key == "" {
		t.Skip("缺少 DEEPSEEK_API_KEY")
	}
	return &DeepSeekRetrieval{
		BaseURL: "https://api.deepseek.com/v1",
		APIKey:  key,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
		Count:   5,
	}
}

func TestLiveDeepSeekSearch(t *testing.T) {
	d := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	results, err := d.Search(ctx, "Apache httpd 2.4.49 CVE-2021-41773 公告", 5)
	if err != nil {
		t.Fatalf("真实检索失败: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("真实检索返回了 0 条结果")
	}
	first := results[0]
	t.Logf("首条结果: title=%q url=%q site=%q date=%q authority=%d(%v) snippet=%d 字节",
		first.Title, first.URL, first.SiteName, first.PublishedAt,
		first.Authority, first.HasAuthority, len(first.Snippet))

	if first.URL == "" {
		t.Error("结果缺少 url")
	}
	if first.Snippet == "" {
		t.Error("结果缺少摘要（summary/snippet 都为空）")
	}
	emptySite := 0
	for _, r := range results {
		if r.SiteName == "" {
			emptySite++
		}
	}
	if emptySite == len(results) {
		t.Error("所有结果都没有 site_name，说明字段名可能与文档不一致")
	}
}

func TestLiveDeepSeekFetch(t *testing.T) {
	d := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	page, err := d.Fetch(ctx, "https://httpd.apache.org/security/vulnerabilities_24.html")
	if err != nil {
		t.Fatalf("真实抓取失败: %v", err)
	}
	t.Logf("抓取成功: title=%q 正文=%d 字节", page.Title, len(page.Content))
	if page.Content == "" {
		t.Fatal("抓取结果没有正文")
	}
}
func TestFetchToolFallsBackToLocalFetch(t *testing.T) {
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><head><title>本地页</title></head><body><p>本地抓到的正文</p></body></html>`)
	}))
	defer pageSrv.Close()

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":{"message":"无法提取正文"}}`)
	}))
	defer failSrv.Close()

	env := &Env{
		RootDir:    ".",
		StagingDir: ".",
		HTTP:       pageSrv.Client(),
		Limits:     DefaultLimits(),
	}
	env.Limits.DenyPrivate = false // httptest 用的是 127.0.0.1
	tool := NewFetchTool(env, &DeepSeekRetrieval{
		BaseURL: failSrv.URL + "/v1",
		APIKey:  "k",
		HTTP:    failSrv.Client(),
	})

	out, err := tool.Run(context.Background(), json.RawMessage(`{"url":"`+pageSrv.URL+`/"}`))
	if err != nil {
		t.Fatalf("回退后应当成功: %v", err)
	}
	if !strings.Contains(out, "backend=http") {
		t.Errorf("回退后 backend 应为 http:\n%s", out)
	}
	if !strings.Contains(out, "已回退本地抓取") {
		t.Errorf("输出里应当说明发生过回退:\n%s", out)
	}
	if !strings.Contains(out, "本地抓到的正文") {
		t.Errorf("应当包含本地抓取到的内容:\n%s", out)
	}
}

func TestFetchToolPrefersProviderFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"title":"服务商页","content":"# 服务商正文"}`)
	}))
	defer srv.Close()

	env := &Env{
		RootDir:    ".",
		StagingDir: ".",
		HTTP:       srv.Client(),
		Limits:     DefaultLimits(),
	}
	env.Limits.DenyPrivate = false
	tool := NewFetchTool(env, &DeepSeekRetrieval{
		BaseURL: srv.URL + "/v1",
		APIKey:  "k",
		HTTP:    srv.Client(),
	})

	out, err := tool.Run(context.Background(), json.RawMessage(`{"url":"https://example.com/post"}`))
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	if !strings.Contains(out, "backend=deepseek") {
		t.Errorf("应当使用服务商抓取:\n%s", out)
	}
	if !strings.Contains(out, "服务商正文") {
		t.Errorf("应当包含服务商返回的正文:\n%s", out)
	}
	if strings.Contains(out, "已回退") {
		t.Errorf("不该出现回退提示:\n%s", out)
	}
}
