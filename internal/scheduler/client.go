package scheduler

import (
	"time"

	"envgear/internal/config"
	"envgear/internal/llm"
)

// newLLMClient 按解析后的角色配置造一个模型客户端。
//
// 规划与执行两个阶段共用它，避免两处各写一遍 provider 映射后逐渐分叉。
func newLLMClient(cfg *config.File, res *config.Resolved) llm.Client {
	return newLLMClientTimeout(cfg, res, time.Duration(res.Provider.TimeoutS)*time.Second)
}

// newLLMClientTimeout 与 newLLMClient 相同，但允许调用方覆盖单次请求超时。
//
// 导出翻译要在一轮里读完整个容器的命令历史并输出完整 Dockerfile，
// 输出常常有两三分钟；用规划期的 180 秒默认值会被截断成超时。
func newLLMClientTimeout(cfg *config.File, res *config.Resolved, timeout time.Duration) llm.Client {
	p := res.Provider
	return llm.NewOpenAI(llm.OpenAIOptions{
		Name:               p.Name,
		BaseURL:            p.BaseURL,
		APIKey:             res.APIKey,
		Model:              res.Model,
		Timeout:            timeout,
		NativeWebSearch:    res.NativeWeb,
		ReturnsPageContent: p.Caps.WebSearch.ReturnsPageContent,
		UserAgent:          cfg.Tools.WebFetch.UserAgent,
	})
}
