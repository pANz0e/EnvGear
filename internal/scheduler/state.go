package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"envgear/internal/config"
	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/exec"
)

// 任务级状态落盘与恢复。
//
// 为什么需要它：一条任务可能跑几个小时的 worker，中途 Ctrl+C、崩溃、机器休眠都很常见。
// 之前的状态只活在内存里，一旦中断就只能从头再来（重新规划 + 重新搭环境）。
//
// 落盘的东西刻意很小：只有「哪个里程碑是什么状态、快照 tag 是什么、容器叫什么」。
// 计划在 plan.json、构建配方在 recipe.jsonl、worker 会话在 workers/，
// 这些本来就已经在磁盘上了；缺的只是「走到哪儿了」，state.json 补的就是这一块。
//
// 设计原则：**每次状态变化就写一次**。宁可多写几十次小文件，也不要让一次硬杀丢掉整段进度。

// stateFileName 是任务状态文件名。
const stateFileName = "state.json"

// runStateFile 是 state.json 的结构。
type runStateFile struct {
	Version   int              `json:"version"`
	TaskID    string           `json:"task_id"`
	Phase     string           `json:"phase"` // 最后完成的阶段（或正在进入的阶段）
	UpdatedAt string           `json:"updated_at"`
	Stages    []stageStateFile `json:"stages"`
	Replans   int              `json:"replans"`
	// HostPorts 是容器内端口 → 宿主端口，续跑后渲染使用说明要用。
	HostPorts map[string]map[int]int `json:"host_ports,omitempty"`
	Note      string                 `json:"note,omitempty"`
}

// stageStateFile 是一个里程碑的最终状态。
type stageStateFile struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Snapshot string `json:"snapshot,omitempty"`
}

// SaveRunState 把当前进度写到 <out>/state.json。
//
// phase 传当前所在（或刚刚完成）的阶段名。写失败只记日志、不打断任务——
// 状态文件是"锦上添花"，不能因为它让主流程失败。
func SaveRunState(st *RunState, phase string) {
	if st == nil || st.OutDir == "" || st.Plan == nil {
		return
	}
	file := &runStateFile{
		Version:   1,
		TaskID:    st.Task.ID,
		Phase:     phase,
		UpdatedAt: time.Now().Format(time.RFC3339),
		Replans:   st.Replans,
		HostPorts: st.HostPorts,
	}
	if st.Graph != nil {
		for _, n := range st.Graph.Nodes() {
			file.Stages = append(file.Stages, stageStateFile{
				ID:       n.Stage.ID,
				State:    n.State.String(),
				Snapshot: n.Snapshot,
			})
		}
	}
	if st.Acceptance != nil {
		file.Note = fmt.Sprintf("acceptance=%s", st.Acceptance.State)
	}

	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		if st.Log != nil {
			st.Log.Warn("序列化任务状态失败", "err", err)
		}
		return
	}
	path := filepath.Join(st.OutDir, stateFileName)
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		if st.Log != nil {
			st.Log.Warn("写任务状态失败", "path", path, "err", err)
		}
	}
}

// loadStateFile 读取 state.json（不存在时返回 nil，不报错）。
func loadStateFile(dir string) (*runStateFile, error) {
	raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var f runStateFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", stateFileName, err)
	}
	return &f, nil
}

