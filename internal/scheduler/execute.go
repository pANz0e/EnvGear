package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"envgear/internal/agent"
	"envgear/internal/config"
	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/exec"
	"envgear/internal/llmlog"
	"envgear/internal/prompts"
	"envgear/internal/worker"
)

// ExecutePhase 是执行阶段：把物化后的 stage 图跑到全部满足。
//
// 调度规则：
//   - 一个容器一个 worker 长会话，**同容器串行**；
//   - 跨容器并行，受 max_parallel_workers 约束；
//   - 只有前置 stage 全部满足（passed/skipped）的节点才会被派发；
//   - stage 的成功判定只由内核实跑的探针决定，worker 的自评不算数；
//   - 重试前若开启 rollback_on_retry，先回滚到最近成功快照；
//   - 第 2 轮起换**冷重启**的 worker（只带机械事实摘要，不带旧对话）；
//   - 同一失败签名连续出现 3 次就停止盲试，直接进入重规划；
//   - 重试耗尽后做**局部重规划**（失败 stage + 下游子图），受 max_replans 约束。
type ExecutePhase struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
	logger   *slog.Logger
	// maxWallClock 非 0 时覆盖计划里的任务墙钟（秒）。
	// 用于「计划低估了安装耗时」这类情况，避免长任务被预算直接掐死。
	maxWallClock int
	// retryFailed 为 true 时，执行前把 failed/blocked 节点放回待办。
	// 调度器显式要求「再试一次」时使用；普通续跑不会自动复活失败子图。
	retryFailed bool
}

// Name 返回阶段名。
func (e *ExecutePhase) Name() string { return "execute" }

// Run 执行全部里程碑。
func (e *ExecutePhase) Run(ctx context.Context, st *RunState) error {
	if st.Plan == nil {
		return fmt.Errorf("没有计划，无法执行")
	}
	if st.Plan.Decision == "need_info" {
		st.Log.Warn("计划要求补充信息，跳过执行阶段")
		return nil
	}
	graph, err := contracts.Materialize(&st.Plan.Guide)
	if err != nil {
		return fmt.Errorf("物化 stage 图失败: %w", err)
	}
	if st.Graph != nil && st.Graph.MatchesGuide(&st.Plan.Guide) {
		// 同一份计划的重跑：复用已有的图，已通过的节点不会被重新执行。
		graph = st.Graph
		if e.retryFailed {
			if reset := graph.RequeueFailed(); len(reset) > 0 {
				st.Log.Info("按调度器要求重试失败检查点", "stages", strings.Join(reset, ", "))
			}
		}
	}
	st.Graph = graph

	// 官方资产模式：环境已经由 `docker compose up` 拉起来了，没有需要 worker 搭的东西。
	// 直接跳过整个执行阶段，把判定权交给验证器（这也是官方文档认可的做法：
	// 部署方案就是官方文件本身，我们不该再自己搭一遍）。
	if st.Plan.Guide.Deploy.IsOfficial() {
		for _, n := range graph.Nodes() {
			graph.MarkSkipped(n.Stage.ID)
		}
		st.Log.Info("官方部署模式：跳过执行阶段（不派发 worker）",
			"compose", st.Plan.Guide.Deploy.ComposeFile,
			"services", len(st.Plan.Guide.Deploy.Services))
		return nil
	}

	if st.Topology == nil {
		return fmt.Errorf("拓扑未准备，无法执行")
	}

	st.Log.Info("stage 图已物化", "order", strings.Join(graph.Order(), " → "),
		"targets", strings.Join(graph.Targets(), ", "))

	sec := st.Plan.Guide.Budget.MaxWallClockSec
	if e.maxWallClock > 0 {
		sec = e.maxWallClock
		st.Log.Info("墙钟预算被命令行覆盖", "sec", sec)
	}
	if sec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(sec)*time.Second)
		defer cancel()
		st.Log.Info("任务墙钟预算", "sec", sec)
	}

	workers := make(map[string]*worker.Worker, len(graph.Targets()))
	for _, target := range graph.Targets() {
		w, err := e.buildWorker(st, target)
		if err != nil {
			return err
		}
		workers[target] = w
		st.Log.Info("worker 已就绪", "target", target, "role", w.Spec().Role, "log", w.Spec().LogRoot)
	}

	runErr := e.dispatch(ctx, st, graph, workers)

	if err := st.Recipe.Flush(); err != nil {
		st.Log.Warn("写构建配方失败", "err", err)
	}
	if runErr != nil {
		return runErr
	}

	done, total := graph.Progress()
	if !graph.AllPassed() {
		return fmt.Errorf("有 %d/%d 个里程碑未能完成:\n%s", total-done, total, graph.Summary())
	}
	st.Log.Info("全部里程碑已满足", "count", total, "replans", st.Replans)
	return nil
}

