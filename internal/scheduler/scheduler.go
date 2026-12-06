// Package scheduler 是系统的入口与编排者。
//
// 当前只实现两个能力：开始前的环境自检，以及启动规划器。
// 后续模块（worker 派发、分析器、验收器）以 Stage 形式挂进流水线，
// 因此这里刻意先定义好 Stage 与 RunState 两个接口/结构，避免以后大改。
package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"envgear/internal/agent"
	"envgear/internal/config"
	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/exec"
	"envgear/internal/llmlog"
	"envgear/internal/preflight"
	"envgear/internal/prompts"
)

// Task 是一次用户任务的输入。
type Task struct {
	ID            string
	RawInput      string
	SourceDir     string
	AllowAutofill bool
}

// RunState 在流水线各阶段之间传递状态。
//
// 约定：Phase 只通过 RunState 读写共享状态，不互相直接调用。
type RunState struct {
	Task       *Task
	OutDir     string
	StagingDir string
	// WorkspaceDir 是这次任务的工作目录：planner 把源码/POC 放在这里，
	// 官方 docker 资产也以它为基准解析相对路径。
	WorkspaceDir string
	Log          *slog.Logger

	// Plan 由规划阶段填充，后续阶段只读。
	Plan *contracts.Plan
	// PlanWarnings 记录计划里的警告项，供报告使用。
	PlanWarnings []string
	// Decision 是规划器给出的处置建议。
	Decision string
	// LLMLog 是模型调用日志记录器，可能为 nil（日志关闭时）。
	// 各阶段在创建客户端时用 llmlog.Wrap 包一层即可，不需要自己管理文件。
	LLMLog *llmlog.Recorder

	// Runner 是容器/宿主机命令执行器，探针与 worker 共用。
	Runner exec.Runner
	// Topology 是拓扑准备阶段算出的容器拓扑。
	Topology *container.Topology
	// Control 是容器控制面（compose / 快照 / 回滚）。
	Control *container.ControlPlane
	// Graph 是执行阶段物化出来的 stage 图。
	Graph *contracts.StageGraph
	// DeployFiles 是 official 模式下使用的 compose 文件列表（官方文件 + 我们的 override）。
	// 非空表示这次任务直接跑官方 docker 资产，不派发 worker。
	DeployFiles []string
	// HostPorts 是「逻辑容器名 → 容器内端口 → 宿主机端口」的实际映射。
	// 端口是启动时才分配的，所以只能在 prepare 之后填，并且要跟着 state.json 一起持久化。
	HostPorts map[string]map[int]int
	// ContainerNames 是「计划里的逻辑容器名 → 实际 docker 容器名」的映射。
	// 计划里写的是 web / victim，实际容器名带任务前缀，避免多任务撞名。
	ContainerNames map[string]string
	// Recipe 是构建配方：只记录「成功且当前有效」的命令，供最后翻译成 Dockerfile。
	Recipe *Recipe
	// Replans 是本次任务已经发生的局部重规划次数。
	Replans int
	// Acceptance 是任务级验收的结果（四态）。
	Acceptance *AcceptanceResult
	// Export 是 Dockerfile / compose 翻译的结果。
	Export *ExportResult

	// cfg 是运行配置，阶段内部使用。
	cfg *config.File
}

// recordRecipe 把某个 stage 的成功命令写进构建配方。
func (st *RunState) recordRecipe(target string, stage *contracts.Stage, attempt int,
	records []agent.ToolRecord) {
	if st.Recipe == nil || st.Plan == nil {
		return
	}
	var mounts []contracts.Mount
	for _, m := range st.Plan.Guide.Mounts {
		if m.Container == target {
			mounts = append(mounts, m)
		}
	}
	st.Recipe.Add(target, stage, attempt, mounts, records)
}

