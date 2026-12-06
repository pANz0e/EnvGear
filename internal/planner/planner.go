// Package planner 实现规划器智能体。
//
// 职责：把自然语言任务变成一份可机器执行的环境构建计划。
// 它通过材料工具箱在规划期取物料，并把「容器内路径」写进计划——
// 执行智能体因此永远不需要下载任何东西。
package planner

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"envgear/internal/agent"
	"envgear/internal/contracts"
	"envgear/internal/prompts"
)

// Request 是一次规划请求。
type Request struct {
	TaskID   string
	RawInput string
	// WorkspaceDir 是任务工作目录：规划器把源码/POC 放在这里，
	// 官方 compose 的相对路径也以它为基准。
	WorkspaceDir string
	// PocDir 是 PoC 存放目录（工作目录下的 poc/）。
	PocDir        string
	StagingDir    string
	AllowAutofill bool
	MaxStages     int
	MaxRepair     int // 计划解析/校验失败后的修复轮次上限

	// 以下预算是「本次会话真实可用的硬上限」，会原样写进系统提示词。
	// 让模型在规划阶段就知道能调用多少次工具、能写多少个检查点，
	// 比事后在代码里截断更有效。
	MaxSteps                int
	MaxWallClockSec         int
	MaxValidationExperiment int
	MaxCmdsPerStage         int
	MaxStageRounds          int
	MaxReplans              int
	ShellTimeoutSec         int
	MaxParallelWorkers      int

	// SearchBackend 是实际可用的检索后端名，用于如实填写溯源信息。
	SearchBackend string
	// NativeSearch 表示服务商是否提供了原生检索。
	NativeSearch bool
	// ExtraInstruction 是调度器追加给规划器的一段要求（例如「上一轮验证失败，
	// 重点检查 /tmp 下的污染目录」）。它只影响本次规划，不写进最终计划。
	ExtraInstruction string
	// PreviousPlan 是上一版计划的 JSON 文本。重规划时提供，避免规划器从零重新探索。
	PreviousPlan string
	// ExtraCheck 是可选的额外校验（例如检查物料是否真的落在磁盘上）。
	// 返回的错误文本会进入修复轮，因此措辞要能让模型知道怎么改。
	ExtraCheck func(*contracts.Plan) []string
}

// Result 是一次规划结果。
type Result struct {
	Plan      *contracts.Plan
	Report    contracts.Report
	RawAnswer string
	RunResult *agent.Result
	Repairs   int
}

// Planner 是规划器。
type Planner struct {
	ag  *agent.Agent
	pro *prompts.Loader
	log *slog.Logger
}

// New 创建规划器。
func New(ag *agent.Agent, pro *prompts.Loader, logger *slog.Logger) *Planner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Planner{ag: ag, pro: pro, log: logger.With("agent", "planner")}
}

