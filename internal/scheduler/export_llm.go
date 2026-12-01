package scheduler

import (
	"context"
	"fmt"
	"path/filepath"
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
	Phase    string // build | runtime
	Failure  string
	Previous string
	Observed string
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
		if repair.Phase == "runtime" {
			fmt.Fprintf(&b, "\n## 导出镜像能构建，但在里面跑验收失败了（第 %d 轮），请修正\n\n", repair.Attempt)
			b.WriteString("验收实测输出：\n```\n")
			b.WriteString(clipText(repair.Observed, 6000))
			b.WriteString("\n```\n\n")
			b.WriteString("这通常意味着 Dockerfile 漏掉了某个关键状态变更，或者 CMD/启动方式不对。\n")
		} else {
			fmt.Fprintf(&b, "\n## 上一轮构建失败了（第 %d 轮），请修正\n\n", repair.Attempt)
			b.WriteString("构建日志摘要：\n```\n")
			b.WriteString(clipText(repair.Failure, 4000))
			b.WriteString("\n```\n\n")
		}
		b.WriteString("上一次你给出的 Dockerfile：\n```dockerfile\n")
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
	from := firstFromImage(text)
	if from == "" {
		return fmt.Errorf("缺少 FROM")
	}
	if spec != nil && spec.Base != "" {
		if normalizeImage(from) != normalizeImage(spec.Base) {
			return fmt.Errorf("第一条 FROM 必须是基础镜像 %q，实际 %q", spec.Base, from)
		}
	}
	if reForbiddenCopy.MatchString(text) {
		return fmt.Errorf("出现了 COPY 依赖/产物目录（必须由 RUN 安装）")
	}

	allowed := map[string]bool{}
	for _, m := range spec.Materials {
		allowed[m.CtxPath] = true
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		fields := strings.Fields(trimmed)
		if len(fields) < 3 {
			continue
		}
		op := strings.ToUpper(fields[0])
		if op != "COPY" && op != "ADD" {
			continue
		}
		src := strings.TrimPrefix(fields[1], "./")
		if !strings.HasPrefix(src, "materials") && !strings.HasPrefix(src, "assets") {
			return fmt.Errorf("COPY 源 %q 不在构建上下文允许的物料里", fields[1])
		}
		if len(allowed) == 0 {
			return fmt.Errorf("本容器没有声明任何可 COPY 的物料，不能 COPY %q", fields[1])
		}
		if !allowed[fields[1]] {
			return fmt.Errorf("COPY 源 %q 不是本容器声明过的物料", fields[1])
		}
		// 外部提供的物料（例如判分只读挂载的官方 PoC）不允许 COPY 进镜像。
		for _, m := range spec.Materials {
			if !m.External {
				continue
			}
			if strings.Contains(trimmed, m.Name) || (m.To != "" && strings.Contains(trimmed, m.To)) {
				return fmt.Errorf("物料 %q 由外部提供，不允许 COPY 进镜像", m.Name)
			}
		}
	}

	// 冻结路径校验：只拒绝「写入冻结路径」的指令。
	if spec != nil && len(spec.FrozenPaths) > 0 {
		for _, line := range strings.Split(text, "\n") {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if writesFrozen(t, spec.FrozenPaths) {
				return fmt.Errorf("Dockerfile 试图改动冻结路径：%q", t)
			}
		}
	}

	// 启动方式：
	//   - project_run：必须有 CMD/ENTRYPOINT，否则 `docker compose up` 后容器立刻退出；
	//   - cve_repro：判分器用 `--entrypoint sh` 跑官方 PoC，不依赖我们设置的 CMD；
	//     允许继承基础镜像的入口（很多 CVE 镜像自带 `/entrypoint.sh` 常驻）。
	needsCmd := false
	if spec.TaskKind != "cve_repro" {
		needsCmd = len(spec.Runtime) > 0 || spec.MaterialOnly || spec.OnlyObservations ||
			strings.TrimSpace(spec.EntryCmd) != ""
	}
	hasStart := hasInstruction(text, "CMD") || hasInstruction(text, "ENTRYPOINT")
	if needsCmd && !hasStart && !inheritsInfraCmd(spec) {
		return fmt.Errorf("缺少 CMD/ENTRYPOINT：镜像必须有能让容器**常驻**的启动命令" +
			"（数据库/缓存这类自带入口的镜像可以继承，其它镜像必须显式写）")
	}
	return nil
}

