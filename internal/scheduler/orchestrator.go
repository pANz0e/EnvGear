package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"envgear/internal/agent"
	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/llm"
	"envgear/internal/llmlog"
	"envgear/internal/prompts"
	"envgear/internal/tools"
)

// Orchestrator 是「用 LLM 做调度器」的入口。
//
// 它与固定流水线的区别只有一点：阶段不再由代码按顺序调用，而是由一个有
// 长会话上下文的调度智能体决定。调度器自己持有 planner / prepare / execute /
// verify / export / verify-export 这几个工具，能看到每次调用的结果，并在
// 最后一次验证通过后才宣布完成。
//
// 关键约束：
//   - 调度器会话贯穿整个任务生命周期，历史不会在每个阶段之间清空；
//   - 所有阶段工具串行执行（ParallelTools=false），因为它们共享 RunState；
//   - 每次模型请求的完整上下文都会落到 scheduler/context.jsonl；
//   - 成功结论必须经过任务级验收与导出验证，不允许只凭「看起来好了」收尾。
type Orchestrator struct {
	s  *Scheduler
	st *RunState
	ag *agent.Agent

	mu       sync.Mutex
	finished bool
	status   string
	reason   string
	// lastCustomVerify 记录最近一次自定义验证是否通过（用于 finish 的兜底判断）。
	lastCustomVerify *bool
	// exportAttempts 记录本会话调用 run_export 的次数，防止调度器反复重导出。
	exportAttempts int
}

// newOrchestrator 装配调度智能体。
func newOrchestrator(s *Scheduler, st *RunState) (*Orchestrator, error) {
	if s == nil || s.opts.Config == nil {
		return nil, fmt.Errorf("调度器缺少运行配置")
	}
	resolved := s.opts.SchedulerResolved
	if resolved == nil {
		resolved = s.opts.Resolved
	}
	if resolved == nil {
		return nil, fmt.Errorf("调度器角色没有解析出模型配置")
	}
	if s.opts.Prompts == nil {
		return nil, fmt.Errorf("调度器缺少提示词加载器")
	}

	o := &Orchestrator{s: s, st: st}
	cfg := s.opts.Config

	wall := time.Duration(cfg.Scheduler.MaxWallClockSec) * time.Second
	if wall <= 0 {
		wall = 2 * time.Hour
	}
	if st != nil && st.Plan != nil && st.Plan.Guide.Budget.MaxWallClockSec > 0 {
		planWall := time.Duration(st.Plan.Guide.Budget.MaxWallClockSec) * time.Second
		if planWall+30*time.Minute > wall {
			wall = planWall + 30*time.Minute
		}
	}

	ag, err := agent.New(agent.Options{
		Name:           "scheduler",
		Client:         llmlog.Wrap(newLLMClient(cfg, resolved), st.LLMLog, "scheduler"),
		Prompts:        s.opts.Prompts,
		Registry:       o.buildRegistry(),
		MaxSteps:       maxInt(resolved.MaxSteps, 30),
		MaxContextChar: cfg.ContextCharsFor(resolved.Provider),
		KeepRecent:     cfg.Agent.KeepRecentMsgs,
		MaxRetries:     cfg.Agent.RetriesValue(),
		ToolTimeout:    wall,
		ToolMaxChars:   cfg.Agent.ToolOutputMaxChar,
		ParallelTools:  false,
		Temperature:    floatPtr(0.2),
		MaxWallClock:   wall,
		Logger:         st.Log,
		OnRequest:      o.recordContext,
	})
	if err != nil {
		return nil, fmt.Errorf("创建调度智能体失败: %w", err)
	}
	o.ag = ag
	return o, nil
}