// ResolveTarget 把计划里的逻辑容器名翻译成实际容器名。
// "@control" 与空值原样返回（由执行器当作宿主机处理）。
func (st *RunState) ResolveTarget(target string) string {
	if target == "" || target == exec.ControlTarget {
		return exec.ControlTarget
	}
	if st != nil && st.ContainerNames != nil {
		if name, ok := st.ContainerNames[target]; ok && name != "" {
			return name
		}
	}
	return target
}

// Timeout 返回探针默认超时，供阶段内部使用。
func (st *RunState) ProbeTimeout() time.Duration {
	return probeTimeout(st)
}

// PipelinePhase 是流水线上的一个阶段（planner / prepare / execute / verify）。
//
// 注意区分：这里的 Phase 是**流水线阶段**，与 contracts.Stage（计划里的里程碑）
// 不是同一个概念。命名刻意分开，避免读代码时混成一个东西。
//
// 后续的「拓扑准备」「执行」「验收」都实现这个接口即可挂进来，
// 不需要修改调度器本体。
type PipelinePhase interface {
	Name() string
	Run(ctx context.Context, st *RunState) error
}

// Options 是调度器构造参数。
type Options struct {
	Config   *config.File
	Resolved *config.Resolved
	// SchedulerResolved 是「调度器」角色解析后的配置。为 nil 时退回 Resolved。
	SchedulerResolved *config.Resolved
	Prompts           *prompts.Loader
	Logger            *slog.Logger
	OutDir            string
	ConfigPath        string
	PromptsDir        string
	SkipChecks        bool
	RequireRuntime    bool
	// Cleanup 为 true 时任务结束（成功或失败）都回收容器与快照镜像。
	Cleanup bool
	// PlanFile 非空时跳过规划，直接从磁盘加载计划（便于反复调执行阶段）。
	PlanFile string
	// MaxWallClockSec 非 0 时覆盖计划里的任务墙钟（秒）。
	MaxWallClockSec int
	// SchedulerMode 非空时覆盖配置里的 scheduler.mode（llm | pipeline）。
	SchedulerMode string
}

// Scheduler 是调度器。
type Scheduler struct {
	opts   Options
	phases []PipelinePhase
}

// New 创建调度器并装配默认可用的阶段。
func New(opts Options) *Scheduler {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.OutDir == "" {
		opts.OutDir = "runs"
	}
	s := &Scheduler{opts: opts}
	// 流水线：规划 → 拓扑准备 → 执行 → 任务级验收 → 导出 → 导出验证。
	//
	// 所有组件（含验证器与导出器）都由调度器统一串联：
	// 它们只实现 PipelinePhase，不互相调用，也不各自决定何时运行。
	s.phases = []PipelinePhase{
		&PlannerPhase{
			cfg:      opts.Config,
			resolved: opts.Resolved,
			prompts:  opts.Prompts,
			logger:   opts.Logger,
			planFile: opts.PlanFile,
		},
		&PreparePhase{},
		&ExecutePhase{
			cfg:          opts.Config,
			resolved:     opts.Resolved,
			prompts:      opts.Prompts,
			logger:       opts.Logger,
			maxWallClock: opts.MaxWallClockSec,
		},
		&VerifyPhase{
			cfg:      opts.Config,
			resolved: opts.Resolved,
			prompts:  opts.Prompts,
			logger:   opts.Logger,
		},
		&ExportPhase{
			cfg:      opts.Config,
			resolved: opts.Resolved,
			prompts:  opts.Prompts,
			logger:   opts.Logger,
		},
		&VerifyExportPhase{
			cfg:      opts.Config,
			resolved: opts.Resolved,
			prompts:  opts.Prompts,
			logger:   opts.Logger,
		},
	}
	return s
}

// stages 描述当前流水线，便于日志展示。
func (s *Scheduler) phaseNames() []string {
	out := make([]string, 0, len(s.phases))
	for _, st := range s.phases {
		out = append(out, st.Name())
	}
	return out
}

