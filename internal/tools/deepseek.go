package tools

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

// DeepSeekRetrieval 通过 DeepSeek 的 Search / Fetch 独立接口检索与抓取网页。
//
// 与「联网工具（服务端工具）」的区别（见官方文档）：
//   - 服务端工具由模型在服务商侧自行调用，我们只能声明，无法计数；
//   - Search / Fetch 接口是**普通 HTTP 调用**，由我们的代码执行，
//     因此它是一个函数工具的后端实现：模型通过 function calling 决定何时调用，
//     我们发一次请求拿结构化结果，再回灌给模型。
//
// 官方对这两条路径的定位是：Agent / 自己的程序用 Search/Fetch 接口，
// Chatbot 用联网工具。规划器属于前者。
//
// 同一个类型同时实现 SearchBackend 与 Fetcher：检索与抓取本来就是一对配套能力。
type DeepSeekRetrieval struct {
	// BaseURL 是模型服务商的 base_url（例如 https://api.deepseek.com/v1），
	// 检索接口挂在它下面的 /tools/search 与 /tools/fetch。
	BaseURL string
	APIKey  string
	HTTP    *http.Client
	// Count 是每次检索请求的返回条数（官方范围 1~50）。
	Count int
	// NeedContent 为 true 时让服务端在结果里附带网页正文。
	// 默认 false：正文交给 web_fetch 按需取，避免一次检索把上下文撑爆。
	NeedContent bool
	// UserAgent 便于服务商侧排查。
	UserAgent string
}

// Name 返回后端名，会写进计划的 recon_summary。
func (d *DeepSeekRetrieval) Name() string { return "deepseek" }

type dsSearchRequest struct {
	Query       string `json:"query"`
	Count       int    `json:"count,omitempty"`
	NeedContent bool   `json:"need_content,omitempty"`
}

type dsSearchResponse struct {
	Results []struct {
		RerankScore float64 `json:"rerank_score"`
		Title       string  `json:"title"`
		URL         string  `json:"url"`
		Snippet     string  `json:"snippet"`
		Summary     string  `json:"summary"`
		Content     string  `json:"content"`
		SiteName    *string `json:"site_name"`
		Date        *string `json:"date"`
		Authority   *int    `json:"authority"`
	} `json:"results"`
	Error *dsError `json:"error"`
}

type dsFetchRequest struct {
	URL string `json:"url"`
}

type dsFetchResponse struct {
	Title   string   `json:"title"`
	Content string   `json:"content"`
	Error   *dsError `json:"error"`
}

type dsError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

// dsAPIError 是检索接口返回的错误，带 HTTP 状态便于判断是否可重试。
type dsAPIError struct {
	Status  int
	Code    string
	Message string
}

func (e *dsAPIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("deepseek 检索接口错误: status=%d code=%s message=%s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("deepseek 检索接口错误: status=%d message=%s", e.Status, e.Message)
}

// retryable 判断是否值得重试。按官方文档：408 / 429 / 5xx 可等待后重试，其它 4xx 不要重试。
func (e *dsAPIError) retryable() bool {
	switch {
	case e.Status == 408, e.Status == 429:
		return true
	case e.Status >= 500:
		return true
	}
	return false
}

// Search 执行一次检索。
func (d *DeepSeekRetrieval) Search(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	count := maxResults
	if count <= 0 {
		count = d.Count
	}
	if count <= 0 {
		count = 8
	}
	if count > 50 {
		count = 50
	}

	body, err := d.post(ctx, "/tools/search", dsSearchRequest{
		Query:       query,
		Count:       count,
		NeedContent: d.NeedContent,
	})
	if err != nil {
		return nil, err
	}

	var parsed dsSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析检索响应失败: %w", err)
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("检索失败: %s", parsed.Error.Message)
	}

	out := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		// 官方建议给模型读 long summary（600~800 字），snippet（100~200 字）是给前端展示的。
		text := r.Summary
		if text == "" {
			text = r.Snippet
		}
		if text == "" && r.Content != "" {
			text = clipHead(r.Content, 600)
		}
		sr := SearchResult{Title: r.Title, URL: r.URL, Snippet: text}
		if r.SiteName != nil {
			sr.SiteName = *r.SiteName
		}
		if r.Date != nil {
			sr.PublishedAt = *r.Date
		}
		if r.Authority != nil && *r.Authority >= 0 {
			sr.Authority = *r.Authority
			sr.HasAuthority = true
		}
		out = append(out, sr)
	}
	return out, nil
}

