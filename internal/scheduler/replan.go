package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"envgear/internal/agent"
	"envgear/internal/contracts"
	"envgear/internal/llmlog"
	"envgear/internal/planner"
	"envgear/internal/prompts"
	"envgear/internal/worker"
)

// replanRequest 是「某个里程碑重试耗尽，需要局部重规划」的请求。
type replanRequest struct {
	node    *contracts.Node
	facts   *AttemptFact
	records []agent.ToolRecord
}

// replanResponse 是规划器对局部重规划的答复。
type replanResponse struct {
	Decision string            `json:"decision"`
	Reason   string            `json:"reason"`
	Stages   []contracts.Stage `json:"stages"`
}

// applyReplan 处理一次局部重规划。
//
// 顺序是刻意的：**先规划，后回滚**。
// planner 需要看到失败现场（容器现状、探针实测、试过的命令）才能判断怎么改；
// 先回滚会把证据抹掉，只能让它瞎猜。
func (e *ExecutePhase) applyReplan(ctx context.Context, st *RunState, graph *contracts.StageGraph,
	workers map[string]*worker.Worker, req replanRequest) error {

	max := e.cfg.Tools.Runtime.MaxReplans
	if st.Replans >= max {
		return fmt.Errorf("已达到重规划次数上限 %d", max)
	}
	st.Replans++

	failedID := req.node.Stage.ID
	scope := graph.DownstreamOf(failedID)
	st.Log.Warn("重试耗尽，开始局部重规划",
		"failed_stage", failedID, "scope", scope, "replan", st.Replans, "max", max)

	newStages, reason, err := e.requestReplan(ctx, st, graph, req, scope)
	if err != nil {
		return err
	}
	if newStages == nil {
		return fmt.Errorf("规划器放弃修复: %s", reason)
	}
	st.Log.Info("重规划完成", "reason", reason, "new_stages", len(newStages))

	// 组装新的完整 stage 列表：范围外的原样保留，范围内的替换掉。
	scopeSet := map[string]bool{}
	for _, id := range scope {
		scopeSet[id] = true
	}
	full := make([]contracts.Stage, 0, len(st.Plan.Guide.Stages)+len(newStages))
	for _, s := range st.Plan.Guide.Stages {
		if scopeSet[s.ID] {
			continue
		}
		full = append(full, s)
	}
	full = append(full, newStages...)

	// 用完整校验器检查：依赖闭环、容器存在、check/pre_check 齐备……
	candidate := *st.Plan
	candidate.Guide.Stages = full
	contracts.Normalize(&candidate)
	rep := contracts.Validate(&candidate)
	if rep.HasError() {
		return fmt.Errorf("重规划产出未通过校验:\n%s", rep.Render())
	}

	// 回滚到最近一次成功快照，让新子图从干净状态开始。
	// 走与重试同一个 rollbackTo：它负责「回滚失败就把容器重建回来」。
	target := req.node.Stage.Container
	if tag := graph.LatestSnapshotIn(target); tag != "" {
		e.rollbackTo(ctx, st, target, tag)
	}

	// 换掉 stage 定义，并把「仍然存在的已通过节点」的状态搬过来。
	//
	// 顺序不能反：必须先拍快照再替换，因为 ReplaceStages 是**原地**换掉节点集合，
	// 事后再去看旧图只会看到一堆 Pending（实测踩过：重规划后已通过的里程碑全部重跑）。
	saved := graph.SatisfiedSnapshot()
	if err := graph.ReplaceStages(candidate.Guide.Stages); err != nil {
		return fmt.Errorf("重建 stage 图失败: %w", err)
	}
	kept := graph.Restore(saved)
	st.Plan.Guide.Stages = candidate.Guide.Stages
	st.Log.Info("stage 图已重建", "carried_over", kept,
		"order", strings.Join(graph.Order(), " → "))

	// 把改过的计划写回磁盘（备份旧版 + revision 自增）。
	// 不写的话磁盘上的 plan 会停在重规划之前，离线入口读到的就是过期计划。
	if err := persistPlanAfterReplan(st); err != nil {
		st.Log.Warn("更新落盘计划失败（不影响本次运行）", "err", err)
	}

	// 配方同步作废：被替换/删除的 stage 的指令不再有效。
	keep := map[string]bool{}
	for _, id := range kept {
		keep[id] = true
	}
	// 重规划可能涉及多个容器：逐个作废，避免删掉 stage 的其他容器还留着失效指令。
	for _, c := range affectedContainers(newStages) {
		if dropped := st.Recipe.Retain(c, keep); dropped > 0 {
			st.Log.Info("重规划后作废配方记录", "container", c, "dropped", dropped)
		}
	}

	// 受影响的容器换冷重启的 worker（旧会话的世界模型已经错了）。
	for _, c := range affectedContainers(newStages) {
		w, err := e.buildWorker(st, c)
		if err != nil {
			return err
		}
		workers[c] = w
		st.Log.Info("worker 已冷重启", "container", c, "reason", "局部重规划")
	}
	return nil
}