// Run 跑一次完整调度会话。
func (o *Orchestrator) Run(ctx context.Context, history []llm.Message, resume bool) error {
	if o.st == nil || o.st.Task == nil {
		return fmt.Errorf("调度器没有任务状态")
	}
	// 只有续跑才加载上一段会话；全新 run 即使复用了目录，也从空白上下文开始。
	if resume && history == nil {
		history = loadSchedulerHistory(o.st.OutDir)
	}
	user := o.initialUserMessage(resume)
	res, err := o.ag.Run(ctx, agent.Input{
		PromptName: prompts.SchedulerSystem,
		PromptVars: o.promptVars(),
		User:       user,
		History:    history,
	})
	if res != nil {
		o.saveArtifacts(res)
	}
	if err != nil {
		return fmt.Errorf("调度会话失败: %w", err)
	}
	if !o.finished {
		return fmt.Errorf("调度器没有给出最终结论（未调用 finish）")
	}
	if !strings.EqualFold(o.status, "success") {
		return fmt.Errorf("任务未达成：%s", o.reason)
	}
	return nil
}

// -----------------------------------------------------------------------------
// 工具装配
// -----------------------------------------------------------------------------

func (o *Orchestrator) buildRegistry() *tools.Registry {
	reg := tools.NewRegistry()
	add := func(name, desc, schema string, slow bool, fn func(context.Context, json.RawMessage) (string, error)) {
		reg.Add(&orchTool{o: o, name: name, desc: desc, schema: schema, slow: slow, fn: fn})
	}

	add("inspect",
		"查看当前任务状态。section 可选 summary/plan/stages/commands/acceptance/export/all。",
		`{"type":"object","properties":{"section":{"type":"string","enum":["summary","plan","stages","commands","acceptance","export","all"],"description":"要查看的部分，默认 summary"}}}`,
		false, o.toolInspect)

	add("run_planner",
		"运行规划器：探索环境并产出一份可执行的计划。可附加一段补充要求。",
		`{"type":"object","properties":{"extra_instruction":{"type":"string","description":"给规划器的额外要求（例如“上一轮验证失败，重点检查 /tmp 下的污染目录”）"}}}`,
		true, o.toolRunPlanner)

	add("run_prepare",
		"按计划启动容器、复制物料并等待就绪。",
		`{"type":"object","properties":{}}`,
		true, o.toolRunPrepare)

	add("run_execute",
		"派发执行者完成计划里的检查点（DAG）。默认只跑待办项。",
		`{"type":"object","properties":{"retry_failed":{"type":"boolean","description":"是否把之前失败/阻塞的检查点放回待办再试一次"}}}`,
		true, o.toolRunExecute)

	add("run_verify",
		"执行任务级验收。不给 cmd 时用计划里的验收标准；给了 cmd 时执行一次自定义验证。",
		`{"type":"object","properties":{`+
			`"container":{"type":"string","description":"在哪个逻辑容器里执行（自定义验证必填）"},`+
			`"cmd":{"type":"string","description":"自定义验证命令（留空则用计划验收）"},`+
			`"expect_exit":{"type":"integer","description":"期望退出码（自定义验证用，默认 0）"},`+
			`"stdout_matches":{"type":"string","description":"stdout 的 Go 正则（自定义验证可选）"}}}`,
		true, o.toolRunVerify)

	add("run_export",
		"把已验证的环境导出为 Dockerfile（单容器）或 Dockerfile + compose（多容器）。",
		`{"type":"object","properties":{}}`,
		true, o.toolRunExport)

	add("run_verify_export",
		"构建并启动导出产物，在导出环境里再跑一次验收。这是交付前的最后一道验证。",
		`{"type":"object","properties":{}}`,
		true, o.toolRunVerifyExport)

	add("container_logs",
		"查看容器日志末尾（启动失败、服务异常时用）。",
		`{"type":"object","properties":{`+
			`"container":{"type":"string","description":"逻辑容器名"},`+
			`"tail":{"type":"integer","description":"末尾行数，默认 40"}},"required":["container"]}`,
		false, o.toolContainerLogs)

	add("finish",
		"宣布任务结束。成功必须已经通过任务级验收与导出验证。",
		`{"type":"object","properties":{`+
			`"status":{"type":"string","enum":["success","failed"],"description":"任务结果"},`+
			`"reason":{"type":"string","description":"一句话说明依据"},`+
			`"force":{"type":"boolean","description":"缺少验证时仍强行结束（不推荐，会被记录）"}},"required":["status","reason"]}`,
		false, o.toolFinish)

	return reg
}

// -----------------------------------------------------------------------------
// 工具实现
// -----------------------------------------------------------------------------

