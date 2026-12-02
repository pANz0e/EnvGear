package scheduler

import (
	"bufio"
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

// LoadRunState 从已有的任务目录重建一个「已完成」的 RunState。
//
// 用途：只重跑「导出 + 导出验证」时，不必重新规划、起容器、跑 stage——
// 那些结果都在磁盘上（plan.json / recipe.jsonl），容器也通常还活着。
func LoadRunState(outDir string, cfg *config.File, logger *slog.Logger) (*RunState, error) {
	abs, err := filepath.Abs(outDir)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(abs, "plan.json"))
	if err != nil {
		return nil, fmt.Errorf("读取 %s/plan.json 失败: %w", abs, err)
	}
	var plan contracts.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, fmt.Errorf("解析 plan.json 失败: %w", err)
	}
	contracts.Normalize(&plan)

	// 配方可能不存在：官方部署模式根本不派发 worker，自然没有构建配方。
	recipe, err := loadRecipe(filepath.Join(abs, "recipe.jsonl"))
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		recipe = NewRecipe(filepath.Join(abs, "recipe.jsonl"))
	}

	// 构造一个「所有 stage 已通过」的图：导出阶段要求环境已建成。
	graph, err := contracts.Materialize(&plan.Guide)
	if err != nil {
		return nil, fmt.Errorf("物化 stage 图失败: %w", err)
	}
	for _, n := range graph.Nodes() {
		graph.MarkRunning(n.Stage.ID)
		graph.MarkPassed(n.Stage.ID, containerSnapshotTag(&RunState{Task: &Task{ID: filepath.Base(abs)}}, n.Stage.Container, n.Stage.ID), nil)
	}

	// 重建「逻辑容器名 → 实际容器名」映射：运行期容器叫 <project>-<name>。
	taskID := filepath.Base(abs)
	names := make(map[string]string, len(plan.Guide.Containers))
	for _, c := range plan.Guide.Containers {
		names[c.Name] = container.ContainerName(projectName(taskID), c.Name)
	}

	// 拓扑：synthesized 模式下执行阶段会检查它是否存在（官方模式不需要）。
	topo, terr := BuildTopology(&plan, taskID)
	if terr != nil {
		return nil, fmt.Errorf("重建拓扑失败: %w", terr)
	}

	st := &RunState{
		Task:           &Task{ID: taskID},
		Topology:       &topo,
		OutDir:         abs,
		StagingDir:     filepath.Join(abs, "workspace", "src"),
		WorkspaceDir:   filepath.Join(abs, "workspace"),
		Log:            logger,
		Runner:         exec.NewDockerRunner(),
		Recipe:         recipe,
		Plan:           &plan,
		Graph:          graph,
		Control:        container.NewControlPlane(abs), // 代理等配置在 RunPhases 前补齐
		ContainerNames: names,
		cfg:            cfg,
	}
	return st, nil
}

// loadRecipe 从 JSONL 还原构建配方。
func loadRecipe(path string) (*Recipe, error) {
	f, err := os.Open(path)
	if err != nil {
		// 返回原始错误：调用方要用 os.IsNotExist 判断「配方本来就没有」。
		return nil, err
	}
	defer f.Close()

	r := NewRecipe(path)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<22)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var e RecipeEntry
		if err := json.Unmarshal(line, &e); err != nil {
			continue
		}
		r.entries = append(r.entries, e)
		if e.Seq > r.seq {
			r.seq = e.Seq
		}
	}
	return r, sc.Err()
}

// RunPhases 按名字跑指定的流水线阶段（用于调试单个阶段）。
func (s *Scheduler) RunPhases(ctx context.Context, st *RunState, names ...string) error {
	closeLog := s.attachLLMLog(st)
	defer closeLog()
	if s.opts.Cleanup {
		defer func() {
			if st != nil && st.Control != nil {
				s.cleanupContainer(ctx, st, st.Log)
			}
		}()
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, ph := range s.phases {
		if !want[ph.Name()] {
			continue
		}
		start := time.Now()
		st.Log.Info("进入阶段", "stage", ph.Name())
		if err := ph.Run(ctx, st); err != nil {
			return fmt.Errorf("阶段 %s 失败: %w", ph.Name(), err)
		}
		st.Log.Info("阶段完成", "stage", ph.Name(), "耗时", time.Since(start).Round(time.Millisecond))
	}
	if s.opts.Config != nil && s.opts.Config.Competition.EnabledValue() &&
		st.Export != nil && st.Export.Verified {
		if err := TryWriteAnswerPackage(st); err != nil {
			return fmt.Errorf("生成比赛交付包失败: %w", err)
		}
	}
	return nil
}