// requestReplan 调规划器产出新的子图。返回 (nil, reason, nil) 表示规划器放弃。
func (e *ExecutePhase) requestReplan(ctx context.Context, st *RunState, graph *contracts.StageGraph,
	req replanRequest, scope []string) ([]contracts.Stage, string, error) {

	g := &st.Plan.Guide

	var containers strings.Builder
	for _, c := range g.Containers {
		fmt.Fprintf(&containers, "- `%s`：镜像 `%s`，角色 %s\n", c.Name, c.Image, c.Role)
		for _, m := range g.Mounts {
			if m.Container != c.Name {
				continue
			}
			mode := "只读"
			if !m.IsReadonly() {
				mode = "可写"
			}
			fmt.Fprintf(&containers, "  - 物料挂载 `%s` → `%s`（%s）\n", m.Name, m.To, mode)
		}
	}

	var passed strings.Builder
	for _, n := range graph.Nodes() {
		if !n.State.Satisfied() {
			continue
		}
		fmt.Fprintf(&passed, "- `%s`（%s）：%s\n", n.Stage.ID, n.State, n.Stage.Goal)
	}
	if passed.Len() == 0 {
		passed.WriteString("（无）\n")
	}

	// 重规划 agent 是**冷启动**的：它没读过项目、没看过上一版的思考过程。
	// 所以除了失败事实，还必须把「上一版为什么这么定」和「已经建立起了什么」喂给它，
	// 否则它只能靠猜，等于把已经想明白的事再错一遍。
	rationale := buildPlanRationale(st.Plan)
	established := buildEstablishedContext(graph)

	// 范围内的现有定义，供 planner 决定「保留/改/删」。
	var scopeDefs strings.Builder
	scopeSet := map[string]bool{}
	for _, id := range scope {
		scopeSet[id] = true
	}
	for _, n := range graph.Nodes() {
		if !scopeSet[n.Stage.ID] {
			continue
		}
		raw, err := json.MarshalIndent(n.Stage, "", "  ")
		if err != nil {
			continue
		}
		fmt.Fprintf(&scopeDefs, "- `%s`（当前状态 %s）：\n```json\n%s\n```\n", n.Stage.ID, n.State, raw)
	}

	taskSummary := g.Task.Summary
	if taskSummary == "" {
		taskSummary = st.Task.RawInput
	}

	vars := map[string]string{
		"TaskSummary":  taskSummary,
		"TaskKind":     g.Task.Kind,
		"TaskDetail":   buildTaskDetail(g),
		"Containers":   containers.String(),
		"Rationale":    rationale,
		"Established":  established,
		"PassedStages": passed.String(),
		"FailedStage":  req.node.Stage.ID,
		"Scope":        strings.Join(scope, ", "),
		"ScopeStages":  scopeDefs.String(),
		"Facts":        req.facts.RenderForPlanner(),
	}

	ag, err := agent.New(agent.Options{
		Name:           "planner/replan",
		Client:         llmlog.Wrap(newLLMClient(e.cfg, e.resolved), st.LLMLog, "planner/replan"),
		Prompts:        e.prompts,
		Registry:       nil,
		MaxSteps:       4,
		MaxContextChar: e.cfg.ContextCharsFor(e.resolved.Provider),
		KeepRecent:     e.cfg.Agent.KeepRecentMsgs,
		MaxRetries:     e.cfg.Agent.RetriesValue(),
		ToolTimeout:    time.Minute,
		ToolMaxChars:   e.cfg.Agent.ToolOutputMaxChar,
		ParallelTools:  false,
		Temperature:    floatPtr(e.cfg.Agent.TemperatureValue()),
		MaxWallClock:   time.Duration(e.cfg.Agent.MaxWallClockS) * time.Second,
		Logger:         st.Log,
	})
	if err != nil {
		return nil, "", fmt.Errorf("创建重规划智能体失败: %w", err)
	}

	// 两次机会：第一次正常请求，解析失败就带上错误重问一次。
	// 重规划是「修复失败」的最后手段，绝不能因为一次输出格式问题就整条链失败
	// （medusa 那轮就是被一个非法 JSON 直接干掉的）。
	var (
		raw  string
		resp replanResponse
	)
	parseErr := error(nil)
	for attempt := 1; attempt <= 2; attempt++ {
		v := make(map[string]string, len(vars)+1)
		for k, val := range vars {
			v[k] = val
		}
		userMsg := "请只输出局部重规划的 JSON。"
		if parseErr != nil {
			v["ParseError"] = parseErr.Error()
			userMsg = "上一次输出无法解析。请**只**输出一个 JSON 对象，不要解释、不要代码块围栏。"
		}

		res, runErr := ag.Run(ctx, agent.Input{
			PromptName: prompts.PlannerReplan,
			PromptVars: v,
			User:       userMsg,
		})
		if runErr != nil {
			return nil, "", fmt.Errorf("重规划调用失败: %w", runErr)
		}

		raw, parseErr = planner.ExtractJSON(res.Answer)
		if parseErr == nil {
			if err := json.Unmarshal([]byte(raw), &resp); err == nil {
				break
			} else {
				parseErr = fmt.Errorf("JSON 解析失败: %w", err)
			}
		}
		if attempt == 2 {
			dir := filepath.Join(st.OutDir, "replans")
			_ = writeText(filepath.Join(dir, fmt.Sprintf("replan-%02d.bad.txt", st.Replans)), res.Answer)
			return nil, "", fmt.Errorf("重规划输出无法解析（已重试一次）: %w", parseErr)
		}
		st.Log.Warn("重规划输出无法解析，要求重新输出", "attempt", attempt, "err", parseErr)
	}

	// 落盘，便于事后复盘。
	dir := filepath.Join(st.OutDir, "replans")
	_ = writeText(filepath.Join(dir, fmt.Sprintf("replan-%02d.json", st.Replans)), raw)

	switch strings.TrimSpace(resp.Decision) {
	case "give_up":
		return nil, strings.TrimSpace(resp.Reason), nil
	case "", "replan":
	default:
		return nil, "", fmt.Errorf("重规划 decision 非法: %q", resp.Decision)
	}

	if len(resp.Stages) == 0 {
		return nil, "", fmt.Errorf("重规划没有给出任何 stage")
	}
	if err := e.checkReplanScope(resp.Stages, graph, scope); err != nil {
		return nil, "", err
	}
	return resp.Stages, strings.TrimSpace(resp.Reason), nil
}

