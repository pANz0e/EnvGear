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
	p := res.Provider
	return llm.NewOpenAI(llm.OpenAIOptions{
		Name:               p.Name,
		BaseURL:            p.BaseURL,
		APIKey:             res.APIKey,
		Model:              res.Model,
		Timeout:            time.Duration(p.TimeoutS) * time.Second,
		NativeWebSearch:    res.NativeWeb,
		ReturnsPageContent: p.Caps.WebSearch.ReturnsPageContent,
		UserAgent:          cfg.Tools.WebFetch.UserAgent,
	})
}