// buildWorker 为某个执行目标装配一个长会话 worker。
func (e *ExecutePhase) buildWorker(st *RunState, target string) (*worker.Worker, error) {
	g := &st.Plan.Guide
	spec := worker.Spec{
		Container: target,
		Role:      "worker",
		LogRoot:   pathJoin("workers", safeName(target)),
	}
	for _, c := range g.Containers {
		if c.Name == target {
			spec.Role = c.Role
			spec.WorkRoot = c.Workdir
		}
	}
	for _, m := range g.Mounts {
		if m.Container == target {
			spec.Mounts = append(spec.Mounts, m)
		}
	}
	for _, l := range g.Network.Links {
		if l.From != target {
			continue
		}
		alias := l.Alias
		if alias == "" {
			alias = l.To
		}
		spec.PeerAliases = append(spec.PeerAliases, fmt.Sprintf("%s（:%d）", alias, l.Port))
	}
	spec.PlanFacts = planFactsForContainer(st.Plan, target)

	rt := e.cfg.Tools.Runtime
	logRoot := filepath.Join(st.OutDir, "workers", safeName(target))
	shell := worker.NewShellTool(st.Runner, st.ResolveTarget(target),
		filepath.Join(logRoot, "cmds"), st.OutDir,
		time.Duration(rt.ShellTimeoutSec)*time.Second, rt.ShellSummaryBytes)
	shell.SetLogPolicy(e.cfg.Logging.WorkerCmdLogsValue(), e.cfg.Logging.MaxCmdBytesValue())
	reg := worker.AssembleRegistry(shell, st.OutDir)

	ag, err := agent.New(agent.Options{
		Name:           "worker/" + target,
		Client:         llmlog.Wrap(newLLMClient(e.cfg, e.resolved), st.LLMLog, "worker/"+target),
		Prompts:        e.prompts,
		Registry:       reg,
		MaxSteps:       workerMaxSteps(e.cfg.Agent.MaxSteps),
		MaxContextChar: e.cfg.ContextCharsFor(e.resolved.Provider),
		KeepRecent:     e.cfg.Agent.KeepRecentMsgs,
		MaxRetries:     e.cfg.Agent.RetriesValue(),
		ToolTimeout:    time.Duration(rt.ShellTimeoutSec) * time.Second,
		ToolMaxChars:   e.cfg.Agent.ToolOutputMaxChar,
		ParallelTools:  e.cfg.Agent.ParallelEnabled(),
		Temperature:    floatPtr(e.cfg.Agent.TemperatureValue()),
		MaxWallClock:   time.Duration(e.cfg.Agent.MaxWallClockS) * time.Second,
		Logger:         st.Log,
	})
	if err != nil {
		return nil, fmt.Errorf("创建 worker(%s) 失败: %w", target, err)
	}
	return worker.New(spec, ag, shell), nil
}