func (o *Orchestrator) toolInspect(_ context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Section string `json:"section"`
	}
	_ = json.Unmarshal(raw, &a)
	return o.inspect(a.Section), nil
}

func (o *Orchestrator) toolRunPlanner(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		ExtraInstruction string `json:"extra_instruction"`
	}
	_ = json.Unmarshal(raw, &a)
	extra := strings.TrimSpace(a.ExtraInstruction)
	if o.st.Plan != nil && extra == "" {
		return fmt.Sprintf("已有计划（%s，第 %d 版），无需重复规划。若需调整，请在 extra_instruction 里写清要修正什么。\n\n%s",
			o.st.Plan.PlanID, o.st.Plan.Revision, o.phaseSummary("planner")), nil
	}
	if o.st.Plan != nil {
		_ = backupPlan(o.st.OutDir, o.st.Plan.Revision)
	}
	ph, ok := o.phase("planner").(*PlannerPhase)
	if !ok {
		return "", fmt.Errorf("planner 阶段不可用")
	}
	ph.extraInstruction = extra
	defer func() { ph.extraInstruction = "" }()
	o.st.Graph = nil // 计划变了，旧图不再可信
	return o.runPhase(ctx, "planner")
}

func (o *Orchestrator) toolRunPrepare(ctx context.Context, _ json.RawMessage) (string, error) {
	if o.topologyReady(ctx) {
		return "环境已准备且容器在运行，跳过重复 prepare。", nil
	}
	return o.runPhase(ctx, "prepare")
}

// topologyReady 判断当前拓扑是否所有容器都在运行。
func (o *Orchestrator) topologyReady(ctx context.Context) bool {
	if o.st.Topology == nil || o.st.Control == nil {
		return false
	}
	for _, svc := range o.st.Topology.Services {
		name := container.ContainerName(o.st.Topology.Project, svc.Name)
		if running, err := o.st.Control.Running(ctx, name); err != nil || !running {
			return false
		}
	}
	return len(o.st.Topology.Services) > 0
}

func (o *Orchestrator) toolRunExecute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		RetryFailed bool `json:"retry_failed"`
	}
	_ = json.Unmarshal(raw, &a)
	if o.st.Graph != nil && o.st.Graph.AllPassed() && !a.RetryFailed {
		return "所有检查点已通过，跳过重复 execute。", nil
	}
	if ph, ok := o.phase("execute").(*ExecutePhase); ok {
		ph.retryFailed = a.RetryFailed
		defer func() { ph.retryFailed = false }()
	}
	return o.runPhase(ctx, "execute")
}

func (o *Orchestrator) toolRunVerify(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Container     string `json:"container"`
		Cmd           string `json:"cmd"`
		ExpectExit    *int   `json:"expect_exit"`
		StdoutMatches string `json:"stdout_matches"`
	}
	_ = json.Unmarshal(raw, &a)

	if strings.TrimSpace(a.Cmd) == "" {
		return o.runPhase(ctx, "verify")
	}
	if o.st.Plan == nil {
		return "", fmt.Errorf("还没有计划，无法执行自定义验证")
	}
	if !o.containerExists(a.Container) {
		return "", fmt.Errorf("容器 %q 不在计划里", a.Container)
	}
	exit := 0
	if a.ExpectExit != nil {
		exit = *a.ExpectExit
	}
	probe := contracts.Probe{
		Cmd: strings.TrimSpace(a.Cmd),
		Expect: contracts.Expect{
			ExitCode:      intPtr(exit),
			StdoutMatches: strings.TrimSpace(a.StdoutMatches),
		},
	}
	dir := filepath.Join(o.st.OutDir, "evidence", "_custom_verify", time.Now().Format("20060102-150405"))
	ok, results := runProbeSet(ctx, o.st, a.Container, []contracts.Probe{probe}, dir, probeTimeout(o.st))
	o.lastCustomVerify = &ok
	var b strings.Builder
	fmt.Fprintf(&b, "自定义验证：%s\n容器：%s\n结果：%s\n", a.Cmd, a.Container, passWord(ok))
	for _, r := range results {
		fmt.Fprintf(&b, "- 退出码 %d：%s\n", r.ExitCode, r.Reason)
		if r.Observed != "" {
			fmt.Fprintf(&b, "  实测：%s\n", oneLine(r.Observed, 500))
		}
	}
	text := b.String()
	if !ok {
		return text, fmt.Errorf("自定义验证未通过")
	}
	return text, nil
}

