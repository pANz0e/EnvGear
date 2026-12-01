package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ResponsesRetrieval 走 OpenAI Responses 协议的内置工具：
//
//	web_search    → 联网搜索，返回 web_search_call.action.sources[]（来源 URL）
//	web_extractor → 网页正文提取，返回 web_extractor_call.output（纯文本）
//
// 为什么单独实现，而不是复用 DeepSeek 的 /v1/tools/*：
// 百炼（阿里云）没有那套接口，它把联网能力做成了「Responses 内置工具」。
// 实测（2026-12）：
//   - Chat Completions 的 enable_search 只支持流式，且不返回结构化来源
//     （思考模型下非流式直接 400），因此不能用于规划器；
//   - Responses 的 web_search 非流式可用，且 sources 是结构化的；
//   - web_extractor 必须与 web_search 同时开启，否则报
//     "The web_extractor tool must be executed with web_search tool."。
//
// 同一个类型同时实现 SearchBackend 与 Fetcher。
type ResponsesRetrieval struct {
	// BaseURL 是 OpenAI 兼容根（例如 .../compatible-mode/v1），
	// 请求会打到 {BaseURL}/responses。
	BaseURL string
	APIKey  string
	// Model 必须给：内置工具是绑定在模型上的。
	Model string
	// Count 是默认返回来源条数。
	Count int
	// UserAgent 便于服务商侧排查。
	UserAgent string
	// HTTP 可选；为空时用带长超时的默认客户端
	// （一次带 web_extractor 的调用可能要几十秒）。
	HTTP *http.Client
}

// Name 返回后端名，会写进计划的 recon_summary 与工具输出。
func (r *ResponsesRetrieval) Name() string { return "bailian-responses" }

// responsesRequest 是发给 /responses 的请求体。
//
// 只声明用得到的字段；enable_thinking 是百炼的扩展参数
// （web_extractor 要求开启思考模式），OpenAI 侧忽略未知字段。
type responsesRequest struct {
	Model          string            `json:"model"`
	Input          string            `json:"input"`
	Tools          []responsesTool   `json:"tools,omitempty"`
	EnableThinking *bool             `json:"enable_thinking,omitempty"`
	MaxOutputToken int               `json:"max_output_tokens,omitempty"`
	Extra          map[string]string `json:"-"`
}

// responsesTool 是内置工具声明，例如 {"type":"web_search"}。
type responsesTool struct {
	Type string `json:"type"`
}

// responsesEnvelope 是 /responses 的响应体（只取需要的字段）。
type responsesEnvelope struct {
	ID     string            `json:"id"`
	Status string            `json:"status"`
	Model  string            `json:"model"`
	Output []responsesOutput `json:"output"`
	Usage  responsesUsage    `json:"usage"`
	Error  *responsesError   `json:"error"`
}

// responsesOutput 是 output 数组里的一项。
type responsesOutput struct {
	Type    string          `json:"type"`
	Action  json.RawMessage `json:"action"`
	Content []responsesPart `json:"content"`
	// web_extractor_call 的字段
	URLs   []string `json:"urls"`
	Goal   string   `json:"goal"`
	Output string   `json:"output"`
}

// responsesPart 是 message 条目里的内容片段。
type responsesPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// responsesUsage 只取用量相关字段（其余字段由 llmlog 在 chat 侧保存）。
type responsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
	XTools       map[string]struct {
		Count int `json:"count"`
	} `json:"x_tools"`
}

// responsesError 是错误体。
type responsesError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Code    string `json:"code"`
}

// searchAction 是 web_search_call.action 的结构。
type searchAction struct {
	Query   string `json:"query"`
	Type    string `json:"type"`
	Sources []struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	} `json:"sources"`
}