// buildTaskDetail 把「任务本身是什么」渲染给重规划 agent。
//
// 它没有工具、没读过项目，所以任务里那些关键前提（CVE 的脆弱版本与触发条件、
// 项目的启动方式）必须原样给它，不能指望它去查。
func buildTaskDetail(g *contracts.Guide) string {
	var b strings.Builder
	if t := g.Task.CVE; t != nil {
		fmt.Fprintf(&b, "- 漏洞：%s（%s %s）\n", t.ID, t.Component, t.VulnerableVersion)
		if t.PatchVersion != "" {
			fmt.Fprintf(&b, "- 修复版本（用于差分判定）：%s\n", t.PatchVersion)
		}
		fmt.Fprintf(&b, "- 触发前提：%s\n", t.TriggerPrecondition)
		if t.POCSource != "" {
			fmt.Fprintf(&b, "- PoC 来源：%s\n", t.POCSource)
		}
	}
	if p := g.Task.Project; p != nil {
		fmt.Fprintf(&b, "- 项目：%s（%s / %s）\n", p.Name, p.Language, p.BuildSystem)
		fmt.Fprintf(&b, "- 启动方式：%s\n", p.RunHint)
		if p.HealthTarget != "" {
			fmt.Fprintf(&b, "- 健康目标：%s\n", p.HealthTarget)
		}
	}
	fmt.Fprintf(&b, "- 验收：kind=%s，在容器 %s 执行 `%s`，期望 %s\n",
		g.Acceptance.Kind, g.Acceptance.RunIn, oneLine(g.Acceptance.Cmd, 200),
		expectText(g.Acceptance.Expect))
	return b.String()
}