func (o *Orchestrator) toolRunExport(ctx context.Context, _ json.RawMessage) (string, error) {
	if o.st.Export != nil && o.st.Export.Verified {
		return "导出产物已验证通过，跳过重复 export。", nil
	}
	o.exportAttempts++
	if o.exportAttempts > 2 {
		return "", fmt.Errorf("导出已连续失败 %d 次，停止重复尝试；请先修正执行环境或计划", o.exportAttempts-1)
	}
	return o.runPhase(ctx, "export")
}

func (o *Orchestrator) toolRunVerifyExport(ctx context.Context, _ json.RawMessage) (string, error) {
	if o.st.Export != nil && o.st.Export.Verified {
		return "导出验证已通过，跳过重复 verify-export。", nil
	}
	return o.runPhase(ctx, "verify-export")
}

func (o *Orchestrator) toolContainerLogs(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Container string `json:"container"`
		Tail      int    `json:"tail"`
	}
	_ = json.Unmarshal(raw, &a)
	if o.st.Control == nil {
		return "", fmt.Errorf("控制面尚未初始化")
	}
	if !o.containerExists(a.Container) {
		return "", fmt.Errorf("容器 %q 不在计划里", a.Container)
	}
	if a.Tail <= 0 {
		a.Tail = 40
	}
	return o.st.Control.Logs(ctx, o.st.ResolveTarget(a.Container), a.Tail), nil
}