// Run 执行一次任务：自检 → 流水线各阶段 → 汇总报告。
func (s *Scheduler) Run(ctx context.Context, task *Task) (*RunState, error) {
	if task == nil {
		return nil, fmt.Errorf("任务为空")
	}
	if task.ID == "" {
		task.ID = newTaskID()
	}

	outDir := filepath.Join(s.opts.OutDir, task.ID)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建输出目录失败: %w", err)
	}

	// 工作目录：任务期间所有「拿进来的东西」都放在这里，规划器与内核共用同一套路径。
	//
	//	workspace/
	//	  src/   源码（用户提供或规划期 clone/下载）
	//	  poc/   漏洞复现用的 PoC
	//
	// 内核只需要知道 workspace 的绝对路径：物料路径、官方 compose 的相对路径、
	// 容器初始化时复制哪些源码，全部以它为基准解析，不再靠命令行里手工传目录。
	workspaceDir := filepath.Join(outDir, "workspace")
	stagingDir := filepath.Join(workspaceDir, "src")
	for _, d := range []string{stagingDir, filepath.Join(workspaceDir, "poc")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("创建工作目录失败: %w", err)
		}
	}
	absOut, _ := filepath.Abs(outDir)
	absStaging, _ := filepath.Abs(stagingDir)
	absWorkspace, _ := filepath.Abs(workspaceDir)

	logger := s.opts.Logger.With("task", task.ID)

	// 模型调用日志：默认开启，落在产出目录的 llm/ 下。失败不影响主流程。
	llmLog := s.openLLMLog(absOut, logger)
	defer func() {
		if llmLog != nil {
			if calls, werr, last := llmLog.Stats(); werr > 0 {
				logger.Warn("llm 调用日志有写入失败", "calls", calls, "write_errors", werr, "last_error", last)
			} else {
				logger.Info("llm 调用日志已记录", "calls", calls, "dir", llmLog.Dir())
			}
			_ = llmLog.Close()
		}
	}()

	state := &RunState{
		Task:         task,
		OutDir:       absOut,
		StagingDir:   absStaging,
		WorkspaceDir: absWorkspace,
		LLMLog:       llmLog,
		Log:          logger,
		Runner:       exec.NewDockerRunner(),
		Recipe:       NewRecipe(filepath.Join(absOut, "recipe.jsonl")),
		cfg:          s.opts.Config,
	}

	// ---- 阶段零：环境自检 ----
	if !s.opts.SkipChecks {
		logger.Info("开始环境自检")
		report := preflight.Run(ctx, preflight.Options{
			RequireRuntime: s.opts.RequireRuntime,
			WorkDir:        absOut,
			StagingDir:     absStaging,
			ConfigPath:     s.opts.ConfigPath,
			PromptsDir:     s.opts.PromptsDir,
			APIHost:        apiHost(s.opts.Resolved),
		})
		fmt.Fprint(os.Stderr, report.Render())
		if report.HasFailure() {
			return state, fmt.Errorf("环境自检未通过，已中止（可加 --skip-checks 跳过）")
		}
		logger.Info("环境自检通过")
	} else {
		logger.Warn("已跳过环境自检")
	}

	// ---- 流水线 ----
	// 三种调度方式共用同一套阶段实现：
	//   pipeline   —— 固定的六阶段顺序（默认）
	//   supervised —— 固定顺序 + 阶段失败时交给短会话 LLM 修复
	//   llm        —— 由长会话调度智能体决定何时调用哪个阶段（可选）
	if s.useLLMScheduler() {
		return s.runOrchestrated(ctx, state)
	}

	logger.Info("开始流水线", "stages", s.phaseNames())
	maxSupervisions := 0
	if s.useSupervisor() && s.opts.Config != nil {
		maxSupervisions = s.opts.Config.Scheduler.SupervisorSessionsValue()
	}
	supervisions := 0
	start := time.Now()
	for _, st := range s.phases {
		stageStart := time.Now()
		logger.Info("进入阶段", "stage", st.Name())
		// 进阶段前先把「走到哪了」落盘：硬杀（kill -9）也能留下上一阶段的完整进度。
		SaveRunState(state, st.Name())
		if err := st.Run(ctx, state); err != nil {
			if maxSupervisions > 0 && supervisions < maxSupervisions {
				supervisions++
				logger.Warn("阶段失败，交给修复会话", "stage", st.Name(), "err", err,
					"session", supervisions, "max", maxSupervisions)
				if s.supervisePhaseFailure(ctx, state, st.Name(), err) {
					SaveRunState(state, st.Name()+"(done)")
					SaveRunState(state, st.Name()+"(supervised)")
					logger.Info("阶段修复成功，继续流水线", "stage", st.Name())
					continue
				}
				logger.Warn("修复会话未能修复，按原失败处理", "stage", st.Name())
			}
			logger.Error("阶段失败", "stage", st.Name(), "err", err)
			SaveRunState(state, st.Name()+"(failed)")
			WriteUsage(state)
			_ = WriteReport(state)
			s.cleanupContainer(ctx, state, logger)
			logger.Info("现场已保留，可用 resume 续跑",
				"dir", state.OutDir, "hint", fmt.Sprintf("envgear resume --run %s", state.OutDir))
			return state, fmt.Errorf("阶段 %s 失败: %w", st.Name(), err)
		}
		SaveRunState(state, st.Name()+"(done)")
		logger.Info("阶段完成", "stage", st.Name(), "耗时", time.Since(stageStart).Round(time.Millisecond))
	}
	logger.Info("流水线结束", "总耗时", time.Since(start).Round(time.Millisecond))

	s.cleanupSnapshotsOnSuccess(ctx, state)
	if s.opts.Config != nil && s.opts.Config.Competition.EnabledValue() {
		if err := TryWriteAnswerPackage(state); err != nil {
			logger.Error("生成比赛交付包失败", "err", err)
			return state, err
		}
	}
	WriteUsage(state)
	if err := WriteReport(state); err != nil {
		logger.Warn("写汇总报告失败", "err", err)
	}
	s.cleanupContainer(ctx, state, logger)
	return state, nil
}