// dispatch 是派发主循环：按容器分配执行位，跨容器并行，并在需要时插入重规划。
func (e *ExecutePhase) dispatch(ctx context.Context, st *RunState, graph *contracts.StageGraph,
	workers map[string]*worker.Worker) error {

	rt := e.cfg.Tools.Runtime
	maxParallel := rt.MaxParallelWorkers
	if maxParallel <= 0 {
		maxParallel = 1
	}

	var (
		mu       sync.Mutex
		inflight = map[string]bool{}
		running  int
	)
	replanCh := make(chan replanRequest, 16)
	doneCh := make(chan struct{}, 64)

	var pending []replanRequest
	paused := false

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		// 重规划只在「没有节点在跑」时执行：它会替换图定义，必须独占。
		if paused && running == 0 {
			if len(pending) == 0 {
				paused = false
				continue
			}
			req := pending[0]
			pending = pending[1:]
			if err := e.applyReplan(ctx, st, graph, workers, req); err != nil {
				st.Log.Error("重规划失败", "stage", req.node.Stage.ID, "err", err)
				e.failStage(st, graph, req.node.Stage.ID, "重规划失败: "+err.Error(), req.facts.ProbeFailure)
			}
			continue
		}

		launched := 0
		if !paused {
			mu.Lock()
			for _, node := range graph.Ready() {
				if running >= maxParallel {
					break
				}
				target := node.Stage.Container
				if inflight[target] {
					continue
				}
				if err := graph.MarkRunning(node.Stage.ID); err != nil {
					st.Log.Warn("节点当前不可派发", "stage", node.Stage.ID, "err", err)
					continue
				}
				inflight[target] = true
				running++
				launched++

				w, ok := workers[target]
				if !ok {
					st.Log.Error("没有为执行目标创建 worker", "target", target)
					graph.MarkFailed(node.Stage.ID, "没有为该执行目标创建 worker", nil)
					blocked := graph.Block(node.Stage.ID)
					st.Log.Warn("已阻塞下游节点", "blocked", blocked)
					inflight[target] = false
					running--
					continue
				}

				go func(node *contracts.Node, w *worker.Worker) {
					final, replan := e.runStage(ctx, st, graph, w, node)
					mu.Lock()
					delete(inflight, node.Stage.Container)
					running--
					if final != nil && final != w {
						workers[node.Stage.Container] = final
					}
					mu.Unlock()
					if replan != nil {
						replanCh <- *replan
					}
					doneCh <- struct{}{}
				}(node, w)
			}
			mu.Unlock()
		}

		if launched > 0 {
			continue
		}

		mu.Lock()
		settled := graph.AllSettled()
		mu.Unlock()

		if running > 0 {
			select {
			case r := <-replanCh:
				paused = true
				pending = append(pending, r)
			case <-doneCh:
			}
			continue
		}

		// 没有在跑的、也没有可派发的。
		select {
		case r := <-replanCh:
			paused = true
			pending = append(pending, r)
			continue
		default:
		}
		if len(pending) > 0 {
			continue
		}
		if settled {
			return nil
		}
		st.Log.Error("调度停滞：没有可派发节点但任务未完成")
		return fmt.Errorf("调度停滞：剩余节点无法推进\n%s", graph.Summary())
	}
}

// stageRounds 决定一个 stage 允许的重试轮次：计划里写明优先，否则用运行侧默认。
func (e *ExecutePhase) stageRounds(s *contracts.Stage) int {
	rounds := s.Retries
	if rounds <= 0 {
		rounds = e.cfg.Tools.Runtime.StageMaxRounds
	}
	if rounds <= 0 {
		rounds = 1
	}
	// 单 stage 最多 2 轮：第 2 轮带冷重启 + 失败事实；再失败就交给重规划，
	// 不要在同一环境上盲试 3~4 轮（真实任务里这是最大的长尾来源之一）。
	if rounds > 2 {
		rounds = 2
	}
	return rounds
}