// LoadResumable 从任务目录恢复一个可继续运行的 RunState。
//
// 与 LoadRunState（导出用）的区别：那个把所有里程碑都当成通过，
// 这个**只恢复真正通过的**，失败的会重新变回待办，于是续跑会重试它们。
func LoadResumable(outDir string, cfg *config.File, logger *slog.Logger) (*RunState, error) {
	abs, err := filepath.Abs(outDir)
	if err != nil {
		return nil, err
	}
	rawPlan, err := os.ReadFile(filepath.Join(abs, "plan.json"))
	if err != nil {
		return nil, fmt.Errorf("读取 %s/plan.json 失败: %w", abs, err)
	}
	var plan contracts.Plan
	if err := json.Unmarshal(rawPlan, &plan); err != nil {
		return nil, fmt.Errorf("解析 plan.json 失败: %w", err)
	}
	contracts.Normalize(&plan)

	state, err := loadStateFile(abs)
	if err != nil {
		return nil, err
	}
	if state == nil && logger != nil {
		// 没有 state.json 就无法判断哪些里程碑已完成，只能全部重跑。
		// 这可能是「任务确实没跑到过 execute」，也可能是「跑完了但版本较老还没写过状态」——
		// 如实提示，别让人以为它会自动跳过已完成的部分。
		logger.Warn("没有找到 state.json，无法确定上次进度，本次会重新执行全部里程碑")
	}

	recipe, err := loadRecipe(filepath.Join(abs, "recipe.jsonl"))
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		recipe = NewRecipe(filepath.Join(abs, "recipe.jsonl"))
	}

	graph, err := contracts.Materialize(&plan.Guide)
	if err != nil {
		return nil, fmt.Errorf("物化 stage 图失败: %w", err)
	}

	passed := 0
	if state != nil {
		byID := map[string]stageStateFile{}
		for _, s := range state.Stages {
			byID[s.ID] = s
		}
		for _, n := range graph.Nodes() {
			s, ok := byID[n.Stage.ID]
			if !ok {
				continue
			}
			// 只恢复「真的完成」的状态；失败/运行中的一律回到待办，续跑时重试。
			if s.State == contracts.NodePassed.String() || s.State == contracts.NodeSkipped.String() {
				if err := graph.MarkRunning(n.Stage.ID); err == nil {
					graph.MarkPassed(n.Stage.ID, s.Snapshot, nil)
					passed++
				}
			}
		}
	}

	taskID := filepath.Base(abs)
	topo, err := BuildTopology(&plan, taskID)
	if err != nil {
		return nil, fmt.Errorf("重建拓扑失败: %w", err)
	}

	names := make(map[string]string, len(plan.Guide.Containers))
	for _, c := range plan.Guide.Containers {
		names[c.Name] = container.ContainerName(topo.Project, c.Name)
	}

	st := &RunState{
		Task:           &Task{ID: taskID},
		OutDir:         abs,
		StagingDir:     filepath.Join(abs, "workspace", "src"),
		WorkspaceDir:   filepath.Join(abs, "workspace"),
		Log:            logger,
		Runner:         exec.NewDockerRunner(),
		Recipe:         recipe,
		Plan:           &plan,
		Graph:          graph,
		Topology:       &topo,
		Control:        container.NewControlPlane(abs),
		ContainerNames: names,
		cfg:            cfg,
	}
	if state != nil {
		st.Replans = state.Replans
		st.HostPorts = state.HostPorts
	}
	if logger != nil {
		logger.Info("已恢复任务状态",
			"task", taskID, "passed_stages", passed, "phase", phaseOf(state), "replans", st.Replans)
	}
	return st, nil
}

// phaseOf 安全地取状态文件里的阶段名。
func phaseOf(f *runStateFile) string {
	if f == nil {
		return ""
	}
	return f.Phase
}

// RunResumePhases 是续跑时要依次执行的阶段：从拓扑准备开始，
// 已通过的里程碑会被自动跳过，所以重跑它们是幂等的。
var RunResumePhases = []string{"prepare", "execute", "verify", "export", "verify-export"}

// Resume 从任务目录恢复并继续跑完剩下的阶段。
func (s *Scheduler) Resume(ctx context.Context, outDir string) (*RunState, error) {
	logger := s.opts.Logger
	st, err := LoadResumable(outDir, s.opts.Config, logger)
	if err != nil {
		return st, err
	}
	closeLog := s.attachLLMLog(st)
	defer closeLog()

	if s.useLLMScheduler() {
		orch, err := newOrchestrator(s, st)
		if err != nil {
			return st, err
		}
		runErr := orch.Run(ctx, loadSchedulerHistory(st.OutDir), true)
		if runErr != nil {
			SaveRunState(st, "scheduler(failed)")
		} else {
			SaveRunState(st, "scheduler(done)")
		}
		WriteUsage(st)
		_ = WriteReport(st)
		return st, runErr
	}

	byName := map[string]PipelinePhase{}
	for _, ph := range s.phases {
		byName[ph.Name()] = ph
	}

	for _, name := range RunResumePhases {
		ph, ok := byName[name]
		if !ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			SaveRunState(st, name+"(interrupted)")
			return st, err
		}
		st.Log.Info("进入阶段", "stage", name)
		start := time.Now()
		if err := ph.Run(ctx, st); err != nil {
			SaveRunState(st, name+"(failed)")
			return st, fmt.Errorf("阶段 %s 失败: %w", name, err)
		}
		SaveRunState(st, name+"(done)")
		st.Log.Info("阶段完成", "stage", name, "耗时", time.Since(start).Round(time.Millisecond))
	}
	s.cleanupSnapshotsOnSuccess(ctx, st)
	if s.opts.Config != nil && s.opts.Config.Competition.EnabledValue() {
		if err := TryWriteAnswerPackage(st); err != nil {
			return st, err
		}
	}
	WriteUsage(st)
	return st, nil
}
