package tools

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// 检索模块：web_search 与 web_fetch 的所有后端都集中在这里。
//
// 分层：
//
//	web_search 工具  ──►  SearchBackend（接口在 web.go）
//	web_fetch  工具  ──►  Fetcher（接口在 web.go）
//
// 可插拔的后端（按 tools.retrieval.kind 选择）：
//
//	deepseek  → DeepSeek /v1/tools/search + /v1/tools/fetch（原有实现，保持不动）
//	responses → OpenAI Responses 形状的内置工具（百炼：web_search + web_extractor）
//	builtin   → 自建检索（SearXNG / DuckDuckGo）+ 本地 HTTP 抓取（永远作为保底）
//
// 设计约束：
//   - 所有后端实现同一组接口，调用方只认接口，不认实现；
//   - 服务商检索失败时自动降级到自建后端，降级事实体现在 SearchBackend.Name()，
//     于是工具输出里能看出「这次结果其实来自保底通道」；
//   - 新增服务商只需实现 Search / Fetch 两个方法 + 在 NewRetriever 里登记一行。

// 后端种类常量。
const (
	// KindDeepSeek 是 DeepSeek 官方检索接口（/v1/tools/search、/v1/tools/fetch）。
	KindDeepSeek = "deepseek"
	// KindResponses 是 OpenAI Responses 形状的内置工具（百炼的 web_search / web_extractor）。
	KindResponses = "responses"
	// KindBuiltin 是自建检索（SearXNG / DuckDuckGo），只作保底。
	KindBuiltin = "builtin"
	// KindNone 明确表示不使用服务商检索接口。
	KindNone = "none"
	// KindAuto 让工厂按 provider 名与 base_url 推断。
	KindAuto = "auto"
)

// RetrievalOptions 是构造一个服务商检索客户端所需的全部信息。
//
// 它把「配置层」与「实现层」解耦：换服务商只改这个结构体的值，不改调用方。
type RetrievalOptions struct {
	// Kind 是后端种类，取 KindDeepSeek / KindResponses / KindAuto。
	Kind string
	// Provider 是 providers 里的名字，仅用于 auto 推断与日志。
	Provider string
	// BaseURL 是该服务商的 API 根（OpenAI 兼容形状，例如 .../compatible-mode/v1）。
	BaseURL string
	// APIKey 是解析后的密钥（命令行 --api-key 优先，其次配置文件，最后环境变量）。
	APIKey string
	// Model 是检索时使用的模型名。Responses 形状必须给（内置工具绑定在模型上）。
	Model string
	// Count 是默认返回条数。
	Count int
	// NeedContent 让服务端在结果里附带正文（仅 deepseek 实现支持）。
	NeedContent bool
	// UserAgent 透传给服务商接口。
	UserAgent string
	// HTTP 是可选的自定义客户端；为空时由各实现自建。
	HTTP *http.Client
}

// ResolveKind 把 kind 归一化；auto 时按 provider 名与 base_url 推断。
//
// 推断规则刻意保守：认不出来的按 deepseek 处理（历史行为），
// 因为 DeepSeek 接口是第一个实现、也是默认配置里在用的那个。
func ResolveKind(kind, provider, baseURL string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case KindDeepSeek, KindResponses, KindBuiltin, KindNone:
		return k
	case "", KindAuto:
		// 落到下面的推断
	default:
		return k // 未知值交给调用方报错，不要静默改写
	}

	hay := strings.ToLower(provider + " " + baseURL)
	switch {
	case strings.Contains(hay, "compatible-mode"),
		strings.Contains(hay, "maas.aliyuncs.com"),
		strings.Contains(hay, "bailian"),
		strings.Contains(hay, "dashscope"):
		return KindResponses
	default:
		return KindDeepSeek
	}
}

// NewRetriever 按配置构造检索 / 抓取后端。
//
// 返回的 SearchBackend 可能为 nil（未配置任何可用后端），调用方要判空。
// SearchBackend 与 Fetcher 通常是同一个对象（服务商既提供检索也提供抓取）。
func NewRetriever(opts RetrievalOptions) (SearchBackend, Fetcher, error) {
	kind := ResolveKind(opts.Kind, opts.Provider, opts.BaseURL)
	switch kind {
	case KindNone:
		return nil, nil, nil
	case KindResponses:
		if strings.TrimSpace(opts.Model) == "" {
			return nil, nil, fmt.Errorf("responses 检索需要模型名（tools.retrieval.model 或 provider 的 model）")
		}
		r := &ResponsesRetrieval{
			BaseURL:   opts.BaseURL,
			APIKey:    opts.APIKey,
			Model:     opts.Model,
			Count:     opts.Count,
			UserAgent: opts.UserAgent,
			HTTP:      opts.HTTP,
		}
		return r, r, nil
	case KindDeepSeek:
		d := &DeepSeekRetrieval{
			BaseURL:     opts.BaseURL,
			APIKey:      opts.APIKey,
			Count:       opts.Count,
			NeedContent: opts.NeedContent,
			UserAgent:   opts.UserAgent,
			HTTP:        opts.HTTP,
		}
		return d, d, nil
	default:
		return nil, nil, fmt.Errorf("未知的检索后端种类: %q（可选 deepseek / responses / builtin / none）", kind)
	}
}

// WithFallback 给主后端挂一个保底后端：主后端失败或返回空时自动降级。
//
// 降级不是静默的——Name() 会把两个后端都写出来，于是工具输出里能看到
// 「backend=bailian-responses+duckduckgo」，模型和日志都知道这次结果从哪来。
func WithFallback(primary, secondary SearchBackend) SearchBackend {
	if primary == nil {
		return secondary
	}
	if secondary == nil {
		return primary
	}
	return &fallbackSearch{primary: primary, secondary: secondary}
}

// fallbackSearch 是带降级的检索后端。
type fallbackSearch struct {
	primary   SearchBackend
	secondary SearchBackend

	// used 记录最近一次**真正给出结果**的后端名。
	//
	// 为什么需要：Name() 会写进工具输出（`backend=...`）与计划的 recon_summary。
	// 如果永远写 "主+保底"，就分不出这次结果到底来自服务商还是自建兜底，
	// 排查时只能猜。这里按调用记录，让溯源是准的。
	mu   sync.Mutex
	used string
}

// Name 返回最近一次实际使用的后端名；还没跑过时列出两者。
func (f *fallbackSearch) Name() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.used != "" {
		return f.used
	}
	return f.primary.Name() + "+" + f.secondary.Name()
}

// markUsed 记录本次实际生效的后端。
func (f *fallbackSearch) markUsed(name string) {
	f.mu.Lock()
	f.used = name
	f.mu.Unlock()
}

// Search 先走主后端；失败或结果为空时走保底后端。
func (f *fallbackSearch) Search(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	out, err := f.primary.Search(ctx, query, maxResults)
	if err == nil && len(out) > 0 {
		f.markUsed(f.primary.Name())
		return out, nil
	}
	primaryErr := err

	out2, err2 := f.secondary.Search(ctx, query, maxResults)
	if err2 == nil && len(out2) > 0 {
		f.markUsed(f.secondary.Name())
		return out2, nil
	}
	switch {
	case primaryErr != nil && err2 != nil:
		return nil, fmt.Errorf("主后端失败(%s): %v；保底后端也失败(%s): %v",
			f.primary.Name(), primaryErr, f.secondary.Name(), err2)
	case err2 != nil:
		return nil, fmt.Errorf("保底后端失败(%s): %w", f.secondary.Name(), err2)
	default:
		// 两边都成功但都没有结果：如实返回空，由工具层输出「未检索到结果」。
		return out, nil
	}
}