// buildPlanRationale 渲染「上一版计划是怎么想的」。
//
// 内容全部来自计划自身（design_notes / assumptions / open_questions / recon），
// 不掺任何推测——重规划要的是事实与意图，不是又一份猜测。
func buildPlanRationale(p *contracts.Plan) string {
	if p == nil {
		return "（没有可用的上一版说明）\n"
	}
	var b strings.Builder

	if len(p.DesignNotes) > 0 {
		b.WriteString("### 每个 stage 当初为什么这么切\n\n")
		for _, d := range p.DesignNotes {
			fmt.Fprintf(&b, "- `%s`：%s\n", d.Stage, d.Why)
		}
		b.WriteString("\n")
	}
	if len(p.Assumptions) > 0 {
		b.WriteString("### 上一版做过的假设（可能正是错的根源）\n\n")
		for _, a := range p.Assumptions {
			fmt.Fprintf(&b, "- 假设：%s\n  - 依据：%s\n  - 如果错了：%s\n",
				a.What, a.Why, a.IfWrong)
		}
		b.WriteString("\n")
	}
	if len(p.OpenQuestions) > 0 {
		b.WriteString("### 上一版遗留的疑问\n\n")
		for _, q := range p.OpenQuestions {
			fmt.Fprintf(&b, "- %s\n", q)
		}
		b.WriteString("\n")
	}
	if p.DecisionReason != "" {
		fmt.Fprintf(&b, "### 上一版的整体判断\n\n%s\n", p.DecisionReason)
	}
	if b.Len() == 0 {
		return "（上一版没有留下设计说明；请只依据失败事实与已建立的状态判断）\n"
	}
	return b.String()
}

// buildEstablishedContext 渲染「已通过的里程碑到底建立了什么」。
//
// 要有 goal + 关键探针，而不是只有 id —— 重规划需要知道哪些能力已经就位、
// 哪些路径/版本已经被验证过，才能避免设计出与现状冲突的新 stage。
func buildEstablishedContext(graph *contracts.StageGraph) string {
	if graph == nil {
		return "（没有可用的图状态）\n"
	}
	var b strings.Builder
	for _, n := range graph.Nodes() {
		if !n.State.Satisfied() {
			continue
		}
		fmt.Fprintf(&b, "### `%s`（容器 %s，%s）\n", n.Stage.ID, n.Stage.Container, n.State)
		fmt.Fprintf(&b, "- 目标：%s\n", n.Stage.Goal)
		if n.Stage.Hint != "" {
			fmt.Fprintf(&b, "- 当时的方向：%s\n", oneLine(n.Stage.Hint, 200))
		}
		if len(n.Stage.Check) > 0 {
			b.WriteString("- 已通过的探针（这些条件当前成立）：\n")
			for _, c := range n.Stage.Check {
				fmt.Fprintf(&b, "  - `%s` → %s\n", oneLine(c.Cmd, 140), expectText(c.Expect))
			}
		}
		if n.Snapshot != "" {
			fmt.Fprintf(&b, "- 回滚点：`%s`\n", n.Snapshot)
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "（还没有已通过的里程碑）\n"
	}
	return b.String()
}

// checkReplanScope 检查重规划是否守规矩。
//
// 最重要的两条：不许重做已通过的 stage；不许碰范围外的 stage。
// 这两条一旦破了，图状态机与构建配方都会失去意义。
func (e *ExecutePhase) checkReplanScope(newStages []contracts.Stage, graph *contracts.StageGraph,
	scope []string) error {

	scopeSet := map[string]bool{}
	for _, id := range scope {
		scopeSet[id] = true
	}
	newIDs := map[string]bool{}
	for _, s := range newStages {
		if strings.TrimSpace(s.ID) == "" {
			return fmt.Errorf("重规划产出的 stage 缺少 id")
		}
		if newIDs[s.ID] {
			return fmt.Errorf("重规划产出的 stage id 重复: %s", s.ID)
		}
		newIDs[s.ID] = true

		old, exists := graph.Node(s.ID)
		if exists && old.State.Satisfied() {
			return fmt.Errorf("重规划试图改动已通过的 milestone %q（不允许）", s.ID)
		}
		if !exists && !scopeSet[s.ID] {
			// 新增 stage 是允许的，但它的 id 不能撞上范围外的既有 stage。
			if n, ok := graph.Node(s.ID); ok && n != nil && !scopeSet[s.ID] {
				return fmt.Errorf("重规划产出的 id 与范围外的 milestone 冲突: %s", s.ID)
			}
		}
	}

	// 每条 after 必须能找到落点：已通过/范围外的既有 stage，或本次新增的。
	for _, s := range newStages {
		for _, dep := range s.After {
			if newIDs[dep] {
				continue
			}
			if _, ok := graph.Node(dep); ok {
				continue
			}
			return fmt.Errorf("stage %s 的 after 引用了不存在的 milestone %s", s.ID, dep)
		}
	}
	return nil
}

// affectedContainers 返回新 stage 涉及的容器（去重、排序）。
func affectedContainers(stages []contracts.Stage) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range stages {
		if s.Container == "" || seen[s.Container] {
			continue
		}
		seen[s.Container] = true
		out = append(out, s.Container)
	}
	sort.Strings(out)
	return out
}