// Search 执行一次联网检索。
//
// 返回的来源来自服务端的结构化 sources；标题与摘要尽量从模型给出的
// 「一行一个来源」文本里对齐（对不齐就只用 URL 推断标题），绝不编造内容。
func (r *ResponsesRetrieval) Search(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	count := maxResults
	if count <= 0 {
		count = r.Count
	}
	if count <= 0 {
		count = 8
	}
	if count > 50 {
		count = 50
	}

	env, err := r.call(ctx, responsesRequest{
		Model: r.Model,
		Input: fmt.Sprintf("检索：%s\n\n"+
			"请只列出与查询最相关的网页来源，每行一个，格式为「简短标题 — URL」，不要写别的解释。", query),
		Tools: []responsesTool{{Type: "web_search"}},
	})
	if err != nil {
		return nil, err
	}

	sources := collectSources(env)
	if len(sources) == 0 {
		return nil, nil
	}
	if len(sources) > count {
		sources = sources[:count]
	}

	text := messageText(env)
	out := make([]SearchResult, 0, len(sources))
	for _, s := range sources {
		title, snippet := matchLine(text, s)
		if title == "" {
			title = titleFromURL(s)
		}
		out = append(out, SearchResult{Title: title, URL: s, Snippet: snippet})
	}
	return out, nil
}

// Fetch 抓取单个网页正文（web_extractor）。
//
// 必须同时声明 web_search：只开 web_extractor 时服务端会报
// "The web_extractor tool must be executed with web_search tool."。
func (r *ResponsesRetrieval) Fetch(ctx context.Context, rawURL string) (FetchedPage, error) {
	thinking := true
	env, err := r.call(ctx, responsesRequest{
		Model: r.Model,
		Input: fmt.Sprintf("抓取这个网页并提取正文：%s\n\n"+
			"只输出网页正文内容，不要总结、不要加解释。", rawURL),
		Tools:          []responsesTool{{Type: "web_search"}, {Type: "web_extractor"}},
		EnableThinking: &thinking,
	})
	if err != nil {
		return FetchedPage{}, err
	}

	content := ""
	for _, item := range env.Output {
		if item.Type == "web_extractor_call" && strings.TrimSpace(item.Output) != "" {
			content = item.Output
			break
		}
	}
	if content == "" {
		// 没拿到 extractor 结果时退回模型答案（可能被总结过，但比没有好）。
		content = messageText(env)
	}
	content = stripExtractorPreamble(content)
	if strings.TrimSpace(content) == "" {
		return FetchedPage{}, fmt.Errorf("抓取结果没有正文（目标站点可能拦截或页面无可提取内容）")
	}
	return FetchedPage{
		Title:   titleFromURL(rawURL),
		Content: content,
		Backend: r.Name(),
	}, nil
}

// stripExtractorPreamble 去掉 web_extractor 的固定包装。
//
// 实测返回形如：
//
//	The useful information in <url> for user goal <goal> as follows:
//
//	Evidence in page:
//	<正文...>
//
// 这两层前缀对模型没有信息量，还会让「正文」看起来像摘要，所以逐层剥掉。
// 只在前 400 字符内匹配，避免误删正文里正常出现的同名短语。
func stripExtractorPreamble(s string) string {
	for _, marker := range []string{"as follows:", "Evidence in page:"} {
		if i := strings.Index(s, marker); i >= 0 && i < 400 {
			if rest := strings.TrimLeft(s[i+len(marker):], "\r\n 　"); strings.TrimSpace(rest) != "" {
				s = rest
			}
		}
	}
	return strings.TrimSpace(s)
}