// cleanupSnapshotsOnSuccess 在任务成功后删除全部回滚快照（可配置关闭）。
func (s *Scheduler) cleanupSnapshotsOnSuccess(ctx context.Context, st *RunState) {
	if st == nil || s.opts.Config == nil {
		return
	}
	if !s.opts.Config.Tools.Runtime.CleanupSnapshotsOnSuccessEnabled() {
		return
	}
	for _, ph := range s.phases {
		if e, ok := ph.(*ExecutePhase); ok {
			e.CleanupSnapshots(ctx, st)
			return
		}
	}
}

// useLLMScheduler 判断本次是否走完整的 LLM 调度会话。
func (s *Scheduler) useLLMScheduler() bool {
	// --plan 是「跳过规划、反复调执行/导出」的调试入口，保留固定流水线语义。
	if s.opts.PlanFile != "" {
		return false
	}
	return s.schedulerMode() == "llm"
}

// useSupervisor 判断是否启用「阶段失败修复会话」。
func (s *Scheduler) useSupervisor() bool {
	if s.opts.PlanFile != "" {
		return false
	}
	return s.schedulerMode() == "supervised"
}

func (s *Scheduler) schedulerMode() string {
	mode := strings.ToLower(strings.TrimSpace(s.opts.SchedulerMode))
	if mode == "" && s.opts.Config != nil {
		mode = s.opts.Config.Scheduler.SchedulerMode()
	}
	switch mode {
	case "llm":
		return "llm"
	case "supervised", "supervise":
		return "supervised"
	default:
		return "pipeline"
	}
}