// hasInstruction 判断 Dockerfile 里是否真的有一行 CMD/ENTRYPOINT 指令。
//
// 不能用 strings.Contains：注释里的 "CMD/ENTRYPOINT inherited from base" 会让
// 朴素匹配误以为写了启动命令（实测踩过，导出的镜像其实没有 CMD）。
func hasInstruction(text, op string) bool {
	op = strings.ToUpper(op)
	for _, line := range strings.Split(text, "\n") {
		t := strings.ToUpper(strings.TrimSpace(line))
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, op+" ") || strings.HasPrefix(t, op+"[") {
			return true
		}
	}
	return false
}

// firstFromImage 返回第一条 FROM 的镜像名（去掉 AS 别名）。
func firstFromImage(text string) string {
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		up := strings.ToUpper(t)
		if !strings.HasPrefix(up, "FROM ") {
			continue
		}
		rest := strings.TrimSpace(t[len("FROM "):])
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return ""
		}
		return fields[0]
	}
	return ""
}

// normalizeImage 用于比较镜像名（大小写与 docker.io 前缀不敏感）。
func normalizeImage(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "docker.io/")
	if strings.HasPrefix(s, "library/") {
		s = strings.TrimPrefix(s, "library/")
	}
	return s
}

// writesFrozen 判断一条 Dockerfile 指令是否把「写操作」落在冻结路径上。
//
// 只看目标，不看来源：`ln -sf /app/build/programs/sndfile-info /usr/local/bin/x`
// 只是在 /usr/local/bin 建链接，允许；`rm -rf /app/x` 才是改冻结区。
func writesFrozen(line string, frozen []string) bool {
	fields := splitWords(strings.TrimSpace(line))
	if len(fields) == 0 {
		return false
	}
	op := strings.ToUpper(fields[0])
	if op == "COPY" || op == "ADD" {
		if len(fields) < 2 {
			return false
		}
		return underAny(frozen, fields[len(fields)-1])
	}
	if op != "RUN" {
		return false
	}
	script := strings.TrimSpace(line[len("RUN"):])
	return scriptWritesFrozen(script, frozen, 0)
}

func scriptWritesFrozen(script string, frozen []string, depth int) bool {
	if depth > 3 {
		return false
	}
	for _, seg := range splitShellSegments(script) {
		fields := splitWords(seg)
		if len(fields) == 0 {
			continue
		}
		// 写重定向：`> target` / `>> target`
		for i, f := range fields {
			if (f == ">" || f == ">>") && i+1 < len(fields) {
				if underAny(frozen, fields[i+1]) {
					return true
				}
			}
			if strings.HasPrefix(f, ">") && len(f) > 1 && f != ">&1" {
				if underAny(frozen, strings.TrimPrefix(f, ">")) {
					return true
				}
			}
		}
		// 跳过环境变量赋值与包装命令，取真正的命令词。
		i := 0
		for i < len(fields) && (isEnvAssign(fields[i]) || isWrapper(fields[i])) {
			i++
		}
		if i >= len(fields) {
			continue
		}
		cmd := filepath.Base(fields[i])
		args := fields[i+1:]
		switch cmd {
		case "sh", "bash", "ash", "dash":
			if idx := indexOfDashC(args); idx >= 0 && idx+1 < len(args) {
				if scriptWritesFrozen(args[idx+1], frozen, depth+1) {
					return true
				}
			}
		case "rm", "chmod", "chown", "truncate", "mkdir", "touch", "tee":
			for _, a := range args {
				if isPathLike(a) && underAny(frozen, a) {
					return true
				}
			}
		case "sed":
			for _, a := range args {
				if strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "--in-place") {
					for _, b := range args {
						if isPathLike(b) && underAny(frozen, b) {
							return true
						}
					}
				}
			}
		case "mv", "cp", "ln", "install":
			// 最后一个路径参数是目标；`ln -s src dst` 只看 dst。
			var dest string
			for _, a := range args {
				if isPathLike(a) && !strings.HasPrefix(a, "-") {
					dest = a
				}
			}
			if dest != "" && underAny(frozen, dest) {
				return true
			}
		case "dd":
			for _, a := range args {
				if strings.HasPrefix(a, "of=") && underAny(frozen, strings.TrimPrefix(a, "of=")) {
					return true
				}
			}
		}
	}
	return false
}

func isWrapper(tok string) bool {
	switch tok {
	case "sudo", "time", "exec", "command", "nohup", "setsid", "env", "stdbuf":
		return true
	}
	return false
}

func isPathLike(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.Contains(s, "/")
}

func underAny(frozen []string, p string) bool {
	p = strings.TrimSpace(strings.Trim(p, `"'`))
	if p == "" {
		return false
	}
	for _, f := range frozen {
		f = strings.TrimSuffix(strings.TrimSpace(f), "/")
		if f == "" {
			continue
		}
		if p == f || strings.HasPrefix(p, f+"/") {
			return true
		}
	}
	return false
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
