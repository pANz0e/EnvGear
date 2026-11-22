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
	"time"

	"envgear/internal/config"
	"envgear/internal/contracts"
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
// 约定：Stage 只通过 RunState 读写共享状态，不互相直接调用。
type RunState struct {
	Task       *Task
	OutDir     string
	StagingDir string
	Log        *slog.Logger

	// Plan 由规划阶段填充，后续阶段只读。
	Plan *contracts.Plan
	// PlanWarnings 记录计划里的警告项，供报告使用。
	PlanWarnings []string
	// Decision 是规划器给出的处置建议。
	Decision string
	// LLMLog 是模型调用日志记录器，可能为 nil（日志关闭时）。
	// 各阶段在创建客户端时用 llmlog.Wrap 包一层即可，不需要自己管理文件。
	LLMLog *llmlog.Recorder
}

// Stage 是流水线上的一个阶段。
//
// 后续的「拓扑准备」「执行」「验收」都实现这个接口即可挂进来，
// 不需要修改调度器本体。
type Stage interface {
	Name() string
	Run(ctx context.Context, st *RunState) error
}

// Options 是调度器构造参数。
type Options struct {
	Config         *config.File
	Resolved       *config.Resolved
	Prompts        *prompts.Loader
	Logger         *slog.Logger
	OutDir         string
	ConfigPath     string
	PromptsDir     string
	SkipChecks     bool
	RequireRuntime bool
}

// Scheduler 是调度器。
type Scheduler struct {
	opts   Options
	stages []Stage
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
	// 目前只挂规划阶段；后续阶段在此追加。
	s.stages = []Stage{
		&PlannerStage{
			cfg:      opts.Config,
			resolved: opts.Resolved,
			prompts:  opts.Prompts,
			logger:   opts.Logger,
		},
	}
	return s
}

// stages 描述当前流水线，便于日志展示。
func (s *Scheduler) stageNames() []string {
	out := make([]string, 0, len(s.stages))
	for _, st := range s.stages {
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
	stagingDir := filepath.Join(outDir, "materials")
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建输出目录失败: %w", err)
	}
	absOut, _ := filepath.Abs(outDir)
	absStaging, _ := filepath.Abs(stagingDir)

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
		Task:       task,
		OutDir:     absOut,
		StagingDir: absStaging,
		LLMLog:     llmLog,
		Log:        logger,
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
	logger.Info("开始流水线", "stages", s.stageNames())
	start := time.Now()
	for _, st := range s.stages {
		stageStart := time.Now()
		logger.Info("进入阶段", "stage", st.Name())
		if err := st.Run(ctx, state); err != nil {
			logger.Error("阶段失败", "stage", st.Name(), "err", err)
			_ = WriteReport(state)
			return state, fmt.Errorf("阶段 %s 失败: %w", st.Name(), err)
		}
		logger.Info("阶段完成", "stage", st.Name(), "耗时", time.Since(stageStart).Round(time.Millisecond))
	}
	logger.Info("流水线结束", "总耗时", time.Since(start).Round(time.Millisecond))

	if err := WriteReport(state); err != nil {
		logger.Warn("写汇总报告失败", "err", err)
	}
	return state, nil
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