// runOrchestrated 用一个长会话调度智能体跑完整任务。
func (s *Scheduler) runOrchestrated(ctx context.Context, st *RunState) (*RunState, error) {
	logger := st.Log
	logger.Info("使用 LLM 调度器（上下文贯穿整个任务生命周期）")
	orch, err := newOrchestrator(s, st)
	if err != nil {
		SaveRunState(st, "scheduler(failed)")
		_ = WriteReport(st)
		s.cleanupContainer(ctx, st, logger)
		return st, err
	}
	runErr := orch.Run(ctx, nil, false)
	if runErr != nil {
		SaveRunState(st, "scheduler(failed)")
	} else {
		SaveRunState(st, "scheduler(done)")
	}
	WriteUsage(st)
	_ = WriteReport(st)
	s.cleanupContainer(ctx, st, logger)
	if runErr != nil {
		logger.Error("任务未达成", "err", runErr)
		return st, runErr
	}
	logger.Info("任务完成（调度器结论：success）")
	return st, nil
}

// cleanupContainer 按需回收容器与快照镜像。
//
// 回收策略**不看计划**：留不留现场是运维决定，不该由 planner 写在 plan 里。
// 来源只有两处：命令行 --cleanup，或配置 tools.runtime.cleanup: remove。
// 这里顺序很重要：先 down 容器，再删快照镜像，否则镜像还被容器占用。
func (s *Scheduler) cleanupContainer(ctx context.Context, st *RunState, logger *slog.Logger) {
	if st == nil || st.Control == nil {
		return
	}
	project := projectName(st.Task.ID)
	if st.Topology != nil && st.Topology.Project != "" {
		project = st.Topology.Project
	}

	wantCleanup := s.opts.Cleanup
	if s.opts.Config != nil && s.opts.Config.Tools.Runtime.CleanupEnabled() {
		wantCleanup = true
	}
	if !wantCleanup {
		logger.Info("保留容器与快照（加 --cleanup 或配置 cleanup: remove 可回收）", "project", project)
		return
	}

	logger.Info("开始回收任务资源", "project", project)

	// 1) 运行期容器：官方模式用 compose 文件，合成模式用运行期 compose。
	if st.Plan != nil && st.Plan.Guide.Deploy.IsOfficial() && len(st.DeployFiles) > 0 {
		if err := st.Control.DownFiles(ctx, project, st.DeployFiles); err != nil {
			logger.Warn("回收官方容器失败", "err", err)
		}
	} else if st.Topology != nil {
		if err := st.Control.Down(ctx, *st.Topology); err != nil {
			logger.Warn("回收运行期容器失败", "err", err)
		}
	}
	// 兜底：按项目前缀删除所有残留容器（包括导出验证容器、失败后保留的容器）。
	if failed := st.Control.RemoveContainersByPrefix(ctx, project+"-"); len(failed) > 0 {
		logger.Warn("部分残留容器删除失败", "containers", failed)
	}
	// 规划器可能把临时容器命名为 envgear-<数字ID>-explore-*（省掉 task- 前缀），
	// 这里把这种写法也纳入回收范围。
	shortID := strings.TrimPrefix(strings.ToLower(project), "task-")
	if shortID != strings.ToLower(project) {
		if failed := st.Control.RemoveContainersByPrefix(ctx, "envgear-"+shortID+"-"); len(failed) > 0 {
			logger.Warn("部分临时探索容器删除失败", "containers", failed)
		}
	}

	// 2) 镜像：快照、导出镜像、临时探索镜像。
	//
	// 保护基础镜像与计划声明要用的镜像，避免把 saiti1/task-XXXX:base 删掉。
	protected := map[string]bool{}
	if st.Plan != nil {
		for _, c := range st.Plan.Guide.Containers {
			protected[c.Image] = true
		}
	}
	normProject := strings.ReplaceAll(strings.ToLower(project), "-", "")
	failedImages := st.Control.RemoveImagesMatching(ctx, func(name string) bool {
		if name == "" || protected[name] || strings.HasSuffix(strings.ToLower(name), ":base") {
			return false
		}
		low := strings.ToLower(name)
		return strings.HasPrefix(low, "envgear-"+strings.ToLower(project)+"-") ||
			(shortID != strings.ToLower(project) && strings.HasPrefix(low, "envgear-"+shortID+"-")) ||
			strings.HasPrefix(low, strings.ToLower(project)+"-export-") ||
			strings.Contains(low, strings.ToLower(project)) ||
			(normProject != "" && strings.Contains(strings.ReplaceAll(low, "-", ""), normProject))
	})
	if len(failedImages) > 0 {
		logger.Warn("部分镜像删除失败", "images", failedImages)
	}

	// 3) 网络：运行期网络（<project>_env）与导出验证网络（<project>-export-*）。
	if failed := st.Control.RemoveNetworksByPrefix(ctx, project+"_"); len(failed) > 0 {
		logger.Warn("部分运行期网络删除失败", "networks", failed)
	}
	if failed := st.Control.RemoveNetworksByPrefix(ctx, project+"-export-"); len(failed) > 0 {
		logger.Warn("部分导出网络删除失败", "networks", failed)
	}
	if shortID != strings.ToLower(project) {
		if failed := st.Control.RemoveNetworksByPrefix(ctx, "envgear-"+shortID+"-"); len(failed) > 0 {
			logger.Warn("部分临时探索网络删除失败", "networks", failed)
		}
	}

	logger.Info("任务资源回收完成", "project", project)
}