// workerMaxSteps 给 worker 一个独立步数上限，避免它在单个 stage 里烧掉 120 步。
func workerMaxSteps(configured int) int {
	if configured <= 0 || configured > 60 {
		return 60
	}
	return configured
}

// maxSameSignature 是「同一失败签名连续出现几次就停止盲试」的阈值。
const maxSameSignature = 2

// runStage 执行一个里程碑。
//
// 返回本次用到的 worker（可能因为冷重启而换掉）以及一个重规划请求（nil 表示已落定）。
func (e *ExecutePhase) runStage(ctx context.Context, st *RunState, graph *contracts.StageGraph,
	w *worker.Worker, node *contracts.Node) (*worker.Worker, *replanRequest) {

	id := node.Stage.ID
	target := node.Stage.Container
	maxRounds := e.stageRounds(node.Stage)
	st.Log.Info("开始里程碑", "stage", id, "target", target, "goal", node.Stage.Goal,
		"max_rounds", maxRounds)

	// 1) 前置检查：全部满足就整段跳过（幂等）。
	if len(node.Stage.PreCheck) > 0 {
		ok, _ := runProbeSet(ctx, st, target, node.Stage.PreCheck,
			filepath.Join(st.OutDir, "evidence", id, "pre_check"), probeTimeout(st))
		if ok {
			st.Log.Info("前置检查已满足，跳过该里程碑", "stage", id)
			graph.MarkSkipped(id)
			SaveRunState(st, "execute")
			return w, nil
		}
	}

	runHint := ""
	if p := st.Plan.Guide.Task.Project; p != nil {
		runHint = p.RunHint
	}
	cmdBudget := st.Plan.Guide.Budget.MaxCmdsPerStage
	// 计划里的命令预算常常写得过紧（示例值是 40），worker 做到一半就被迫收尾，
	// 反而把验证留给了下一轮。这里给一个下限，与 worker 的步数上限对齐；
	// 计划显式写更小值也不再采纳。
	if cmdBudget > 0 && cmdBudget < 60 {
		cmdBudget = 60
	}

	cur := w
	var (
		lastProbes  []contracts.ProbeResult
		lastRecords []agent.ToolRecord
		lastAnswer  string
		rolledTo    string
		lastSig     string
		sigRepeats  int
		lastAttempt int
	)

	for attempt := 1; attempt <= maxRounds; attempt++ {
		if err := ctx.Err(); err != nil {
			return cur, nil
		}

		req := worker.StageRequest{
			Stage:       node.Stage,
			Attempt:     attempt,
			MaxAttempts: maxRounds,
			RunHint:     runHint,
			PriorWork:   st.priorWorkFor(target, id),
		}

		// 第 2 轮起：回滚 → 收集事实 → 换冷重启的 worker。
		lastAttempt = attempt
		if attempt > 1 {
			rolledTo = e.rollbackBeforeRetry(ctx, st, graph, target)
			facts := e.buildFacts(ctx, st, node, attempt-1, rolledTo, lastRecords, lastProbes, lastAnswer)
			req.RolledBackTo = rolledTo
			req.Facts = facts.RenderForWorker()
			req.LastReport = worker.ProbesText(lastProbes)

			cold, err := e.buildWorker(st, target)
			if err != nil {
				st.Log.Warn("冷重启 worker 失败，继续用旧会话", "err", err)
			} else {
				cur = cold
				st.Log.Info("worker 已冷重启（第 2 轮起不带旧对话）",
					"stage", id, "attempt", attempt, "rolled_back_to", orDash(rolledTo))
			}
		}

		cur.BeginStage(cmdBudget)
		res, err := cur.Run(ctx, req)
		if err != nil {
			lastAnswer = "worker 调用失败: " + err.Error()
			st.Log.Warn("worker 调用失败", "stage", id, "attempt", attempt, "err", err)
			continue
		}
		lastRecords = res.Run.ToolRecords
		lastAnswer = res.Answer
		st.Log.Info("worker 完成本轮",
			"stage", id, "attempt", attempt,
			"steps", res.Run.Steps, "session_msgs", cur.HistoryLength(),
			"tools", len(res.Run.ToolRecords))
		e.saveWorkerArtifacts(st, target, id, res)

		passed, probes := runProbeSet(ctx, st, target, node.Stage.Check,
			filepath.Join(st.OutDir, "evidence", id, fmt.Sprintf("attempt-%02d", attempt)), probeTimeout(st))
		if passed {
			tag := e.snapshot(ctx, st, target, id)
			graph.MarkPassed(id, tag, probes)
			SaveRunState(st, "execute")
			st.recordRecipe(target, node.Stage, attempt, res.Run.ToolRecords)
			st.Log.Info("里程碑通过", "stage", id, "attempt", attempt, "snapshot", tag)
			return cur, nil
		}

		lastProbes = probes

		// 失败签名：只用来检测「原地打转」，不用来区分根因。
		sig := FailureSignature(id, probes)
		if sig != "" && sig == lastSig {
			sigRepeats++
		} else {
			lastSig, sigRepeats = sig, 1
		}
		st.Log.Warn("里程碑探针未通过", "stage", id, "attempt", attempt,
			"signature", sig, "same_signature", sigRepeats,
			"reason", oneLine(worker.ProbesText(probes), 160))

		if sigRepeats >= maxSameSignature && attempt < maxRounds {
			st.Log.Warn("同一失败签名连续出现，停止无效重试，转入重规划",
				"stage", id, "signature", sig, "times", sigRepeats)
			break
		}
	}

	// 重试耗尽（或有进展但轮次用尽）→ 请求局部重规划。
	facts := e.buildFacts(ctx, st, node, lastAttempt, rolledTo, lastRecords, lastProbes, lastAnswer)
	return cur, &replanRequest{node: node, facts: facts, records: lastRecords}
}