// Plan 执行一次规划。
func (p *Planner) Plan(ctx context.Context, req Request) (*Result, error) {
	if strings.TrimSpace(req.RawInput) == "" {
		return nil, fmt.Errorf("用户输入为空")
	}
	if req.MaxStages <= 0 {
		req.MaxStages = 20
	}
	if req.MaxRepair < 0 {
		req.MaxRepair = 0
	}
	if req.MaxRepair == 0 {
		req.MaxRepair = 2
	}
	// 预算字段允许调用方不填；这里补默认值，保证提示词里永远有具体数字。
	if req.MaxSteps <= 0 {
		req.MaxSteps = 30
	}
	if req.MaxWallClockSec <= 0 {
		req.MaxWallClockSec = 360
	}
	if req.MaxValidationExperiment <= 0 {
		req.MaxValidationExperiment = 2
	}
	if req.MaxCmdsPerStage <= 0 {
		req.MaxCmdsPerStage = 80
	}
	if req.MaxStageRounds <= 0 {
		req.MaxStageRounds = 2
	}
	if req.MaxReplans < 0 {
		req.MaxReplans = 0
	}
	if req.ShellTimeoutSec <= 0 {
		req.ShellTimeoutSec = 120
	}
	if req.MaxParallelWorkers <= 0 {
		req.MaxParallelWorkers = 4
	}

	sourceMode := "unknown"
	if looksLikeSourceRef(req.RawInput) {
		sourceMode = "need_fetch"
	}

	vars := map[string]string{
		"TaskID":                  req.TaskID,
		"RawInput":                req.RawInput,
		"SourceMode":              sourceMode,
		"WorkspaceDir":            req.WorkspaceDir,
		"StagingDir":              req.StagingDir,
		"PocDir":                  req.PocDir,
		"AllowAutofill":           strconv.FormatBool(req.AllowAutofill),
		"MaxStages":               strconv.Itoa(req.MaxStages),
		"MaxSteps":                strconv.Itoa(req.MaxSteps),
		"MaxWallClockSec":         strconv.Itoa(req.MaxWallClockSec),
		"MaxWallClockMin":         strconv.Itoa((req.MaxWallClockSec + 59) / 60),
		"MaxValidationExperiment": strconv.Itoa(req.MaxValidationExperiment),
		"MaxCmdsPerStage":         strconv.Itoa(req.MaxCmdsPerStage),
		"MaxStageRounds":          strconv.Itoa(req.MaxStageRounds),
		"MaxReplans":              strconv.Itoa(req.MaxReplans),
		"ShellTimeoutSec":         strconv.Itoa(req.ShellTimeoutSec),
		"MaxParallelWorkers":      strconv.Itoa(req.MaxParallelWorkers),
	}

	p.log.Info("开始规划", "task", req.TaskID, "source_mode", sourceMode)

	run, err := p.ag.Run(ctx, agent.Input{
		PromptName: prompts.PlannerSystem,
		PromptVars: vars,
		User:       buildUserMessage(req),
	})
	if err != nil {
		return nil, fmt.Errorf("规划器运行失败: %w", err)
	}

	res := &Result{RawAnswer: run.Answer, RunResult: run}
	plan, report, parseErr := parseAndCheck(run.Answer)

	// 修复轮使用「没有工具」的会话：上一次输出不是合法 JSON 时，继续给工具只会
	// 让它重新探索（实测修复轮又跑了 10 分钟工具调用，仍然没有产出计划）。
	repairAg, rerr := p.ag.WithoutTools()
	if rerr != nil {
		p.log.Warn("创建无工具修复会话失败，退回原会话", "err", rerr)
		repairAg = p.ag
	}

	for attempt := 0; attempt < req.MaxRepair; attempt++ {
		if parseErr == nil && !report.HasError() {
			break
		}
		problemText := ""
		if parseErr != nil {
			problemText = parseErr.Error()
		} else {
			problemText = report.Render()
			// 纯函数校验过了，再做需要访问磁盘的额外检查（例如物料是否真的存在）。
			if req.ExtraCheck != nil {
				if extra := req.ExtraCheck(plan); len(extra) > 0 {
					problemText += "\n[error] 物料校验:\n"
					for _, e := range extra {
						problemText += "  - " + e + "\n"
					}
				}
			}
		}
		p.log.Warn("计划不可用，进入修复轮", "attempt", attempt+1, "problem", problemText)

		previous := run.Answer
		if len(previous) > 30000 {
			previous = previous[:30000] + "\n...[已截断]"
		}
		repairAns, rerr := repairAg.Run(ctx, agent.Input{
			PromptName: prompts.PlannerRepair,
			PromptVars: map[string]string{
				"Errors":       problemText,
				"Previous":     previous,
				"TaskID":       req.TaskID,
				"Task":         req.RawInput,
				"WorkspaceDir": req.WorkspaceDir,
			},
			User: "请按要求重新输出修正后的计划 JSON。",
		})
		if rerr != nil {
			return res, fmt.Errorf("修复轮调用失败: %w", rerr)
		}
		res.Repairs++
		res.RawAnswer = repairAns.Answer
		res.RunResult.ToolRecords = append(res.RunResult.ToolRecords, repairAns.ToolRecords...)
		res.RunResult.Usage.PromptTokens += repairAns.Usage.PromptTokens
		res.RunResult.Usage.CompletionTokens += repairAns.Usage.CompletionTokens
		res.RunResult.Usage.TotalTokens += repairAns.Usage.TotalTokens

		nextPlan, nextReport, nextErr := parseAndCheck(repairAns.Answer)
		// 修复后解析成功、但结果是个空计划（没有 containers/stages）——这比原来的
		// 「括号不配平」更糟：它会让校验报出一堆「缺少任务标识」之类的伪问题。
		// 实测就这么翻过车：模型面对一段 1 万字符的残缺 JSON，干脆回了个 {}。
		// 这种情况继续当成解析失败，并把「要完整」写进下一轮的错误说明。
		if nextErr == nil && nextPlan != nil &&
			len(nextPlan.Guide.Containers) == 0 && len(nextPlan.Guide.Stages) == 0 {
			nextErr = fmt.Errorf("修复后的输出解析成了空计划（没有 containers / stages）——" +
				"请重新输出**完整**的计划 JSON，不要省略任何必需字段")
		}
		plan, report, parseErr = nextPlan, nextReport, nextErr
	}

	if parseErr != nil {
		return res, fmt.Errorf("无法解析计划 JSON（已尝试 %d 次修复）: %w\n"+
			"常见原因：JSON 不完整（少一个 `}`）、被输出截断、或多段花括号混在一起。\n"+
			"原始输出片段:\n%s", res.Repairs, parseErr, snippet(res.RawAnswer, 1200))
	}

	// 用系统实际观测到的统计覆盖模型自报的数字，保证溯源可信。
	applyReconStats(plan, res.RunResult, req)

	res.Plan = plan
	res.Report = report
	if report.HasError() {
		p.log.Warn("计划仍有硬拒绝项", "issues", len(report.Errors()))
	} else {
		p.log.Info("规划完成",
			"stages", len(plan.Guide.Stages),
			"containers", len(plan.Guide.Containers),
			"mounts", len(plan.Guide.Mounts),
			"warnings", len(report.Warnings()))
	}
	return res, nil
}

