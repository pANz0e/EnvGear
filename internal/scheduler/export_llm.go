package scheduler

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"envgear/internal/agent"
	"envgear/internal/contracts"
	"envgear/internal/llmlog"
	"envgear/internal/prompts"
)

// 用一次「简单对话」把构建配方翻译成 Dockerfile。
//
// 为什么交给模型而不是纯代码：命令到 Dockerfile 的映射不是 1:1 的。
// worker 写命令时带的是「执行意图」——`cd /src && yarn install > /tmp/y.log 2>&1`、
// `timeout 300 make -j`, `bash -c '... &'`——而 Dockerfile 需要的是「构建意图」：
// 合并连续命令、把 cd 提成 WORKDIR、去掉日志重定向、去掉探测包装。
// 规则越堆越多，代码就越像在猜；这类翻译正是模型擅长的形态。
//
// 但**判定权仍在代码手里**：模型输出之后要过一遍硬校验（见 validateDockerfile），
// 不合规就退回确定性的代码渲染器。模型只负责翻译，不负责决定「什么算合规」。

// reFence 抠出 ```dockerfile 代码块。
var reFence = regexp.MustCompile("(?s)```(?:dockerfile|Dockerfile)?\\s*\n(.*?)```")

// reForbiddenCopy 匹配「COPY 依赖/产物目录」——这份 Dockerfile 的核心约束。
var reForbiddenCopy = regexp.MustCompile(
	`(?im)^\s*(?:COPY|ADD)\s+.*(node_modules|/vendor/|^vendor/|\.venv|site-packages|/dist/|/target/|\.yarn/cache|__pycache__)`)

// translateDockerfile 调一次模型，把配方翻成 Dockerfile。失败返回错误，由调用方回退。
func (p *ExportPhase) translateDockerfile(ctx context.Context, st *RunState,
	plan *imagePlan, entries []RecipeEntry) (string, error) {

	if p.resolved == nil || p.prompts == nil || st == nil {
		return "", fmt.Errorf("翻译所需配置缺失")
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
		MaxWallClock:   3 * time.Minute,
		Logger:         st.Log,
	})
	if err != nil {
		return "", fmt.Errorf("创建翻译会话失败: %w", err)
	}

	res, err := ag.Run(ctx, agent.Input{
		PromptName: prompts.ExportDockerfile,
		User:       buildTranslateInput(plan, entries),
	})
	if err != nil {
		return "", fmt.Errorf("翻译调用失败: %w", err)
	}

	text := extractDockerfile(res.Answer)
	if text == "" {
		return "", fmt.Errorf("模型输出里没有 Dockerfile 代码块")
	}
	if err := validateDockerfile(text, plan); err != nil {
		return "", fmt.Errorf("模型输出的 Dockerfile 不合规: %w", err)
	}
	return text, nil
}

// buildTranslateInput 把配方与容器上下文拼成给模型看的输入。
func buildTranslateInput(plan *imagePlan, entries []RecipeEntry) string {
	var b strings.Builder

	b.WriteString("## 容器\n")
	fmt.Fprintf(&b, "- 逻辑名：%s\n", plan.Container)
	fmt.Fprintf(&b, "- 基础镜像：%s\n", plan.Base)
	if plan.Workdir != "" && plan.Workdir != "/" {
		fmt.Fprintf(&b, "- 默认工作目录：%s\n", plan.Workdir)
	} else {
		b.WriteString("- 工作目录：**不要写 WORKDIR /**（会让基础镜像的入口脚本在错误的 cwd 下运行）\n")
	}
	if plan.CmdWorkdir != "" {
		fmt.Fprintf(&b, "- 启动命令的工作目录：%s\n", plan.CmdWorkdir)
	}
	if plan.CmdFromImage {
		b.WriteString("- 启动命令：**不要写 CMD**，保留基础镜像自带的启动命令（这是数据库/缓存类镜像）。\n")
	} else if plan.CmdLine != "" {
		fmt.Fprintf(&b, "- 启动命令：%s\n", plan.CmdLine)
	}
	if len(plan.EnvLines) > 0 {
		b.WriteString("- 需要保留的环境变量（ENV）：\n")
		for _, e := range plan.EnvLines {
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	b.WriteString("\n## 源码物料（只能 COPY 这些）\n")
	if len(plan.CopyLines) == 0 {
		b.WriteString("（无）\n")
	}
	for _, l := range plan.CopyLines {
		fmt.Fprintf(&b, "- %s\n", l)
	}
	if len(plan.DerivedDirs) > 0 {
		b.WriteString("\n注意：下列目录**不要** COPY，它们是依赖/产物，必须由 RUN 安装或生成：\n")
		for _, d := range plan.DerivedDirs {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}

	b.WriteString("\n## 构建命令（按执行顺序，kind=build）\n")
	for i, e := range entries {
		if !strings.EqualFold(strings.TrimSpace(e.Kind), "build") {
			continue
		}
		fmt.Fprintf(&b, "%d. [%s/%s]\n%s\n\n", i+1, e.Stage, e.Phase, e.Command)
	}

	b.WriteString("## 要求\n")
	b.WriteString("请输出一个 ```dockerfile 代码块。记住：依赖必须靠 RUN 安装，绝不能 COPY 依赖目录。\n")
	return b.String()
}

// extractDockerfile 从模型输出里取出 Dockerfile 文本。
func extractDockerfile(s string) string {
	if m := reFence.FindStringSubmatch(s); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	// 没有代码块时，若整段就像 Dockerfile（含 FROM），也接受。
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToUpper(trimmed), "FROM ") {
		return trimmed
	}
	return ""
}

// validateDockerfile 是模型输出的硬校验：不通过就回退到代码渲染器。
func validateDockerfile(text string, plan *imagePlan) error {
	upper := strings.ToUpper(text)
	if !strings.Contains(upper, "FROM ") {
		return fmt.Errorf("缺少 FROM")
	}
	// 基础镜像自带 CMD 的容器（数据库/缓存）不要求写 CMD。
	if !plan.CmdFromImage && !strings.Contains(upper, "CMD ") {
		return fmt.Errorf("缺少 CMD")
	}
	if reForbiddenCopy.MatchString(text) {
		return fmt.Errorf("出现了 COPY 依赖/产物目录（违反核心约束）")
	}
	// COPY 的源必须在允许的物料清单里。
	allowed := map[string]bool{}
	for _, l := range plan.CopyLines {
		fields := strings.Fields(l)
		if len(fields) >= 2 {
			allowed[fields[1]] = true
		}
	}
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(t), "COPY ") {
			continue
		}
		fields := strings.Fields(t)
		if len(fields) < 3 {
			continue
		}
		src := strings.TrimPrefix(fields[1], "./")
		if !strings.HasPrefix(src, "materials/") {
			return fmt.Errorf("COPY 源 %q 不在物料清单里", fields[1])
		}
		if len(allowed) > 0 && !allowed[fields[1]] {
			return fmt.Errorf("COPY 源 %q 不是本容器声明的物料", fields[1])
		}
	}
	return nil
}

// dockerfileFromEntries 是模型不可用时的确定性回退：一条命令一个 RUN。
func dockerfileFromEntries(plan *imagePlan) string {
	return renderDockerfile(plan, nil, false)
}

var _ = contracts.Stage{}