// buildFacts 组装一次失败尝试的事实包，并落盘。
func (e *ExecutePhase) buildFacts(ctx context.Context, st *RunState, node *contracts.Node,
	attempt int, rolledTo string, records []agent.ToolRecord,
	probes []contracts.ProbeResult, note string) *AttemptFact {

	// 回滚之后「当前状态」与失败时的探针结果不同，必须重新实测。
	var current []contracts.ProbeResult
	if rolledTo != "" && len(node.Stage.Check) > 0 {
		_, current = runProbeSet(ctx, st, node.Stage.Container, node.Stage.Check,
			filepath.Join(st.OutDir, "evidence", node.Stage.ID, "post-rollback"), probeTimeout(st))
	}

	facts := CollectFacts(node.Stage, node.Stage.Container, attempt, rolledTo, records,
		probes, current, note)
	if path, err := facts.Save(filepath.Join(st.OutDir, "facts")); err == nil {
		st.Log.Info("失败事实已落盘", "path", path,
			"failed_cmds", len(facts.Failed), "succeeded_cmds", len(facts.Succeeded))
	}
	return facts
}

// rollbackBeforeRetry 在重试前把容器回滚到最近一次成功快照。
//
// 回滚是**调度器（内核）的决定**，不是 worker 的：worker 既不知道快照标签，
// 也不该自己决定「退回到哪一步」。
func (e *ExecutePhase) rollbackBeforeRetry(ctx context.Context, st *RunState,
	graph *contracts.StageGraph, target string) string {

	if !e.cfg.Tools.Runtime.RollbackEnabled() {
		return ""
	}
	if st.Control == nil || st.Topology == nil || target == exec.ControlTarget {
		return ""
	}
	tag := graph.LatestSnapshotIn(target)
	if tag == "" {
		st.Log.Info("还没有可用快照，本次重试在当前环境上继续", "target", target)
		return ""
	}

	if !e.rollbackTo(ctx, st, target, tag) {
		return ""
	}

	// 作废未通过 stage 的配方记录。
	keep := map[string]bool{}
	for _, n := range graph.Nodes() {
		if n.State.Satisfied() {
			keep[n.Stage.ID] = true
		}
	}
	if dropped := st.Recipe.Retain(target, keep); dropped > 0 {
		st.Log.Info("回滚后作废配方记录", "target", target, "dropped", dropped)
	}
	return tag
}