func buildUserMessage(req Request) string {
	var b strings.Builder
	b.WriteString("请为下面这个任务产出环境构建计划。\n\n")
	b.WriteString("## 任务\n")
	b.WriteString(req.RawInput)
	b.WriteString("\n")
	b.WriteString("\n## 工作目录\n")
	b.WriteString("本次任务的工作目录是：\n")
	b.WriteString(req.WorkspaceDir)
	b.WriteString("\n\n")
	b.WriteString("- 源码放进 `src/`（即上面的暂存区），PoC 放进 `poc/`。\n")
	b.WriteString("- 用户可能在任务描述里**直接用自然语言给出源码或 PoC 的位置**（例如「源码在 D:\\\\proj」）。\n")
	b.WriteString("  你必须自己解析出那个路径、用 `fs_list` 确认它真的存在，然后把它写进 `mounts[].local_path`。\n")
	b.WriteString("- 如果路径在你的工作目录之外，仍然可以**只读**访问，直接用绝对路径即可。\n")
	b.WriteString("\n")
	b.WriteString("\n## 提醒\n")
	if req.AllowAutofill {
		b.WriteString("- 缺失信息请自行做合理假设，并写进 assumptions，不要停下来问我。\n")
	} else {
		b.WriteString("- 缺失关键信息时把 decision 设为 need_info 并在 open_questions 说明。\n")
	}
	b.WriteString("- 物料必须由你现在取到暂存区，并把真实 staging_path 与 sha256 写进 materials。\n")
	b.WriteString("- 计划里执行者只认容器内路径（如 /src），不要写 URL。\n")
	if strings.TrimSpace(req.ExtraInstruction) != "" {
		b.WriteString("\n## 调度器补充要求（优先处理）\n\n")
		b.WriteString(req.ExtraInstruction)
		b.WriteString("\n")
	}
	if strings.TrimSpace(req.PreviousPlan) != "" {
		b.WriteString("\n## 上一版计划（如果它被校验拒绝，请基于它修正；不要从零重新探索）\n\n")
		b.WriteString("```json\n")
		b.WriteString(req.PreviousPlan)
		b.WriteString("\n```\n\n")
		b.WriteString("请保留其中仍然正确的诊断与检查点，只修正错误或与当前事实冲突的部分。\n")
	}
	return b.String()
}

// looksLikeSourceRef 粗判用户输入里是否带了一个可获取的来源。
func looksLikeSourceRef(s string) bool {
	l := strings.ToLower(s)
	for _, key := range []string{"http://", "https://", "git@", "github.com", "gitee.com", "gitlab.com", ".tar.gz", ".zip"} {
		if strings.Contains(l, key) {
			return true
		}
	}
	return false
}