// attachLLMLog 给已从磁盘恢复的 RunState 补上模型调用记录器。
//
// Run 路径在启动时就建好了记录器；Resume / reexport 是从磁盘恢复的，
// 如果不补，worker / 导出 / 调度器的模型调用都不会落盘——这正是之前
// 「日志里只有 planner 调用」的原因。
func (s *Scheduler) attachLLMLog(st *RunState) func() {
	if st == nil || st.LLMLog != nil || st.OutDir == "" {
		return func() {}
	}
	rec := s.openLLMLog(st.OutDir, st.Log)
	st.LLMLog = rec
	return func() {
		if rec == nil {
			return
		}
		if calls, werr, last := rec.Stats(); werr > 0 {
			st.Log.Warn("llm 调用日志有写入失败", "calls", calls, "write_errors", werr, "last_error", last)
		} else {
			st.Log.Info("llm 调用日志已记录", "calls", calls, "dir", rec.Dir())
		}
		_ = rec.Close()
	}
}

// openLLMLog 按配置创建模型调用日志记录器。
//
// 日志是「尽力而为」的附属能力：任何初始化失败都只告警并返回 nil，
// 让流水线继续跑下去。
func (s *Scheduler) openLLMLog(outDir string, logger *slog.Logger) *llmlog.Recorder {
	if s.opts.Config == nil {
		return nil
	}
	lc := s.opts.Config.Logging.LLMCalls
	if !lc.IsEnabled() {
		logger.Info("llm 调用日志已按配置关闭")
		return nil
	}
	dir := lc.Dir
	if dir == "" {
		dir = filepath.Join(outDir, "llm")
	}
	rec, err := llmlog.New(llmlog.Options{
		Enabled:      true,
		Dir:          dir,
		FullRequest:  lc.FullRequest,
		MaxLineBytes: lc.MaxLineBytes,
		MaxFileMB:    lc.MaxFileMB,
		Redact:       lc.IsRedact(),
	})
	if err != nil {
		logger.Warn("初始化 llm 调用日志失败，本次不记录", "err", err)
		return nil
	}
	logger.Info("llm 调用日志已开启", "dir", dir, "full_request", lc.FullRequest)
	return rec
}

func apiHost(res *config.Resolved) string {
	if res == nil || res.Provider.BaseURL == "" {
		return ""
	}
	// 从 base_url 里取主机名，供连通性检查使用。
	u := res.Provider.BaseURL
	if i := indexOf(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	for i := 0; i < len(u); i++ {
		if u[i] == '/' {
			u = u[:i]
			break
		}
	}
	return u
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func newTaskID() string {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("task-%d", time.Now().Unix())
	}
	return "task-" + hex.EncodeToString(buf)
}