// rollbackTo 把容器回滚到指定快照，并保证回滚之后容器是「在跑」的。
//
// 这是回滚的**唯一入口**：手动重试与局部重规划都走它，避免两处各写一套
// 「回滚 + 等待 + 兜底」然后逐渐分叉。
//
// 关键兜底：回滚失败（快照镜像不在、容器没起来）时用**基础拓扑**把容器重建回来。
// 否则后续所有探针都会报 No such container，整条链以最没有信息量的方式挂掉
// ——medusa 那轮就是这么死的。
func (e *ExecutePhase) rollbackTo(ctx context.Context, st *RunState, target, tag string) bool {
	if st.Control == nil || st.Topology == nil || target == exec.ControlTarget {
		return false
	}

	st.Log.Info("回滚容器到快照", "target", target, "snapshot", tag)
	if err := st.Control.Rollback(ctx, *st.Topology, target, tag); err == nil {
		if e.waitRunning(ctx, st, target) {
			return true
		}
		st.Log.Warn("回滚后容器未在预期时间内运行", "target", target)
	} else {
		st.Log.Warn("回滚失败", "target", target, "err", err)
	}

	// 兜底：容器还在就继续用（不额外破坏现场）；不在就用基础拓扑重建。
	running, rerr := st.Control.Running(ctx, st.ResolveTarget(target))
	if rerr == nil && running {
		st.Log.Warn("容器仍在运行，在当前环境上继续", "target", target)
		return false
	}
	st.Log.Warn("容器已不在，用基础拓扑重建（会丢失容器内累积的改动）", "target", target)
	if perr := st.Control.Prepare(ctx, *st.Topology); perr != nil {
		st.Log.Error("重建容器失败，后续探针会失败", "target", target, "err", perr)
		return false
	}
	// 重建出来的是**裸镜像**，物料必须重新复制进去——否则后续探针都会因为
	// 「物料不见了」而失败，看起来像是业务问题，实际上是重建漏了这一步。
	if merr := installMaterials(ctx, st, st.Control); merr != nil {
		st.Log.Error("重建后复制物料失败", "target", target, "err", merr)
		return false
	}
	return e.waitRunning(ctx, st, target)
}

// failStage 记录失败并阻塞下游。
func (e *ExecutePhase) failStage(st *RunState, graph *contracts.StageGraph, id, report string,
	probes []contracts.ProbeResult) {
	graph.MarkFailed(id, report, probes)
	SaveRunState(st, "execute")
	blocked := graph.Block(id)
	st.Log.Error("里程碑失败，已阻塞下游", "stage", id, "blocked", blocked)
}

// snapshot 在 stage 成功后拍一个快照，作为回滚点。
//
// 每产生一个新快照就做一次「滚动保留」：超出 snapshot_keep 的最旧快照会被删除。
// 默认 keep=1，因此第二个快照产生时第一个就被清理——长任务不会积累几十个镜像。
func (e *ExecutePhase) snapshot(ctx context.Context, st *RunState, target, stageID string) string {
	if !e.cfg.Tools.Runtime.SnapshotEnabled() {
		return ""
	}
	if target == exec.ControlTarget || st.Control == nil {
		return ""
	}
	tag := containerSnapshotTag(st, target, stageID)
	if err := st.Control.Snapshot(ctx, st.ResolveTarget(target), tag); err != nil {
		st.Log.Warn("快照失败（不影响推进）", "stage", stageID, "err", err)
		return ""
	}
	e.pruneSnapshots(ctx, st, target)
	return tag
}

