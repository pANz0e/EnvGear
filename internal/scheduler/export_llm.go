package scheduler

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"envgear/internal/agent"
	"envgear/internal/config"
	"envgear/internal/llmlog"
	"envgear/internal/prompts"
)

// 把容器的结构化事实翻译成 Dockerfile —— 整个过程只有一次模型对话，没有别的文本生成器。
//
// 职责边界（重要）：
//   - 调度器负责「事实」：哪些命令属于这个容器、源码物料映射、依赖目录、构建期办不到的命令。
//   - 模型负责「翻译」：合并 RUN、抽 WORKDIR、挑 CMD、处理后台化与日志重定向。
//   - 调度器只保留**校验**：结构合规（FROM / COPY 源 / 不许 COPY 依赖目录），不合规就打回重译。
//
// 这条边界是踩出来的：早先调度器自己用启发式识别启动命令、生成 CMD 文本，
// 一旦识别没命中，模型连启动命令都看不到，导出的容器起来就退。

// reFence 抠出 ```dockerfile 代码块。
var reFence = regexp.MustCompile("(?s)```(?:dockerfile|Dockerfile)?\\s*\n(.*?)```")

// reForbiddenCopy 匹配「COPY 依赖/产物目录」——这份 Dockerfile 的核心约束。
var reForbiddenCopy = regexp.MustCompile(
	`(?im)^\s*(?:COPY|ADD)\s+.*(node_modules|/vendor/|^vendor/|\.venv|site-packages|/dist/|/target/|\.yarn/cache|__pycache__)`)

// repairContext 是「上一轮构建失败」的上下文，用于让模型自己修。
//
// 刻意只给**现象**（构建日志摘要 + 上一次的 Dockerfile），不告诉它"该删哪条命令"：
// 判断哪一步不该重放，本来就该由它做。
type repairContext struct {
	Attempt  int
	Failure  string
	Previous string
}

// dockerfileTranslator 是「把事实翻译成 Dockerfile」的唯一入口。
//
// 导出阶段和导出验证阶段共用它：两者都要能重新翻译（验证失败时要请模型修正），
// 所以不挂在某个 phase 上，避免两处各写一套。
type dockerfileTranslator struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
}

// newTranslator 构造翻译器。
func newTranslator(cfg *config.File, resolved *config.Resolved, pr *prompts.Loader) *dockerfileTranslator {
	return &dockerfileTranslator{cfg: cfg, resolved: resolved, prompts: pr}
}

// translate 调一次模型，产出 Dockerfile 文本。
func (p *dockerfileTranslator) translate(ctx context.Context, st *RunState,
	spec *exportSpec, repair *repairContext) (string, error) {

	if p.resolved == nil || p.prompts == nil || st == nil {
		return "", fmt.Errorf("翻译所需配置缺失")
	}
	if spec == nil {
		return "", fmt.Errorf("没有容器事实可翻译")
	}

	ag, err := agent.New(agent.Options{
		Name:           "export/dockerfile",
		Client:         llmlog.Wrap(newLLMClient(p.cfg, p.resolved), st.LLMLog, "export/dockerfile"),
		Prompts:        p.prompts,
		Registry:       nil,
		MaxSteps:       1,
		MaxContextChar: p.cfg.ContextCharsFor(p.resolved.Provider),
		KeepRecent:     p.cfg.Agent.KeepRecentMsgs,
		MaxRetries:     p.cfg.Agent.RetriesValue(),
		ToolTimeout:    time.Minute,
		ToolMaxChars:   p.cfg.Agent.ToolOutputMaxChar,
		ParallelTools:  false,
		Temperature:    floatPtr(0.1),
		MaxWallClock:   5 * time.Minute,
		Logger:         st.Log,
	})
	if err != nil {
		return "", fmt.Errorf("创建翻译会话失败: %w", err)
	}

	user := spec.prompt()
	if repair != nil {
		var b strings.Builder
		b.WriteString(user)
		fmt.Fprintf(&b, "\n## 上一轮构建失败了（第 %d 轮），请修正\n\n", repair.Attempt)
		b.WriteString("构建日志摘要：\n```\n")
		b.WriteString(clipText(repair.Failure, 4000))
		b.WriteString("\n```\n\n上一次你给出的 Dockerfile：\n```dockerfile\n")
		b.WriteString(clipText(repair.Previous, 12000))
		b.WriteString("\n```\n\n请基于上面的失败信息重写 Dockerfile。只输出新的 ```dockerfile 代码块。\n")
		user = b.String()
	}

	res, err := ag.Run(ctx, agent.Input{
		PromptName: prompts.ExportDockerfile,
		User:       user,
	})
	if err != nil {
		return "", fmt.Errorf("翻译调用失败: %w", err)
	}

	text := extractDockerfile(res.Answer)
	if text == "" {
		return "", fmt.Errorf("模型输出里没有 Dockerfile 代码块")
	}
	if err := validateDockerfile(text, spec); err != nil {
		return "", fmt.Errorf("模型输出的 Dockerfile 不合规: %w", err)
	}
	return text, nil
}

// extractDockerfile 从模型输出里取出 Dockerfile 文本。
func extractDockerfile(s string) string {
	if m := reFence.FindStringSubmatch(s); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToUpper(trimmed), "FROM ") {
		return trimmed
	}
	return ""
}

// validateDockerfile 是唯一的硬校验：只查结构，不评判翻译质量。
func validateDockerfile(text string, spec *exportSpec) error {
	upper := strings.ToUpper(text)
	if !strings.Contains(upper, "FROM ") {
		return fmt.Errorf("缺少 FROM")
	}
	if reForbiddenCopy.MatchString(text) {
		return fmt.Errorf("出现了 COPY 依赖/产物目录（必须由 RUN 安装）")
	}

	allowed := map[string]bool{}
	for _, m := range spec.Materials {
		allowed[m.CtxPath] = true
	}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 3 {
			continue
		}
		op := strings.ToUpper(fields[0])
		if op != "COPY" && op != "ADD" {
			continue
		}
		src := strings.TrimPrefix(fields[1], "./")
		if !strings.HasPrefix(src, "materials") {
			return fmt.Errorf("COPY 源 %q 不在构建上下文允许的物料里", fields[1])
		}
		if len(allowed) > 0 && !allowed[fields[1]] {
			return fmt.Errorf("COPY 源 %q 不是本容器声明过的物料", fields[1])
		}
	}

	// 有运行阶段命令时，必须给出容器启动方式。
	needsCmd := len(spec.Runtime) > 0 || spec.MaterialOnly
	if needsCmd && !strings.Contains(upper, "CMD ") && !strings.Contains(upper, "ENTRYPOINT ") &&
		!inheritsInfraCmd(spec) {
		return fmt.Errorf("缺少 CMD/ENTRYPOINT：镜像必须有能让容器**常驻**的启动命令" +
			"（数据库/缓存这类自带入口的镜像可以继承，其它镜像必须显式写）")
	}
	return nil
}

// clipText 截断过长文本，保留头尾。
func clipText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head := max * 2 / 3
	tail := max - head
	return s[:head] + "\n...[truncated]...\n" + s[len(s)-tail:]
}
