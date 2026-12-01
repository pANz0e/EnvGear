package tools

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// 真实服务商检索接口的连通性测试，默认跳过。
//
// 运行方式（密钥从环境变量取，不要写进代码）：
//
//	$env:BAILIAN_API_KEY = "sk-..."
//	$env:ENVGEAR_LIVE_RETRIEVAL = "1"
//	go test ./internal/tools/ -run Live -v
//
// 可覆盖的变量：
//
//	ENVGEAR_LIVE_BASE_URL   默认取百炼工作空间地址
//	ENVGEAR_LIVE_MODEL      默认 deepseek-v4.1-flash-1017
//	ENVGEAR_LIVE_KIND       默认 responses
func TestLiveRetrievalSearchAndFetch(t *testing.T) {
	if os.Getenv("ENVGEAR_LIVE_RETRIEVAL") != "1" {
		t.Skip("跳过真实检索测试（设置 ENVGEAR_LIVE_RETRIEVAL=1 才运行）")
	}
	key := os.Getenv("BAILIAN_API_KEY")
	if key == "" {
		t.Skip("没有 BAILIAN_API_KEY")
	}
	base := os.Getenv("ENVGEAR_LIVE_BASE_URL")
	if base == "" {
		base = "https://ws-gtgrml3qi8zymq5l.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
	}
	model := os.Getenv("ENVGEAR_LIVE_MODEL")
	if model == "" {
		model = "deepseek-v4.1-flash-1017"
	}
	kind := os.Getenv("ENVGEAR_LIVE_KIND")
	if kind == "" {
		kind = KindResponses
	}

	searcher, fetcher, err := NewRetriever(RetrievalOptions{
		Kind:    kind,
		BaseURL: base,
		APIKey:  key,
		Model:   model,
		Count:   5,
	})
	if err != nil {
		t.Fatalf("构造检索后端失败: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// 1) 检索
	res, err := searcher.Search(ctx, "CVE-2021-22205 GitLab", 5)
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("检索没有返回任何来源")
	}
	t.Logf("后端=%s 返回 %d 条", searcher.Name(), len(res))
	for i, r := range res {
		if r.URL == "" {
			t.Errorf("第 %d 条缺少 URL", i+1)
		}
		t.Logf("  [%d] %s | %s", i+1, r.Title, r.URL)
	}

	// 2) 抓取第一条来源的正文
	if fetcher == nil {
		t.Fatal("responses 后端应同时提供 Fetcher")
	}
	page, err := fetcher.Fetch(ctx, res[0].URL)
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	if strings.TrimSpace(page.Content) == "" {
		t.Fatal("抓取结果没有正文")
	}
	t.Logf("抓取后端=%s 正文长度=%d 前 200 字: %s",
		page.Backend, len(page.Content), clipHead(page.Content, 200))
}