// pruneSnapshots 删除超出保留数量的旧快照。
func (e *ExecutePhase) pruneSnapshots(ctx context.Context, st *RunState, target string) {
	if st.Graph == nil || st.Control == nil {
		return
	}
	keep := e.cfg.Tools.Runtime.SnapshotKeepValue()
	old := st.Graph.PruneSnapshots(target, keep)
	if len(old) == 0 {
		return
	}
	if failed := st.Control.RemoveImages(ctx, old); len(failed) > 0 {
		st.Log.Warn("清理旧快照失败", "target", target, "images", failed)
		return
	}
	st.Log.Info("已清理旧快照（滚动保留）", "target", target, "keep", keep, "removed", len(old))
}

// CleanupSnapshots 删除全部回滚快照（任务成功后调用）。
func (e *ExecutePhase) CleanupSnapshots(ctx context.Context, st *RunState) {
	if st == nil || st.Control == nil || st.Graph == nil {
		return
	}
	tags := st.Graph.ClearSnapshots()
	if len(tags) == 0 {
		return
	}
	if failed := st.Control.RemoveImages(ctx, tags); len(failed) > 0 {
		st.Log.Warn("删除快照镜像失败", "images", failed)
		return
	}
	st.Log.Info("已删除全部回滚快照", "count", len(tags))
}

// containerSnapshotTag 生成快照镜像标签。
func containerSnapshotTag(st *RunState, containerName, stageID string) string {
	project := "envgear"
	if st != nil && st.Task != nil && st.Task.ID != "" {
		project = projectName(st.Task.ID)
	}
	return container.SnapshotTag(project, containerName, stageID)
}

// saveWorkerArtifacts 把 worker 的会话与工具调用落盘（与 planner 的产物分开放）。
func (e *ExecutePhase) saveWorkerArtifacts(st *RunState, target, stageID string, res *worker.StageResult) {
	if res == nil || res.Run == nil {
		return
	}
	dir := filepath.Join(st.OutDir, "workers", safeName(target))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		st.Log.Warn("创建 worker 产物目录失败", "err", err)
		return
	}
	if st.keepWorkerTranscripts() {
		if raw, err := json.MarshalIndent(res.Run.Messages, "", "  "); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "transcript.json"), raw, 0o644)
		}
	}
	if len(res.Run.ToolRecords) > 0 {
		if f, err := os.OpenFile(filepath.Join(dir, "tool_calls.jsonl"),
			os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			for _, r := range res.Run.ToolRecords {
				line, merr := json.Marshal(map[string]any{
					"stage":    stageID,
					"step":     r.Step,
					"tool":     r.Name,
					"args":     r.Args,
					"error":    r.Error,
					"output":   r.Output,
					"duration": r.Duration.String(),
					"meta":     r.Meta,
				})
				if merr == nil {
					f.Write(append(line, '\n'))
				}
			}
			f.Close()
		}
	}
	if res.Answer != "" {
		_ = os.WriteFile(filepath.Join(dir, "stage-"+safeName(stageID)+".md"),
			[]byte(res.Answer+"\n"), 0o644)
	}
}

