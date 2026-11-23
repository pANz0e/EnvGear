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
// 调度规则（与设计对齐）：
//   - 一个容器一个 worker 长会话，**同容器串行**；
//   - 跨容器并行，受 max_parallel_workers 约束；
//   - 只有前驱全部满足（Passed/Skipped）的节点才会被派发；
//   - stage 的成功判定只由内核实跑的探针决定，worker 的自评不算数。
type ExecutePhase struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
	logger   *slog.Logger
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
	if st.Topology == nil {
		return fmt.Errorf("拓扑未准备，无法执行")
	}

	graph, err := contracts.Materialize(&st.Plan.Guide)
	if err != nil {
		return fmt.Errorf("物化 stage 图失败: %w", err)
	}
	st.Graph = graph
	st.Log.Info("stage 图已物化", "order", strings.Join(graph.Order(), " → "),
		"targets", strings.Join(graph.Targets(), ", "))

	// 任务级墙钟预算：来自计划的 budget.max_wall_clock_sec。
	// 到了就停止派发，把未完成的里程碑留在报告里，而不是无限跑下去。
	if sec := st.Plan.Guide.Budget.MaxWallClockSec; sec > 0 {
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
		st.Log.Info("worker 已就绪", "target", target, "role", w.Spec().Role)
	}

	if err := e.dispatch(ctx, st, graph, workers); err != nil {
		return err
	}

	done, total := graph.Progress()
	if !graph.AllPassed() {
		return fmt.Errorf("有 %d/%d 个里程碑未能完成:\n%s", total-done, total, graph.Summary())
	}
	st.Log.Info("全部里程碑已满足", "count", total)
	return nil
}