// call 发一次 /responses 请求，对可重试错误做有限次退避。
func (r *ResponsesRetrieval) call(ctx context.Context, req responsesRequest) (*responsesEnvelope, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("编码请求失败: %w", err)
	}

	const attempts = 2
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		body, retryable, err := r.postOnce(ctx, raw)
		if err == nil {
			var env responsesEnvelope
			if jerr := json.Unmarshal(body, &env); jerr != nil {
				return nil, fmt.Errorf("解析响应失败: %w", jerr)
			}
			if env.Error != nil {
				return nil, fmt.Errorf("服务端错误: %s", env.Error.Message)
			}
			return &env, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
		select {
		case <-time.After(time.Duration(1<<uint(i)) * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("重试 %d 次仍失败: %w", attempts, lastErr)
}

// postOnce 发一次 HTTP 请求，返回响应体与「是否值得重试」。
func (r *ResponsesRetrieval) postOnce(ctx context.Context, payload []byte) ([]byte, bool, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(r.BaseURL), "/") + "/responses"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, false, fmt.Errorf("构造请求失败: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+r.APIKey)
	if r.UserAgent != "" {
		httpReq.Header.Set("User-Agent", r.UserAgent)
	}

	resp, err := r.client().Do(httpReq)
	if err != nil {
		// 网络层错误值得重试一次。
		return nil, true, fmt.Errorf("请求 %s 失败: %w", endpoint, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, false, fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, false, nil
	}

	retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	msg := extractErrorMessage(body)
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
	}
	return nil, retryable, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
}

// client 返回 HTTP 客户端；为空时用长超时（一次带 extractor 的调用可能几十秒）。
func (r *ResponsesRetrieval) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 120 * time.Second}
}

// extractErrorMessage 从 OpenAI / Responses 两种错误体里取 message。
func extractErrorMessage(body []byte) string {
	var openaiErr struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &openaiErr); err == nil && openaiErr.Error.Message != "" {
		return openaiErr.Error.Message
	}
	var respErr struct {
		Error responsesError `json:"error"`
	}
	if err := json.Unmarshal(body, &respErr); err == nil && respErr.Error.Message != "" {
		return respErr.Error.Message
	}
	return ""
}

// collectSources 按出现顺序收集 sources 里的 URL 并去重。
func collectSources(env *responsesEnvelope) []string {
	seen := map[string]bool{}
	var out []string
	for _, item := range env.Output {
		if item.Type != "web_search_call" || len(item.Action) == 0 {
			continue
		}
		var act searchAction
		if err := json.Unmarshal(item.Action, &act); err != nil {
			continue
		}
		for _, s := range act.Sources {
			u := strings.TrimSpace(s.URL)
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// messageText 取最终答案的文本（所有 message 片段拼接）。
func messageText(env *responsesEnvelope) string {
	var b strings.Builder
	for _, item := range env.Output {
		if item.Type != "message" {
			continue
		}
		for _, c := range item.Content {
			if c.Text != "" {
				b.WriteString(c.Text)
				b.WriteString("\n")
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// matchLine 在模型给出的「标题 — URL」文本里找与某条来源对应的行。
//
// 只做「包含 URL」的对齐；对不上就返回空，由调用方用 URL 推断标题。
// 这样不会把别的来源的标题错配到这条上。
func matchLine(text, targetURL string) (title, snippet string) {
	if text == "" || targetURL == "" {
		return "", ""
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "-*0123456789.、) )"))
		if line == "" || !strings.Contains(line, targetURL) {
			continue
		}
		// 去掉 URL 本身，剩下的当标题/摘要。
		rest := strings.TrimSpace(strings.ReplaceAll(line, targetURL, ""))
		rest = strings.Trim(rest, "—-–:：()（）[]【】 　")
		return rest, rest
	}
	return "", ""
}

// titleFromURL 用 URL 推断一个可读标题（主机名 + 末段路径）。
func titleFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	host := strings.TrimPrefix(u.Host, "www.")
	path := strings.Trim(u.Path, "/")
	if path == "" {
		return host
	}
	segs := strings.Split(path, "/")
	last := segs[len(segs)-1]
	if len(segs) > 1 {
		// 目录名通常比文件名更能说明内容（例如 vulhub/cmsms/CVE-xxx/README.md）
		last = segs[0] + "/" + last
	}
	return host + "/" + last
}