// planFactsForContainer 渲染 planner 已经确认的容器级事实。
//
// 这段会随每次 stage 派发传给 worker，目的不是限制它，而是**减少重复探索**：
// planner 已经读过镜像、跑过 PoC、确认过根因，worker 不该再从零做一遍。
func planFactsForContainer(plan *contracts.Plan, container string) string {
	if plan == nil {
		return ""
	}
	g := &plan.Guide
	var b strings.Builder
	fmt.Fprintf(&b, "- 任务类型：%s\n", g.Task.Kind)
	if g.Task.Summary != "" {
		fmt.Fprintf(&b, "- 目标：%s\n", oneLine(g.Task.Summary, 500))
	}
	if g.Task.CVE != nil {
		fmt.Fprintf(&b, "- 漏洞：%s（%s %s）\n", g.Task.CVE.ID, g.Task.CVE.Component, g.Task.CVE.VulnerableVersion)
		if g.Task.CVE.TriggerPrecondition != "" {
			fmt.Fprintf(&b, "- 触发前提：%s\n", oneLine(g.Task.CVE.TriggerPrecondition, 500))
		}
	}
	if len(g.Task.FrozenPaths) > 0 {
		fmt.Fprintf(&b, "- 冻结路径（不能修改）：%s\n", strings.Join(g.Task.FrozenPaths, "、"))
	}
	for _, c := range g.Containers {
		if c.Name != container {
			continue
		}
		fmt.Fprintf(&b, "- 本容器：%s（镜像 %s，工作目录 %s）\n", c.Name, c.Image, c.Workdir)
	}
	for _, m := range g.Mounts {
		if m.Container != container {
			continue
		}
		ext := ""
		if m.External {
			ext = "，外部提供（镜像里不包含它）"
		}
		fmt.Fprintf(&b, "- 物料：%s → %s%s\n", m.Name, m.To, ext)
	}
	if plan.DecisionReason != "" {
		fmt.Fprintf(&b, "- 规划器诊断：%s\n", oneLine(plan.DecisionReason, 900))
	}
	if len(plan.Assumptions) > 0 {
		b.WriteString("- 关键假设：\n")
		for i, a := range plan.Assumptions {
			if i >= 6 {
				break
			}
			fmt.Fprintf(&b, "  - %s（依据：%s）\n", oneLine(a.What, 300), oneLine(a.Why, 300))
		}
	}
	return strings.TrimSpace(b.String())
}

// priorWorkFor 渲染本容器此前成功执行过的命令与检查点结论。
//
// 长会话 worker 本来记得这些；但冷重启（第 2 轮起）只有失败事实，没有成功历史。
// 把成功历史带上，可以避免它重新装依赖、重新改配置。
func (st *RunState) priorWorkFor(container, currentStage string) string {
	if st == nil || st.Recipe == nil {
		return ""
	}
	var cmds []string
	for _, e := range st.Recipe.Entries() {
		if e.Container != container || e.Stage == currentStage {
			continue
		}
		line := fmt.Sprintf("- [%s/%s] `%s`", e.Stage, e.Phase, oneLine(e.Command, 280))
		if e.Purpose != "" {
			line += "（" + oneLine(e.Purpose, 120) + "）"
		}
		cmds = append(cmds, line)
	}
	if len(cmds) > 40 {
		cmds = cmds[len(cmds)-40:]
	}
	var b strings.Builder
	if len(cmds) > 0 {
		b.WriteString("已成功执行：\n")
		b.WriteString(strings.Join(cmds, "\n"))
		b.WriteString("\n")
	}
	// 之前检查点留下的结论（最多 3 个）。
	var notes []string
	if st.Plan != nil {
		dir := filepath.Join(st.OutDir, "workers", safeName(container))
		for _, s := range st.Plan.Guide.Stages {
			if s.Container != container || s.ID == currentStage {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, "stage-"+safeName(s.ID)+".md"))
			if err != nil {
				continue
			}
			notes = append(notes, fmt.Sprintf("### %s\n%s", s.ID, oneLine(string(raw), 800)))
		}
	}
	if len(notes) > 3 {
		notes = notes[len(notes)-3:]
	}
	if len(notes) > 0 {
		b.WriteString("\n之前检查点的结论：\n")
		b.WriteString(strings.Join(notes, "\n\n"))
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// safeName 把名字清洗成可用作目录名的字符串。
func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

// pathJoin 用 / 拼接相对路径（用于写进提示词的逻辑路径）。
func pathJoin(parts ...string) string {
	return strings.Join(parts, "/")
}

func oneLine(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " | ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func orDash(s string) string {
	if s == "" {
		return "（无）"
	}
	return s
}