// buildWorker 为某个执行目标装配一个长会话 worker。
func (e *ExecutePhase) buildWorker(st *RunState, target string) (*worker.Worker, error) {
	spec := worker.Spec{Container: target, Role: "worker"}
	for _, t := range st.Plan.Guide.Targets {
		if t.Name != target {
			continue
		}
		spec.Role = t.Role
		spec.WorkRoot = t.Workdir
	}
	// 挂给这个容器的物料 + 同网络的对端容器。
	for _, m := range st.Plan.Guide.Materials {
		for _, ex := range m.Expose {
			if ex.Target == target {
				spec.Mounts = append(spec.Mounts, ex)
			}
		}
	}
	for _, l := range st.Plan.Guide.Links {
		if l.From != target {
			continue
		}
		alias := l.Alias
		if alias == "" {
			alias = l.To
		}
		spec.PeerAliases = append(spec.PeerAliases, fmt.Sprintf("%s（:%d）", alias, l.Port))
	}

	rt := e.cfg.Tools.Runtime
	cmdOut := filepath.Join(st.OutDir, "stages", safeName(target))
	shell := worker.NewShellTool(st.Runner, st.ResolveTarget(target), cmdOut,
		time.Duration(rt.ShellTimeoutSec)*time.Second, rt.ShellSummaryBytes)
	reg := worker.AssembleRegistry(shell, st.OutDir)

	ag, err := agent.New(agent.Options{
		Name:           "worker/" + target,
		Client:         llmlog.Wrap(newLLMClient(e.cfg, e.resolved), st.LLMLog, "worker/"+target),
		Prompts:        e.prompts,
		Registry:       reg,
		MaxSteps:       e.cfg.Agent.MaxSteps,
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

// dispatch 是派发主循环：按容器分配执行位，跨容器并行。
func (e *ExecutePhase) dispatch(ctx context.Context, st *RunState, graph *contracts.StageGraph,
	workers map[string]*worker.Worker) error {

	rt := e.cfg.Tools.Runtime
	maxParallel := rt.MaxParallelWorkers
	if maxParallel <= 0 {
		maxParallel = 1
	}
	maxRounds := rt.StageMaxRounds
	if maxRounds <= 0 {
		maxRounds = 1
	}

	var (
		mu       sync.Mutex
		inflight = map[string]bool{}
		running  int
	)
	doneCh := make(chan struct{}, 64)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		mu.Lock()
		launched := 0
		for _, node := range graph.Ready() {
			if running >= maxParallel {
				break
			}
			target := node.Stage.Target
			if inflight[target] {
				continue // 同一容器上已有节点在跑：串行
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
				defer func() {
					mu.Lock()
					delete(inflight, node.Stage.Target)
					running--
					mu.Unlock()
					doneCh <- struct{}{}
				}()
				e.runStage(ctx, st, graph, w, node, maxRounds)
			}(node, w)
		}
		settled := graph.AllSettled()
		mu.Unlock()

		if settled && running == 0 {
			return nil
		}
		if launched == 0 {
			if running > 0 {
				<-doneCh
				continue
			}
			if !settled {
				st.Log.Error("调度停滞：没有可派发节点但任务未完成")
				return fmt.Errorf("调度停滞：剩余节点无法推进\n%s", graph.Summary())
			}
			return nil
		}
	}
}

// runStage 执行一个里程碑：前置检查 → worker 干活 → 内核跑探针 → 快照。
//
// 失败时**在同一个长会话里**重试（把探针实测失败原因附给 worker），最多 maxRounds 轮；
// 仍失败则阻塞该节点并把阻塞沿依赖链传播。
func (e *ExecutePhase) runStage(ctx context.Context, st *RunState, graph *contracts.StageGraph,
	w *worker.Worker, node *contracts.Node, maxRounds int) {

	id := node.Stage.ID
	target := node.Stage.Target
	evidenceDir := filepath.Join(st.OutDir, "evidence", id)
	// 单 stage 的重试轮次：计划里写明的优先，否则用运行侧默认值。
	if node.Stage.MaxRounds > 0 {
		maxRounds = node.Stage.MaxRounds
	}
	st.Log.Info("开始里程碑", "stage", id, "target", target, "goal", node.Stage.Goal,
		"max_rounds", maxRounds)

	// 1) 前置检查：全部满足就整段跳过（幂等）。
	if len(node.Stage.Precondition) > 0 {
		ok, _ := runProbeSet(ctx, st, target, node.Stage.Precondition,
			filepath.Join(evidenceDir, "precondition"), probeTimeout(st))
		if ok {
			st.Log.Info("前置检查已满足，跳过该里程碑", "stage", id)
			graph.MarkSkipped(id)
			return
		}
	}

	lastReport := ""
	var lastProbes []contracts.ProbeResult
	// 单 stage 命令条数预算，来自计划的 budget.max_cmds_per_stage。
	cmdBudget := st.Plan.Guide.Budget.MaxCmdsPerStage

	for attempt := 1; attempt <= maxRounds; attempt++ {
		if err := ctx.Err(); err != nil {
			return
		}
		w.BeginStage(cmdBudget)

		res, err := w.Run(ctx, worker.StageRequest{
			Stage:       node.Stage,
			Attempt:     attempt,
			MaxAttempts: maxRounds,
			LastReport:  lastReport,
			LastProbes:  lastProbes,
			RunHint:     st.Plan.Guide.Task.Inputs.RunHint,
		})
		if err != nil {
			lastReport = "worker 调用失败: " + err.Error()
			st.Log.Warn("worker 调用失败", "stage", id, "attempt", attempt, "err", err)
			if attempt == maxRounds {
				e.failStage(st, graph, id, lastReport, nil)
			}
			continue
		}
		st.Log.Info("worker 完成本轮",
			"stage", id, "attempt", attempt,
			"steps", res.Run.Steps, "session_msgs", w.HistoryLength(),
			"tools", len(res.Run.ToolRecords))
		e.saveWorkerArtifacts(st, target, id, res)

		passed, probes := runProbeSet(ctx, st, target, node.Stage.Probe,
			filepath.Join(evidenceDir, fmt.Sprintf("attempt-%02d", attempt)), probeTimeout(st))
		if passed {
			tag := e.snapshot(ctx, st, target, id)
			graph.MarkPassed(id, tag, probes)
			st.Log.Info("里程碑通过", "stage", id, "attempt", attempt, "snapshot", tag)
			return
		}

		lastProbes = probes
		lastReport = worker.ProbesText(probes)
		st.Log.Warn("里程碑探针未通过", "stage", id, "attempt", attempt, "reason", oneLine(lastReport, 160))
		if attempt == maxRounds {
			e.failStage(st, graph, id, lastReport, probes)
			return
		}
	}
}

// failStage 记录失败并阻塞下游。
func (e *ExecutePhase) failStage(st *RunState, graph *contracts.StageGraph, id, report string,
	probes []contracts.ProbeResult) {
	graph.MarkFailed(id, report, probes)
	blocked := graph.Block(id)
	st.Log.Error("里程碑失败，已阻塞下游", "stage", id, "blocked", blocked)
}

// saveWorkerArtifacts 把 worker 的会话与工具调用落盘。
//
// 三个产物：
//   - transcript.json  该容器 worker 的完整长会话（含之前所有 stage）
//   - tool_calls.jsonl 逐次工具调用（追加写，带 stage 归属）
//   - <stage>.md       本轮 worker 的自评
//
// 没有这些，出问题时就只能看内核日志，无法还原 worker 当时看到了什么。
func (e *ExecutePhase) saveWorkerArtifacts(st *RunState, target, stageID string, res *worker.StageResult) {
	if res == nil || res.Run == nil {
		return
	}
	dir := filepath.Join(st.OutDir, "workers", safeName(target))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		st.Log.Warn("创建 worker 产物目录失败", "err", err)
		return
	}
	if raw, err := json.MarshalIndent(res.Run.Messages, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "transcript.json"), raw, 0o644)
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

// snapshot 在 stage 成功后拍一个快照，作为回滚点。
//
// 是否拍快照：计划里的 cleanup.snapshot_after_stage 显式写了就听计划的，
// 没写则听运行侧配置 tools.runtime.snapshot_after_stage。
// 快照失败不影响推进：它是「锦上添花」的能力，不该让已经通过的里程碑变失败。
func (e *ExecutePhase) snapshot(ctx context.Context, st *RunState, target, stageID string) string {
	enabled := e.cfg.Tools.Runtime.SnapshotEnabled()
	if st.Plan != nil && st.Plan.Guide.Cleanup.SnapshotAfterStage != nil {
		enabled = *st.Plan.Guide.Cleanup.SnapshotAfterStage
	}
	if !enabled || target == exec.ControlTarget || st.Control == nil {
		return ""
	}
	tag := containerSnapshotTag(st, stageID)
	if err := st.Control.Snapshot(ctx, st.ResolveTarget(target), tag); err != nil {
		st.Log.Warn("快照失败（不影响推进）", "stage", stageID, "err", err)
		return ""
	}
	return tag
}

// containerSnapshotTag 生成快照镜像标签。
func containerSnapshotTag(st *RunState, stageID string) string {
	project := "envgear"
	if st != nil && st.Task != nil && st.Task.ID != "" {
		project = projectName(st.Task.ID)
	}
	return container.SnapshotTag(project, stageID)
}

// safeName 把容器名清洗成可用作目录名的字符串。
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

func oneLine(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " | ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