func (o *Orchestrator) toolFinish(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
		Force  bool   `json:"force"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	status := strings.ToLower(strings.TrimSpace(a.Status))
	if status != "success" && status != "failed" {
		return "", fmt.Errorf("status 只能是 success 或 failed")
	}
	if o.finished {
		return "", fmt.Errorf("已经结束，不要再调用工具")
	}

	if status == "success" && !a.Force {
		acceptanceOK := o.st.Acceptance != nil && o.st.Acceptance.Passed()
		if o.lastCustomVerify != nil && *o.lastCustomVerify {
			acceptanceOK = true
		}
		if !acceptanceOK {
			return "", fmt.Errorf("任务级验收尚未通过，不能宣布成功。请先 run_verify")
		}
		if o.st.cfg != nil && o.st.cfg.Scheduler.RequireExportVerified() {
			if o.st.Export == nil || !o.st.Export.Verified {
				return "", fmt.Errorf("导出产物尚未通过验证，不能宣布成功。请先 run_export 与 run_verify_export")
			}
		}
	}

	if status == "success" {
		if err := o.finalize(ctx); err != nil {
			return "", fmt.Errorf("收尾失败: %w", err)
		}
	}

	o.mu.Lock()
	o.finished = true
	o.status = status
	o.reason = strings.TrimSpace(a.Reason)
	o.mu.Unlock()

	decision := map[string]any{
		"status":      status,
		"reason":      o.reason,
		"force":       a.Force,
		"finished_at": time.Now().Format(time.RFC3339),
		"acceptance":  acceptanceDigest(o.st),
		"export":      exportDigest(o.st),
	}
	_ = writeJSON(filepath.Join(o.st.OutDir, "scheduler", "decision.json"), decision)

	if status == "success" {
		return "已记录成功结论。请用一两句话总结交付物，然后停止调用工具。", nil
	}
	return "已记录失败结论。请说明阻塞点，然后停止调用工具。", nil
}

// finalize 在成功结论前完成交付打包与快照清理。
func (o *Orchestrator) finalize(ctx context.Context) error {
	if o.st.cfg != nil && o.st.cfg.Competition.EnabledValue() {
		if err := TryWriteAnswerPackage(o.st); err != nil {
			return fmt.Errorf("生成比赛交付包失败: %w", err)
		}
	}
	if o.st.cfg != nil && o.st.cfg.Tools.Runtime.CleanupSnapshotsOnSuccessEnabled() {
		if ph, ok := o.phase("execute").(*ExecutePhase); ok {
			ph.CleanupSnapshots(ctx, o.st)
		}
	}
	WriteUsage(o.st)
	_ = WriteReport(o.st)
	return nil
}

// -----------------------------------------------------------------------------
// 阶段调用
// -----------------------------------------------------------------------------

func (o *Orchestrator) phase(name string) PipelinePhase {
	for _, ph := range o.s.phases {
		if ph.Name() == name {
			return ph
		}
	}
	return nil
}

func (o *Orchestrator) runPhase(ctx context.Context, name string) (string, error) {
	ph := o.phase(name)
	if ph == nil {
		return "", fmt.Errorf("没有阶段 %q", name)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	o.st.Log.Info("调度器调用阶段", "stage", name)
	start := time.Now()
	err := ph.Run(ctx, o.st)
	elapsed := time.Since(start).Round(time.Second)
	if err != nil {
		SaveRunState(o.st, name+"(failed)")
		_ = WriteReport(o.st)
		o.st.Log.Error("阶段失败", "stage", name, "err", err, "elapsed", elapsed)
		return "", fmt.Errorf("阶段 %s 失败（%s）: %w\n\n当前状态：\n%s",
			name, elapsed, err, o.inspect("summary"))
	}
	SaveRunState(o.st, name+"(done)")
	WriteUsage(o.st)
	_ = WriteReport(o.st)
	o.st.Log.Info("阶段完成", "stage", name, "elapsed", elapsed)
	return fmt.Sprintf("阶段 %s 完成（%s）。\n\n%s", name, elapsed, o.phaseSummary(name)), nil
}

func (o *Orchestrator) phaseSummary(name string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n", name)
	switch name {
	case "planner":
		if o.st.Plan == nil {
			b.WriteString("没有产出计划。\n")
			break
		}
		g := &o.st.Plan.Guide
		fmt.Fprintf(&b, "decision=%s，类型=%s，容器=%d，检查点=%d\n",
			o.st.Plan.Decision, g.Task.Kind, len(g.Containers), len(g.Stages))
		if g.Task.Summary != "" {
			fmt.Fprintf(&b, "摘要：%s\n", g.Task.Summary)
		}
		for _, s := range g.Stages {
			fmt.Fprintf(&b, "- %s [%s/%s] %s\n", s.ID, s.Container, s.Phase, oneLine(s.Goal, 160))
		}
	case "prepare":
		if o.st.Topology != nil {
			fmt.Fprintf(&b, "项目=%s，容器=%d\n", o.st.Topology.Project, len(o.st.Topology.Services))
		}
	case "execute":
		if o.st.Graph != nil {
			done, total := o.st.Graph.Progress()
			fmt.Fprintf(&b, "检查点：%d/%d 已完成\n", done, total)
			for _, n := range o.st.Graph.Nodes() {
				fmt.Fprintf(&b, "- %s %s\n", n.Stage.ID, n.State)
			}
		}
	case "verify":
		if o.st.Acceptance != nil {
			fmt.Fprintf(&b, "验收：%s（%s）\n", o.st.Acceptance.State, oneLine(o.st.Acceptance.Reason, 300))
		}
	case "export":
		if o.st.Export != nil {
			fmt.Fprintf(&b, "导出目录：%s\n", o.st.Export.Dir)
			fmt.Fprintf(&b, "单容器：%v，compose：%s\n", o.st.Export.Single, o.st.Export.ComposeFile)
		}
	case "verify-export":
		if o.st.Export != nil {
			fmt.Fprintf(&b, "导出验证：%v", o.st.Export.Verified)
			if o.st.Export.Failure != "" {
				fmt.Fprintf(&b, "（%s）", oneLine(o.st.Export.Failure, 300))
			}
			b.WriteString("\n")
		}
	}
	if o.st.Graph != nil && name != "execute" {
		b.WriteString("\n")
		b.WriteString(o.st.Graph.Summary())
	}
	return b.String()
}

// -----------------------------------------------------------------------------
// 状态查看
// -----------------------------------------------------------------------------

func (o *Orchestrator) inspect(section string) string {
	section = strings.ToLower(strings.TrimSpace(section))
	if section == "" {
		section = "summary"
	}
	all := section == "all"

	var b strings.Builder
	if all || section == "summary" || section == "plan" || section == "stages" {
		fmt.Fprintf(&b, "# 任务\n\n- ID：%s\n- 原始输入：%s\n", o.st.Task.ID, oneLine(o.st.Task.RawInput, 500))
		if o.st.Plan == nil {
			b.WriteString("- 计划：尚未产出\n\n")
		} else {
			g := &o.st.Plan.Guide
			fmt.Fprintf(&b, "- 计划：%s（第 %d 版）\n- 决策：%s\n- 类型：%s\n",
				o.st.Plan.PlanID, o.st.Plan.Revision, o.st.Plan.Decision, g.Task.Kind)
			fmt.Fprintf(&b, "- 摘要：%s\n", g.Task.Summary)
			if len(g.Task.FrozenPaths) > 0 {
				fmt.Fprintf(&b, "- 冻结路径：%s\n", strings.Join(g.Task.FrozenPaths, ", "))
			}
			if g.Deploy.IsOfficial() {
				fmt.Fprintf(&b, "- 部署：official（%s）\n", g.Deploy.ComposeFile)
			} else {
				b.WriteString("- 部署：synthesized\n")
			}
			b.WriteString("\n## 容器\n\n")
			for _, c := range g.Containers {
				fmt.Fprintf(&b, "- %s：%s（%s）\n", c.Name, c.Image, c.Role)
			}
			if len(g.Mounts) > 0 {
				b.WriteString("\n## 物料\n\n")
				for _, m := range g.Mounts {
					ext := ""
					if m.External {
						ext = "，外部提供（不 COPY）"
					}
					fmt.Fprintf(&b, "- %s → %s:%s%s\n", m.Name, m.Container, m.To, ext)
				}
			}
			b.WriteString("\n## 检查点\n\n")
			for _, s := range g.Stages {
				state := "planned"
				if o.st.Graph != nil {
					if n, ok := o.st.Graph.Node(s.ID); ok && n != nil {
						state = n.State.String()
					}
				}
				fmt.Fprintf(&b, "- %s [%s/%s] %s：%s\n", s.ID, s.Container, s.Phase, state, oneLine(s.Goal, 200))
				for _, c := range s.Check {
					fmt.Fprintf(&b, "  - check: `%s` → %s\n", oneLine(c.Cmd, 180), expectText(c.Expect))
				}
			}
			fmt.Fprintf(&b, "\n## 验收标准\n\n- 在 %s 执行 `%s`\n- 期望：%s\n",
				g.Acceptance.RunIn, oneLine(g.Acceptance.Cmd, 300), expectText(g.Acceptance.Expect))
		}
		b.WriteString("\n")
	}

	if all || section == "summary" || section == "commands" {
		b.WriteString("## 构建配方（成功命令）\n\n")
		if o.st.Recipe == nil || len(o.st.Recipe.Entries()) == 0 {
			b.WriteString("（空）\n")
		} else {
			entries := o.st.Recipe.Entries()
			fmt.Fprintf(&b, "共 %d 条：\n", len(entries))
			for _, e := range entries {
				fmt.Fprintf(&b, "- [%s/%s/%s] %s\n", e.Container, e.Stage, e.Phase, oneLine(e.Command, 220))
			}
		}
		b.WriteString("\n")
	}

	if all || section == "summary" || section == "acceptance" {
		b.WriteString("## 任务级验收\n\n")
		if o.st.Acceptance == nil {
			b.WriteString("（尚未执行）\n")
		} else {
			fmt.Fprintf(&b, "- 状态：%s\n- 理由：%s\n", o.st.Acceptance.State, o.st.Acceptance.Reason)
			for _, p := range o.st.Acceptance.Probes {
				fmt.Fprintf(&b, "- `%s` → passed=%v exit=%d：%s\n",
					oneLine(p.Cmd, 180), p.Passed, p.ExitCode, oneLine(p.Reason, 200))
			}
		}
		b.WriteString("\n")
	}

	if all || section == "summary" || section == "export" {
		b.WriteString("## 导出\n\n")
		if o.st.Export == nil {
			b.WriteString("（尚未导出）\n")
		} else {
			fmt.Fprintf(&b, "- 目录：%s\n- 单容器：%v\n- compose：%s\n- 已验证：%v\n",
				o.st.Export.Dir, o.st.Export.Single, o.st.Export.ComposeFile, o.st.Export.Verified)
			if o.st.Export.Failure != "" {
				fmt.Fprintf(&b, "- 失败原因：%s\n", oneLine(o.st.Export.Failure, 400))
			}
			if o.st.Export.AnswerDir != "" {
				fmt.Fprintf(&b, "- 比赛交付包：%s\n", o.st.Export.AnswerDir)
			}
		}
	}
	return strings.TrimSpace(b.String()) + "\n"
}

// -----------------------------------------------------------------------------
// 会话落盘
// -----------------------------------------------------------------------------

func (o *Orchestrator) promptVars() map[string]string {
	return map[string]string{
		"TaskID":          o.st.Task.ID,
		"RawInput":        o.st.Task.RawInput,
		"OutDir":          o.st.OutDir,
		"WorkspaceDir":    o.st.WorkspaceDir,
		"Competition":     fmt.Sprintf("%v", competitionDelivery(o.st)),
		"HasPlan":         fmt.Sprintf("%v", o.st.Plan != nil),
		"Submission":      o.submissionKind(),
		"PlanMode":        o.planMode(),
		"MaxWallClockSec": fmt.Sprintf("%d", o.st.cfg.Scheduler.MaxWallClockSec),
	}
}

func (o *Orchestrator) submissionKind() string {
	if o.st.Plan != nil && o.st.Plan.Guide.Task.Submission != "" {
		return o.st.Plan.Guide.Task.Submission
	}
	if competitionDelivery(o.st) {
		return "incremental_dockerfile"
	}
	return "dockerfile"
}

func (o *Orchestrator) planMode() string {
	if o.st.Plan == nil {
		return "unknown"
	}
	if o.st.Plan.Guide.Deploy.IsOfficial() {
		return "official"
	}
	return "synthesized"
}

func (o *Orchestrator) initialUserMessage(resume bool) string {
	var b strings.Builder
	if resume {
		b.WriteString("这次任务是从断点恢复的。先调用 inspect 看清当前状态，再决定下一步；不要重复已经完成的阶段。\n\n")
	}
	b.WriteString("## 任务\n\n")
	b.WriteString(o.st.Task.RawInput)
	b.WriteString("\n\n## 工作目录\n\n")
	b.WriteString(o.st.WorkspaceDir)
	b.WriteString("\n\n## 你的目标\n\n")
	b.WriteString("把环境修好/搭好，用任务要求的入口验证成功，导出可重建的交付物，并在导出环境里再验证一次。")
	b.WriteString("只有 run_verify 与 run_verify_export 都通过后，才调用 finish(success)。\n")
	if competitionDelivery(o.st) {
		b.WriteString("\n这是比赛交付：必须是单容器、从官方基础镜像开始的增量 Dockerfile，不能依赖 docker-compose，构建与运行都不能联网。\n")
	}
	return b.String()
}

func (o *Orchestrator) recordContext(msgs []llm.Message) {
	if o.st != nil && !o.st.keepSchedulerContext() {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	dir := filepath.Join(o.st.OutDir, "scheduler")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	if len(msgs) > 0 && msgs[0].Role == llm.RoleSystem {
		if _, err := os.Stat(filepath.Join(dir, "system.md")); os.IsNotExist(err) {
			_ = os.WriteFile(filepath.Join(dir, "system.md"), []byte(msgs[0].Content), 0o644)
		}
	}
	entry := map[string]any{
		"ts":       time.Now().Format(time.RFC3339Nano),
		"messages": contextMessages(msgs),
	}
	line, err := json.Marshal(entry)
	if err == nil {
		f, ferr := os.OpenFile(filepath.Join(dir, "context.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if ferr == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}
	_ = writeJSON(filepath.Join(dir, "last_context.json"), entry)
}

type ctxMessage struct {
	Role      string         `json:"role"`
	Content   string         `json:"content,omitempty"`
	ToolCalls []llm.ToolCall `json:"tool_calls,omitempty"`
	ToolID    string         `json:"tool_call_id,omitempty"`
	Name      string         `json:"name,omitempty"`
}

func contextMessages(msgs []llm.Message) []ctxMessage {
	out := make([]ctxMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, ctxMessage{
			Role:      string(m.Role),
			Content:   clipMessage(m.Content, 200000),
			ToolCalls: m.ToolCalls,
			ToolID:    m.ToolCallID,
			Name:      m.Name,
		})
	}
	return out
}

func clipMessage(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("\n…[截断，原始 %d 字节]", len(s))
}

func (o *Orchestrator) saveArtifacts(res *agent.Result) {
	if res == nil {
		return
	}
	dir := filepath.Join(o.st.OutDir, "scheduler")
	_ = writeJSON(filepath.Join(dir, "transcript.json"), res.Messages)
	_ = writeToolCalls(filepath.Join(dir, "tool_calls.jsonl"), res.ToolRecords)
	_ = writeJSON(filepath.Join(dir, "usage.json"), res.Usage)
}

// loadSchedulerHistory 从 transcript.json 读取上一段调度会话（去掉 system 消息）。
func loadSchedulerHistory(outDir string) []llm.Message {
	raw, err := os.ReadFile(filepath.Join(outDir, "scheduler", "transcript.json"))
	if err != nil {
		return nil
	}
	var msgs []llm.Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil
	}
	i := 0
	for i < len(msgs) && msgs[i].Role == llm.RoleSystem {
		i++
	}
	return msgs[i:]
}

// -----------------------------------------------------------------------------
// 小工具
// -----------------------------------------------------------------------------

func (o *Orchestrator) containerExists(name string) bool {
	if o.st == nil || o.st.Plan == nil {
		return false
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, c := range o.st.Plan.Guide.Containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

func acceptanceDigest(st *RunState) map[string]any {
	if st == nil || st.Acceptance == nil {
		return nil
	}
	return map[string]any{
		"state":  string(st.Acceptance.State),
		"reason": st.Acceptance.Reason,
		"cmd":    st.Acceptance.Cmd,
	}
}

func exportDigest(st *RunState) map[string]any {
	if st == nil || st.Export == nil {
		return nil
	}
	return map[string]any{
		"dir":      st.Export.Dir,
		"verified": st.Export.Verified,
		"single":   st.Export.Single,
		"compose":  st.Export.ComposeFile,
		"answer":   st.Export.AnswerDir,
	}
}

func passWord(ok bool) string {
	if ok {
		return "通过"
	}
	return "未通过"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// orchTool 是带落盘记录的调度器工具包装。
type orchTool struct {
	o      *Orchestrator
	name   string
	desc   string
	schema string
	slow   bool
	fn     func(context.Context, json.RawMessage) (string, error)
}

func (t *orchTool) Name() string        { return t.name }
func (t *orchTool) Description() string { return t.desc }
func (t *orchTool) Schema() string      { return t.schema }
func (t *orchTool) Slow() bool          { return t.slow }

func (t *orchTool) Run(ctx context.Context, args json.RawMessage) (string, error) {
	start := time.Now()
	out, err := t.fn(ctx, args)
	t.o.logTool(t.name, string(args), out, err, time.Since(start))
	return out, err
}

func (o *Orchestrator) logTool(name, args, out string, err error, dur time.Duration) {
	entry := map[string]any{
		"ts":       time.Now().Format(time.RFC3339Nano),
		"tool":     name,
		"args":     clipMessage(args, 4000),
		"output":   clipMessage(out, 12000),
		"duration": dur.String(),
	}
	if err != nil {
		entry["error"] = err.Error()
	}
	line, merr := json.Marshal(entry)
	if merr != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	dir := filepath.Join(o.st.OutDir, "scheduler")
	if mkerr := os.MkdirAll(dir, 0o755); mkerr != nil {
		return
	}
	f, ferr := os.OpenFile(filepath.Join(dir, "tool_calls.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if ferr != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}