// Fetch 抓取单个网页，返回 Markdown 正文。
func (d *DeepSeekRetrieval) Fetch(ctx context.Context, rawURL string) (FetchedPage, error) {
	body, err := d.post(ctx, "/tools/fetch", dsFetchRequest{URL: rawURL})
	if err != nil {
		return FetchedPage{}, err
	}
	var parsed dsFetchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return FetchedPage{}, fmt.Errorf("解析抓取响应失败: %w", err)
	}
	if parsed.Error != nil {
		return FetchedPage{}, fmt.Errorf("抓取失败: %s", parsed.Error.Message)
	}
	if strings.TrimSpace(parsed.Content) == "" {
		return FetchedPage{}, fmt.Errorf("抓取结果没有正文（目标站点可能拦截或页面无可提取内容）")
	}
	return FetchedPage{
		Title:   parsed.Title,
		Content: parsed.Content,
		Backend: d.Name(),
	}, nil
}

// post 发一次检索接口请求，对可重试错误做有限次退避重试。
func (d *DeepSeekRetrieval) post(ctx context.Context, path string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("编码请求失败: %w", err)
	}

	attempts := 3
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		body, err := d.postOnce(ctx, path, raw)
		if err == nil {
			return body, nil
		}
		lastErr = err
		var apiErr *dsAPIError
		if !asDSError(err, &apiErr) || !apiErr.retryable() {
			return nil, err
		}
		backoff := time.Duration(1<<uint(i)) * time.Second
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("重试 %d 次仍失败: %w", attempts, lastErr)
}

func (d *DeepSeekRetrieval) postOnce(ctx context.Context, path string, payload []byte) ([]byte, error) {
	url := d.toolsBase() + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.APIKey)
	ua := d.UserAgent
	if ua == "" {
		ua = "envgear/0.1"
	}
	req.Header.Set("User-Agent", ua)

	client := d.HTTP
	if client == nil {
		client = &http.Client{Timeout: 40 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if readErr != nil {
		return nil, fmt.Errorf("读取响应失败: %w", readErr)
	}

	if resp.StatusCode != http.StatusOK {
		apiErr := &dsAPIError{Status: resp.StatusCode, Message: clipHead(string(body), 300)}
		var parsed struct {
			Error *dsError `json:"error"`
		}
		if json.Unmarshal(body, &parsed) == nil && parsed.Error != nil {
			apiErr.Message = parsed.Error.Message
			apiErr.Code = parsed.Error.Code
			if apiErr.Code == "" {
				apiErr.Code = parsed.Error.Type
			}
		}
		return nil, apiErr
	}
	return body, nil
}

// toolsBase 把 base_url 规范成「检索接口的父路径」。
//
// 例如 base_url=https://api.deepseek.com/v1 → 检索地址 https://api.deepseek.com/v1/tools/search。
// 若用户只写了 https://api.deepseek.com，则补上 /v1。
func (d *DeepSeekRetrieval) toolsBase() string {
	b := strings.TrimRight(strings.TrimSpace(d.BaseURL), "/")
	if b == "" {
		b = "https://api.deepseek.com/v1"
	}
	if !strings.HasSuffix(b, "/v1") {
		b += "/v1"
	}
	return b
}

// asDSError 是 errors.As 的薄包装，避免在这个文件里再引入 errors 包别名。
func asDSError(err error, target **dsAPIError) bool {
	for err != nil {
		if e, ok := err.(*dsAPIError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func clipHead(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