// parseAndCheck 解析 JSON 并做规范化与校验。
func parseAndCheck(answer string) (*contracts.Plan, contracts.Report, error) {
	raw, err := extractJSON(answer)
	if err != nil {
		return nil, contracts.Report{}, err
	}
	var plan contracts.Plan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return nil, contracts.Report{}, fmt.Errorf("JSON 解析失败: %w", err)
	}
	if plan.TaskID == "" {
		plan.TaskID = plan.Guide.Task.ID
	}
	contracts.Normalize(&plan)
	report := contracts.Validate(&plan)
	return &plan, report, nil
}

// ExtractJSON 从模型输出里抠出 JSON 对象（供局部重规划等复用）。
func ExtractJSON(s string) (string, error) { return extractJSON(s) }

// extractJSON 从模型输出里抠出 JSON 对象。
//
// 做法是**按括号配平扫描**，而不是「第一个 { 到最后一个 }」。
// 后者在模型输出里出现多段花括号（比如先给个例子、再给正式答案，或在 JSON
// 后面又补了一段说明）时会切出一段既不是开头也不是结尾的非法文本，
// 报出的错误还极其含糊（invalid character …）。medusa 那轮就是这样把任务干掉的。
func extractJSON(s string) (string, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return "", fmt.Errorf("模型输出为空")
	}
	// 去掉 Markdown 代码块围栏（可能有多段围栏，逐段试）。
	if strings.HasPrefix(t, "```") {
		if idx := strings.Index(t, "\n"); idx >= 0 {
			t = t[idx+1:]
		}
		if idx := strings.LastIndex(t, "```"); idx >= 0 {
			t = t[:idx]
		}
		t = strings.TrimSpace(t)
	}
	if strings.HasPrefix(t, "{") && json.Valid([]byte(t)) {
		return t, nil
	}

	// 从每个 '{' 起做配平扫描，返回第一个合法的 JSON 对象。
	for i := 0; i < len(t); i++ {
		if t[i] != '{' {
			continue
		}
		end := matchingBrace(t, i)
		if end < 0 {
			continue
		}
		candidate := t[i : end+1]
		if json.Valid([]byte(candidate)) {
			return candidate, nil
		}
	}

	// 一个都不合法：给出可读的诊断（尽量指出第一处语法错误）。
	if start := strings.Index(t, "{"); start >= 0 {
		if end := matchingBrace(t, start); end > start {
			var probe map[string]json.RawMessage
			if err := json.Unmarshal([]byte(t[start:end+1]), &probe); err != nil {
				return "", fmt.Errorf("JSON 不合法: %w", err)
			}
		}
	}
	return "", fmt.Errorf("输出里找不到合法的 JSON 对象（可能被截断、或多段花括号混在一起）")
}

// matchingBrace 从 start 处的 '{' 开始做括号配平扫描，返回配对的 '}' 下标。
//
// 会跳过字符串字面量与转义，避免把字符串里的括号算进层级。
func matchingBrace(s string, start int) int {
	depth := 0
	inStr := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		switch {
		case inStr:
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inStr = false
			}
		case ch == '"':
			inStr = true
		case ch == '{':
			depth++
		case ch == '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// applyReconStats 用系统观测值覆盖模型自报的侦察统计。
func applyReconStats(plan *contracts.Plan, run *agent.Result, req Request) {
	stats := contracts.ReconSummary{SearchBackend: req.SearchBackend}
	if stats.SearchBackend == "" {
		stats.SearchBackend = "none"
	}
	for _, rec := range run.ToolRecords {
		stats.ToolCalls++
		failed := rec.Error != ""
		switch rec.Name {
		case "web_search":
			stats.SearchQueries++
		case "web_fetch":
			if !failed {
				stats.URLsFetched++
			}
		case "download", "git_clone":
			if !failed {
				stats.MaterialsFetched++
				stats.URLsFetched++
			}
		}
	}
	// 模型若声称降级了而我们没有原生检索，保持「无原生」这一事实。
	if !req.NativeSearch && strings.EqualFold(stats.SearchBackend, "native") {
		stats.SearchBackend = "builtin"
	}
	plan.Recon = stats
}

func snippet(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(截断)"
}
