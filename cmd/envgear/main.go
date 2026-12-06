// Command envgear 是 EnvGear 系统的命令行入口。
//
// 目前提供两个子命令：
//
//	envgear doctor   只做环境自检，不调用模型
//	envgear plan     执行「自检 → 规划」流水线
//
// 调度器是系统的入口，后续阶段会作为 Stage 挂进同一条流水线，
// 因此命令行接口保持稳定：始终是「描述任务 → 跑流水线 → 看产物」。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"envgear/internal/config"
	"envgear/internal/preflight"
	"envgear/internal/prompts"
	"envgear/internal/scheduler"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run", "plan":
		// run 是主入口（一条命令跑完整流水线）；plan 保留为同义名。
		if err := runPlan(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "\n错误: %v\n", err)
			os.Exit(1)
		}
	case "resume":
		if err := runResume(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "\n错误: %v\n", err)
			os.Exit(1)
		}
	case "doctor":
		if err := runDoctor(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "\n错误: %v\n", err)
			os.Exit(1)
		}
	case "reexport":
		if err := runReexport(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "\n错误: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `EnvGear —— 环境构建多智能体系统

用法:
  envgear run    --task "任务描述" [选项]      ← 主入口：一条命令从规划跑到交付
  envgear run    --task-file task.txt [选项]
  envgear resume --run runs/<id> [选项]        ← 从中断处继续
  envgear reexport --run runs/<id> [--phases ...] [--cleanup]  ← 仅重跑导出相关阶段
  envgear doctor [选项]

run（= plan，同义名）选项:
  --task string          任务的自然语言描述
  --task-file string     从文件读取任务描述
  --id string            任务标识（默认按时间生成）
  --allow-autofill bool  缺失信息时是否允许自动假设（默认 true）
  --config string        运行侧配置路径（默认 configs/llm.yaml）
  --prompts string       提示词目录（存在则覆盖内嵌提示词，默认 prompts）
  --out string           产出目录（默认 runs）
  --provider string      覆盖角色绑定的 provider
  --model string         覆盖模型名
  --api-key string       临时覆盖密钥（避免密钥落盘）
  --skip-checks          跳过环境自检
  --require-runtime      容器运行时缺失时视为硬失败
  --scheduler string     pipeline（默认）| supervised | llm，覆盖配置里的 scheduler.mode
  --log-level string     debug | info | warn | error（默认 info）

流水线默认按固定顺序执行：planner → prepare → execute → verify → export → verify-export，
任一阶段失败才回到规划器重规划。--scheduler supervised 时，失败阶段先交给一个短会话
LLM 修复者（可调用阶段工具重试/重规划），修好后继续流水线；--scheduler llm 或配置
scheduler.mode: llm 时，由长会话 LLM 调度器根据结果决定下一步；它不会重复已完成且
已验证的阶段。
中途 Ctrl+C / kill 时现场会保留在 runs/<id>/（plan.json、recipe.jsonl、
state.json、scheduler/、workers/、evidence/），用 envgear resume --run runs/<id> 继续。

resume 选项:
  --run string           任务产出目录
  --config / --prompts / --provider / --model / --api-key / --log-level

doctor 选项:
  --config / --prompts / --require-runtime / --provider

示例:
  envgear run --task "复现 CVE-2021-41773，Apache httpd 2.4.49，最后要能读到 /etc/passwd"
  envgear run --task-file task.txt --id my-task
  envgear resume --run runs/my-task
  envgear doctor

密钥通过环境变量提供，例如:
  PowerShell:  $env:DEEPSEEK_API_KEY = "sk-..."
  代理:        $env:HTTPS_PROXY = "http://127.0.0.1:7897"
`)
}

type commonFlags struct {
	configPath     string
	promptsDir     string
	provider       string
	model          string
	apiKey         string
	skipChecks     bool
	requireRuntime bool
	logLevel       string
	schedulerMode  string
}

func addCommonFlags(fs *flag.FlagSet, c *commonFlags) {
	fs.StringVar(&c.configPath, "config", "configs/llm.yaml", "运行侧配置路径")
	fs.StringVar(&c.promptsDir, "prompts", "prompts", "提示词目录（存在则覆盖内嵌提示词）")
	fs.StringVar(&c.provider, "provider", "", "覆盖 provider")
	fs.StringVar(&c.model, "model", "", "覆盖模型名")
	fs.StringVar(&c.apiKey, "api-key", "", "临时覆盖密钥")
	fs.BoolVar(&c.skipChecks, "skip-checks", false, "跳过环境自检")
	fs.BoolVar(&c.requireRuntime, "require-runtime", false, "容器运行时缺失视为硬失败")
	fs.StringVar(&c.logLevel, "log-level", "info", "日志级别")
	fs.StringVar(&c.schedulerMode, "scheduler", "", "调度方式：pipeline（默认）| supervised | llm")
}

func runPlan(args []string) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	var c commonFlags
	addCommonFlags(fs, &c)
	taskText := fs.String("task", "", "任务描述")
	taskFile := fs.String("task-file", "", "从文件读取任务描述")
	taskID := fs.String("id", "", "任务标识")
	allowAutofill := fs.Bool("allow-autofill", true, "缺失信息时允许自动假设")
	outDir := fs.String("out", "", "产出目录")
	planFile := fs.String("plan", "", "直接加载已有计划文件，跳过规划（便于反复调执行阶段）")
	cleanup := fs.Bool("cleanup", false, "结束(无论成败)时回收容器与快照镜像")
	maxWall := fs.Int("max-wall-clock", 0, "覆盖计划里的任务墙钟秒数（0 = 用计划里的值）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	raw := strings.TrimSpace(*taskText)
	if *taskFile != "" {
		b, err := os.ReadFile(*taskFile)
		if err != nil {
			return fmt.Errorf("读取任务文件失败: %w", err)
		}
		raw = strings.TrimSpace(string(b))
	}
	if raw == "" {
		return fmt.Errorf("必须提供 --task 或 --task-file")
	}

	id := *taskID
	if id == "" {
		id = "task-" + time.Now().Format("20060102-150405")
	}

	// 先加载配置：产物根目录可能来自配置（paths.output_dir），
	// 在决定 run.log 放哪之前就得知道它。
	cfg, err := config.Load(c.configPath)
	if err != nil {
		return err
	}
	outRoot := resolveOutDir(*outDir, cfg)

	// 日志同时写 stderr 与任务目录下的 run.log。
	logFile, err := openLogFile(outRoot, id)
	if err != nil {
		return err
	}
	defer logFile.Close()
	logger := slog.New(slog.NewTextHandler(
		io.MultiWriter(os.Stderr, logFile),
		&slog.HandlerOptions{Level: parseLevel(c.logLevel)},
	))
	slog.SetDefault(logger)

	resolved, err := cfg.Resolve("planner", c.provider, c.model, c.apiKey)
	if err != nil {
		return fmt.Errorf("解析 planner 配置失败: %w\n提示：请设置环境变量 %s，或用 --api-key 临时提供",
			err, apiKeyHint(cfg))
	}
	schedResolved, err := resolveSchedulerResolved(cfg, c, resolved)
	if err != nil {
		return err
	}
	logger.Info("配置就绪", "planner", resolved.Summary(), "out_dir", outRoot)

	pro := prompts.New(c.promptsDir)
	if pro.OverrideDir() == "" {
		logger.Info("使用内嵌提示词（磁盘覆盖目录不存在）", "dir", c.promptsDir)
	} else {
		logger.Info("使用磁盘提示词覆盖", "dir", pro.OverrideDir())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sch := scheduler.New(scheduler.Options{
		Config:            cfg,
		Resolved:          resolved,
		SchedulerResolved: schedResolved,
		Prompts:           pro,
		Logger:            logger,
		OutDir:            outRoot,
		ConfigPath:        c.configPath,
		PromptsDir:        c.promptsDir,
		SkipChecks:        c.skipChecks,
		Cleanup:           *cleanup,
		PlanFile:          *planFile,
		MaxWallClockSec:   *maxWall,
		RequireRuntime:    c.requireRuntime,
		SchedulerMode:     c.schedulerMode,
	})

	task := &scheduler.Task{
		ID:            id,
		RawInput:      raw,
		AllowAutofill: *allowAutofill,
	}
	start := time.Now()
	state, err := sch.Run(ctx, task)
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "\n完成，耗时 %s\n", elapsed)
	fmt.Fprintf(os.Stderr, "产出目录: %s\n", state.OutDir)
	fmt.Fprintf(os.Stderr, "  plan.json     机器可读计划（v2）\n")
	fmt.Fprintf(os.Stderr, "  summary.md    摘要报告\n")
	fmt.Fprintf(os.Stderr, "  planner/      规划器会话与工具调用\n")
	fmt.Fprintf(os.Stderr, "  workers/      各容器的会话、命令输出与日志\n")
	fmt.Fprintf(os.Stderr, "  evidence/     探针证据\n")
	fmt.Fprintf(os.Stderr, "  recipe.jsonl  构建配方（翻译 Dockerfile 用）\n")
	if state.Plan != nil {
		fmt.Fprintf(os.Stderr, "\n处置建议: %s\n", state.Plan.Decision)
		fmt.Fprintf(os.Stderr, "容器 %d 个，物料 %d 份，里程碑 %d 个\n",
			len(state.Plan.Guide.Containers), len(state.Plan.Guide.Mounts), len(state.Plan.Guide.Stages))
		if n := len(state.PlanWarnings); n > 0 {
			fmt.Fprintf(os.Stderr, "计划警告 %d 条（见 summary.md）\n", n)
		}
	}
	return nil
}

// runReexport 只重跑「导出 + 导出验证」，复用已有的 plan.json 与 recipe.jsonl。
//
// 这是给翻译逻辑做迭代用的：不必重新规划、重新起容器、重新跑一遍里程碑。
func runReexport(args []string) error {
	fs := flag.NewFlagSet("reexport", flag.ExitOnError)
	var c commonFlags
	addCommonFlags(fs, &c)
	runDir := fs.String("run", "", "已完成任务的产出目录（含 plan.json 与 recipe.jsonl）")
	phases := fs.String("phases", "export,verify-export", "要重跑的阶段（逗号分隔）")
	cleanup := fs.Bool("cleanup", false, "结束后回收容器、镜像与网络")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *runDir == "" {
		return fmt.Errorf("必须指定 --run <产出目录>")
	}

	cfg, err := config.Load(c.configPath)
	if err != nil {
		return err
	}
	resolved, err := cfg.Resolve("planner", c.provider, c.model, c.apiKey)
	if err != nil {
		return fmt.Errorf("解析配置失败: %w", err)
	}
	schedResolved, err := resolveSchedulerResolved(cfg, c, resolved)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr,
		&slog.HandlerOptions{Level: parseLevel(c.logLevel)}))

	st, err := scheduler.LoadRunState(*runDir, cfg, logger)
	if err != nil {
		return err
	}
	pro := prompts.New(c.promptsDir)
	sch := scheduler.New(scheduler.Options{
		Config: cfg, Resolved: resolved, SchedulerResolved: schedResolved,
		Prompts: pro, Logger: logger, OutDir: *runDir, SchedulerMode: c.schedulerMode,
		Cleanup: *cleanup,
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := sch.RunPhases(ctx, st, strings.Split(*phases, ",")...); err != nil {
		return err
	}
	if st.Export != nil {
		fmt.Fprintf(os.Stderr, "\n导出目录: %s\n", st.Export.Dir)
		fmt.Fprintf(os.Stderr, "验证通过: %v\n", st.Export.Verified)
		if st.Export.Failure != "" {
			fmt.Fprintf(os.Stderr, "失败原因: %s\n", st.Export.Failure)
		}
	}
	return nil
}

// runResume 从任务产出目录恢复并继续跑完剩下的阶段。
//
// 适用场景：上一次被 Ctrl+C / kill / 崩溃打断。状态在 <dir>/state.json 里，
// 已通过的里程碑会被自动跳过，所以它其实是「从断点继续」而不是「从头再来」。
func runResume(args []string) error {
	fs := flag.NewFlagSet("resume", flag.ExitOnError)
	var c commonFlags
	addCommonFlags(fs, &c)
	runDir := fs.String("run", "", "要续跑的任务产出目录（runs/<id>）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *runDir == "" {
		return fmt.Errorf("必须指定 --run <产出目录>")
	}

	cfg, err := config.Load(c.configPath)
	if err != nil {
		return err
	}
	resolved, err := cfg.Resolve("planner", c.provider, c.model, c.apiKey)
	if err != nil {
		return fmt.Errorf("解析配置失败: %w", err)
	}
	schedResolved, err := resolveSchedulerResolved(cfg, c, resolved)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr,
		&slog.HandlerOptions{Level: parseLevel(c.logLevel)}))
	pro := prompts.New(c.promptsDir)

	sch := scheduler.New(scheduler.Options{
		Config:            cfg,
		Resolved:          resolved,
		SchedulerResolved: schedResolved,
		Prompts:           pro,
		Logger:            logger,
		OutDir:            *runDir,
		SchedulerMode:     c.schedulerMode,
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := sch.Resume(ctx, *runDir)
	if err != nil {
		if st != nil {
			fmt.Fprintf(os.Stderr, "\n现场已保留: %s\n", st.OutDir)
			fmt.Fprintf(os.Stderr, "再次续跑: envgear resume --run %s\n", st.OutDir)
		}
		return err
	}
	if st.Acceptance != nil {
		fmt.Fprintf(os.Stderr, "\n验收状态: %s（%s）\n", st.Acceptance.State, st.Acceptance.Reason)
	}
	if st.Export != nil {
		fmt.Fprintf(os.Stderr, "导出目录: %s\n验证通过: %v\n", st.Export.Dir, st.Export.Verified)
	}
	return nil
}

func runDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	var c commonFlags
	addCommonFlags(fs, &c)
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(c.configPath)
	if err != nil {
		return err
	}
	resolved, err := cfg.Resolve("planner", c.provider, c.model, c.apiKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "警告: planner 配置解析失败: %v\n", err)
	}

	pro := prompts.New(c.promptsDir)
	workDir, _ := os.Getwd()
	staging := filepath.Join(workDir, "runs", ".staging-probe")

	report := preflight.Run(context.Background(), preflight.Options{
		RequireRuntime: c.requireRuntime,
		WorkDir:        workDir,
		StagingDir:     staging,
		ConfigPath:     c.configPath,
		PromptsDir:     c.promptsDir,
		APIHost:        hostOf(resolved),
	})
	fmt.Fprintln(os.Stderr, "环境自检结果:")
	fmt.Fprint(os.Stderr, report.Render())
	if report.HasFailure() {
		return fmt.Errorf("自检存在硬失败项")
	}
	fmt.Fprintln(os.Stderr, "\n提示词清单:")
	for _, n := range pro.Names() {
		fmt.Fprintf(os.Stderr, "  - %s\n", n)
	}
	return nil
}

func hostOf(res *config.Resolved) string {
	if res == nil {
		return ""
	}
	u := res.Provider.BaseURL
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	return u
}

func apiKeyHint(cfg *config.File) string {
	p, ok := cfg.Provider("deepseek")
	if !ok {
		return "服务商对应的 api_key_env"
	}
	if p.APIKeyEnv != "" {
		return p.APIKeyEnv
	}
	return "该服务商的 api_key_env"
}

// resolveSchedulerResolved 解析调度器角色的模型配置。
//
// 没有显式配置 roles.scheduler 时退回 planner 的解析结果：调度器仍然可以工作，
// 只是不再要求额外配置一个角色。pipeline 模式下甚至不需要调度器模型。
func resolveSchedulerResolved(cfg *config.File, c commonFlags, planner *config.Resolved) (*config.Resolved, error) {
	if cfg == nil {
		return planner, nil
	}
	mode := strings.ToLower(strings.TrimSpace(c.schedulerMode))
	if mode == "" {
		mode = cfg.Scheduler.SchedulerMode()
	}
	if mode == "pipeline" || mode == "fixed" {
		return planner, nil
	}
	res, err := cfg.Resolve("scheduler", c.provider, c.model, c.apiKey)
	if err == nil {
		return res, nil
	}
	if planner != nil {
		return planner, nil
	}
	return nil, fmt.Errorf("解析调度器配置失败: %w（可在配置里加 roles.scheduler，或设 scheduler.mode: pipeline）", err)
}

// resolveOutDir 决定任务产物根目录：命令行优先，其次配置 paths.output_dir，最后回退 runs。
func resolveOutDir(flagValue string, cfg *config.File) string {
	if flagValue != "" {
		return flagValue
	}
	if cfg != nil && cfg.Paths.OutputDir != "" {
		return cfg.Paths.OutputDir
	}
	return "runs"
}

func openLogFile(outDir, id string) (*os.File, error) {
	dir := filepath.Join(outDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建产出目录失败: %w", err)
	}
	return os.OpenFile(filepath.Join(dir, "run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
