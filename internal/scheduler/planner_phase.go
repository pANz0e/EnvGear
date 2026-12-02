package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"envgear/internal/agent"
	"envgear/internal/config"
	"envgear/internal/contracts"
	"envgear/internal/llm"
	"envgear/internal/llmlog"
	"envgear/internal/planner"
	"envgear/internal/prompts"
	"envgear/internal/tools"
)

// plannerStageLimit 是计划里检查点数量的硬上限。
//
// 之前是 20，模型很容易把每个小检查都拆成一个 stage，产物又长又难执行。
// 现在默认 8：一个检查点应当是一次「可验证的状态跃迁」，不是一条命令。
const plannerStageLimit = 8

// plannerMaxSteps 是探索步数的硬上限。
//
// 提示词已经要求「10~15 次工具调用」，但实测模型仍会做 40+ 次（反复对比二进制、
// 尝试多个修复变体），把 10 分钟墙钟耗尽后输出不完整 JSON。这里给一个硬上限，
// 到点后用 FinalInstruction 强制它输出计划；详细验证留给执行阶段。
const plannerMaxSteps = 30

// plannerMaxWallClock 是规划器会话的墙钟上限。
//
// 规划器是「探索 + 写指南」，不是把环境修完。30 步工具调用在真实任务里可能
// 拖到 10 分钟，因此这里再加一个 6 分钟硬上限；到点后用无工具修复轮整理计划。
const plannerMaxWallClock = 6 * time.Minute

func plannerWallClock(configured int) time.Duration {
	d := time.Duration(configured) * time.Second
	if d <= 0 || d > plannerMaxWallClock {
		return plannerMaxWallClock
	}
	return d
}

func plannerMaxStepsFor(configured int) int {
	if configured <= 0 || configured > plannerMaxSteps {
		return plannerMaxSteps
	}
	return configured
}

// PlannerPhase 是流水线的第一个阶段：跑规划器，产出计划。
type PlannerPhase struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
	logger   *slog.Logger
	// planFile 非空时直接加载磁盘上的计划，跳过模型调用。
	// 用于反复调执行阶段时省掉重复规划的开销。
	planFile string
	// extraInstruction 是调度器追加给本次规划的要求（由 Orchestrator 临时设置）。
	extraInstruction string
}

// Name 返回阶段名。
func (s *PlannerPhase) Name() string { return "planner" }

// Run 执行规划。
func (s *PlannerPhase) Run(ctx context.Context, st *RunState) error {
	if s.cfg == nil || s.resolved == nil {
		return fmt.Errorf("调度器缺少模型配置")
	}
	if s.planFile != "" {
		return s.loadPlan(st)
	}

	env := s.buildToolEnv(st)
	backend, backendName, fetcher := s.buildRetrievalBackends()

	nativeNote := ""
	if s.resolved.NativeWeb {
		nativeNote = "（服务商已提供原生检索，通常不必调用本工具；仅当原生检索没有返回结果时再用）"
	}
	// 按 profile 装配：规划期只需要「读取外部世界 + 把物料取到暂存区」这一组。
	recon := tools.Assemble(tools.ReconProfile, tools.Options{
		Env:              env,
		SearchBackend:    backend,
		SearchDefaultMax: s.cfg.Tools.WebSearch.MaxResults,
		FetchBackend:     fetcher,
		NativeSearchNote: nativeNote,
		Shell: tools.ShellOptions{
			Enabled:        s.cfg.Tools.AllowShellTools && s.cfg.Tools.Shell.Enabled,
			TimeoutSec:     s.cfg.Tools.Shell.TimeoutSec,
			MaxOutputBytes: s.cfg.Tools.Shell.MaxOutputBytes,
			PreferBash:     s.cfg.Tools.Shell.PreferBash,
		},
		Material: tools.MaterialOptions{
			RequireSHA256:      s.cfg.Tools.Download.SHA256Required,
			GitCloneTimeoutSec: s.cfg.Tools.GitClone.TimeoutS,
			GitCloneDepth:      s.cfg.Tools.GitClone.Depth,
			GitCloneMaxRepoMB:  s.cfg.Tools.GitClone.MaxRepoMB,
		},
	})

	// 上下文阈值按模型窗口推算
	contextChars := s.cfg.ContextCharsFor(s.resolved.Provider)
	if s.resolved.MaxContextChars > 0 {
		contextChars = s.resolved.MaxContextChars // 角色级显式覆盖优先
	}
	st.Log.Info("上下文阈值",
		"chars", contextChars,
		"provider_window_tokens", s.resolved.Provider.ContextWindowTokens)

	// 先建智能体，再把「派生子智能体」工具补进注册表——
	// 子智能体工具需要持有智能体本身，因此注册顺序必须如此。
	ag, err := agent.New(agent.Options{
		Name: "planner",
		// 用日志装饰器包一层：智能体本身不需要知道日志存在。
		Client:          llmlog.Wrap(s.buildClient(), st.LLMLog, "planner"),
		Prompts:         s.prompts,
		Registry:        recon.Registry,
		MaxSteps:        plannerMaxStepsFor(s.resolved.MaxSteps),
		MaxContextChar:  contextChars,
		KeepRecent:      s.cfg.Agent.KeepRecentMsgs,
		MaxRetries:      s.cfg.Agent.RetriesValue(),
		ToolTimeout:     time.Duration(s.cfg.Agent.ToolTimeoutS) * time.Second,
		ToolMaxChars:    s.cfg.Agent.ToolOutputMaxChar,
		ParallelTools:   s.cfg.Agent.ParallelEnabled(),
		Temperature:     floatPtr(s.cfg.Agent.TemperatureValue()),
		NativeWebSearch: s.resolved.NativeWeb,
		MaxWallClock:    plannerWallClock(s.cfg.Agent.MaxWallClockS),
		FinalInstruction: "已达到探索预算。请立即基于已有事实输出完整的计划 JSON；" +
			"不要再调用工具、不要解释、不要代码块围栏。",
		Logger: st.Log,
	})
	if err != nil {
		return fmt.Errorf("创建规划器失败: %w", err)
	}
	if tools.ReconProfile.AllowsSubAgent() {
		recon.Registry.Add(tools.NewSubAgentTool(ag))
	}

	pl := planner.New(ag, s.prompts, st.Log)

	req := planner.Request{
		TaskID:           st.Task.ID,
		RawInput:         st.Task.RawInput,
		WorkspaceDir:     st.WorkspaceDir,
		PocDir:           filepath.Join(st.WorkspaceDir, "poc"),
		StagingDir:       st.StagingDir,
		AllowAutofill:    st.Task.AllowAutofill,
		MaxStages:        plannerStageLimit,
		MaxRepair:        3,
		SearchBackend:    backendName,
		NativeSearch:     s.resolved.NativeWeb,
		ExtraInstruction: strings.TrimSpace(s.extraInstruction),
	}
	if st.Plan != nil {
		// 重规划 / 校验失败后重试：把上一版计划交给它，避免从零重新探索。
		if raw, err := json.MarshalIndent(st.Plan, "", " "); err == nil {
			prev := string(raw)
			if len(prev) > 30000 {
				prev = prev[:30000] + "\n...（上一版计划已截断）"
			}
			req.PreviousPlan = prev
		}
	}
	if req.MaxStages > plannerStageLimit {
		req.MaxStages = plannerStageLimit
	}
	// 纯代码校验管不到磁盘：物料的 local_path 必须真的存在，否则控制面挂载时会失败。
	req.ExtraCheck = func(p *contracts.Plan) []string {
		var problems []string
		for _, m := range p.Guide.Mounts {
			if m.LocalPath == "" {
				continue
			}
			if _, err := os.Stat(m.LocalPath); err != nil {
				problems = append(problems,
					fmt.Sprintf("物料 %q 的 local_path 在磁盘上不存在: %s。"+
						"如果这份物料其实没取到，就不要写进 mounts，改为让容器用包管理器安装"+
						"（pin.from 写 apt:/pypi/npm/go）", m.Name, m.LocalPath))
			}
		}
		return problems
	}

	res, err := pl.Plan(ctx, req)
	if err != nil {
		// 即使失败也把已有的原始输出存下来，便于排查。
		if res != nil {
			_ = writeText(filepath.Join(st.OutDir, "planner_raw.txt"), res.RawAnswer)
		}
		return err
	}

	st.Plan = res.Plan
	st.Decision = res.Plan.Decision
	for _, w := range res.Report.Warnings() {
		st.PlanWarnings = append(st.PlanWarnings, w.String())
	}

	if err := s.writeArtifacts(st, res); err != nil {
		st.Log.Warn("写产物失败", "err", err)
	}

	if res.Report.HasError() {
		return fmt.Errorf("计划仍有 %d 项硬拒绝问题，无法进入执行阶段:\n%s",
			len(res.Report.Errors()), res.Report.Render())
	}
	if res.Plan.Decision == "need_info" {
		st.Log.Warn("规划器要求补充信息，流水线在此停住")
		fmt.Fprintln(os.Stderr, "\n需要人工补充的信息：")
		for _, q := range res.Plan.OpenQuestions {
			fmt.Fprintf(os.Stderr, "  - %s\n", q)
		}
	}
	return nil
}

// loadPlan 从磁盘加载一份已有计划，跳过模型调用。
func (s *PlannerPhase) loadPlan(st *RunState) error {
	raw, err := os.ReadFile(s.planFile)
	if err != nil {
		return fmt.Errorf("读取计划文件失败: %w", err)
	}
	var plan contracts.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return fmt.Errorf("解析计划文件失败: %w", err)
	}
	contracts.Normalize(&plan)
	report := contracts.Validate(&plan)
	st.Plan = &plan
	st.Decision = plan.Decision
	for _, w := range report.Warnings() {
		st.PlanWarnings = append(st.PlanWarnings, w.String())
	}
	if report.HasError() {
		return fmt.Errorf("计划文件未通过校验:\n%s", report.Render())
	}
	st.Log.Info("已从磁盘加载计划（跳过模型规划）",
		"file", s.planFile,
		"stages", len(plan.Guide.Stages),
		"containers", len(plan.Guide.Containers))
	return nil
}

func (s *PlannerPhase) buildClient() llm.Client {
	return newLLMClient(s.cfg, s.resolved)
}

func (s *PlannerPhase) buildToolEnv(st *RunState) *tools.Env {
	// 规划器的工作根目录 = 任务工作目录。
	//
	// 它既能读写 workspace 里的东西（源码/POC/下载物），又能**只读**访问
	// 工作目录之外的绝对路径——用户会在自然语言里直接给出源码位置，
	// 规划器必须能去确认那个路径。
	root := st.WorkspaceDir
	if root == "" {
		root = st.OutDir
	}
	wt := s.cfg.Tools
	return &tools.Env{
		RootDir:      root,
		StagingDir:   st.StagingDir,
		AllowShell:   wt.AllowShellTools,
		AllowAbsRead: true,
		HTTP:         newHTTPClient(wt.WebFetch.MaxRedirects, wt.WebFetch.TimeoutS),
		DownloadHTTP: newHTTPClient(wt.WebFetch.MaxRedirects, wt.Download.TimeoutS),
		Limits: tools.Limits{
			MaxFetchBytes:      wt.WebFetch.MaxBytes,
			MaxTotalFetchBytes: wt.WebFetch.MaxTotalBytes,
			MaxDownloadBytes:   wt.Download.MaxBytes,
			MaxReadBytes:       wt.FS.ReadMaxBytes,
			MaxListItems:       wt.FS.ListMaxItems,
			GrepMaxHits:        wt.FS.GrepMaxHits,
			GrepMaxFileBytes:   int64(wt.FS.GrepMaxFileM) << 20,
			MaxRedirects:       wt.WebFetch.MaxRedirects,
			UserAgent:          wt.WebFetch.UserAgent,
			DenyPrivate:        wt.WebFetch.DenyPrivateEnabled(),
		},
	}
}

func newHTTPClient(maxRedirects, timeoutSec int) *http.Client {
	if maxRedirects <= 0 {
		maxRedirects = 5
	}
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	return &http.Client{
		Timeout: time.Duration(timeoutSec) * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("重定向超过 %d 次", maxRedirects)
			}
			return nil
		},
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout: 15 * time.Second,
			// 关键：外网被中间设备挂住时，TCP 能连上但响应头永远不来。
			// 没有这个超时，一次下载会白等满整个 Client.Timeout。
			ResponseHeaderTimeout: 25 * time.Second,
			ExpectContinueTimeout: 2 * time.Second,
		},
	}
}

// buildRetrievalBackends 决定 web_search / web_fetch 用哪个后端。
//
// 优先级：
//  1. 服务商原生检索（server_tool，目前只有 GLM 形状）——模型在服务端检索，我们看不到过程；
//  2. 服务商 Search / Fetch 接口——我们这侧执行的函数工具，可控可计数；
//  3. 自建后端（SearXNG / DuckDuckGo）+ 本地 HTTP 抓取。
//
// 返回值里的 backendName 会写进计划的 recon_summary，用于解释「这份计划建立在哪条检索通道上」。
func (s *PlannerPhase) buildRetrievalBackends() (tools.SearchBackend, string, tools.Fetcher) {
	ret, retFetcher, _ := s.buildRetrievalClient()

	if s.resolved.NativeWeb {
		// 服务端工具优先。自建后端只有在 allow_builtin_web_search 时才注册，
		// 否则模型无从显式检索（这正是关掉它的用意）。
		var backend tools.SearchBackend
		if s.resolved.BuiltinWeb {
			backend, _ = s.buildSearchBackend()
		}
		if ret != nil && backend != nil {
			// 原生检索在服务商侧，我们看不到过程；这里挂上可审计的后端作为显式通道。
			backend = ret
		}
		return backend, "native", retFetcher
	}

	// 自建检索（SearXNG / DuckDuckGo）永远作为保底：
	// 服务商检索挂了、超时了、或干脆返回空，都还能拿到一份结果。
	var builtin tools.SearchBackend
	if s.resolved.BuiltinWeb {
		builtin, _ = s.buildSearchBackend()
	}

	if ret != nil {
		backend := tools.WithFallback(ret, builtin)
		return backend, backendName(backend), retFetcher
	}
	if builtin == nil {
		return nil, "none", retFetcher
	}
	return builtin, builtin.Name(), retFetcher
}

// backendName 安全地取后端名（backend 可能为空）。
func backendName(b tools.SearchBackend) string {
	if b == nil {
		return "none"
	}
	return b.Name()
}

// buildRetrievalClient 按配置构造服务商检索客户端。
//
// 密钥解析是一次踩过的坑：之前这里直接调 p.ResolveAPIKey()，它只看配置文件与
// 环境变量，**看不到命令行 --api-key**。于是「用 --api-key 跑任务」时检索会静默
// 退化成自建后端（实测某次任务里两次 web_search 全部落到 duckduckgo 并超时）。
// 现在优先用 resolved.APIKey（它已经合并了命令行覆盖），只有在 provider 与当前
// 角色解析出的 provider 不一致时才回退到配置解析。
//
// 检索能力缺失不该让整次规划失败：任何一步失败都返回 nil，由上层回退到自建后端。
func (s *PlannerPhase) buildRetrievalClient() (tools.SearchBackend, tools.Fetcher, string) {
	rc := s.cfg.Tools.Retrieval
	if rc.Provider == "" {
		return nil, nil, "none"
	}
	p, ok := s.cfg.Provider(rc.Provider)
	if !ok {
		s.warn("tools.retrieval.provider 指向的 provider 不存在，回退到自建检索", "provider", rc.Provider)
		return nil, nil, "none"
	}

	key := s.retrievalAPIKey(p)
	if key == "" {
		s.warn("检索接口缺少可用密钥，回退到自建检索", "provider", p.Name)
		return nil, nil, "none"
	}

	model := strings.TrimSpace(rc.Model)
	if model == "" {
		model = p.Model
	}
	// 命令行的 --model 也要作用于检索：内置工具是绑定在模型上的，
	// 用 --model 换了模型却仍拿旧模型名检索，会直接报「模型不存在」。
	if s.resolved != nil && s.resolved.Provider.Name == p.Name && strings.TrimSpace(s.resolved.Model) != "" {
		model = s.resolved.Model
	}
	kind := tools.ResolveKind(rc.Kind, p.Name, p.BaseURL)

	backend, fetcher, err := tools.NewRetriever(tools.RetrievalOptions{
		Kind:        kind,
		Provider:    p.Name,
		BaseURL:     p.BaseURL,
		APIKey:      key,
		Model:       model,
		Count:       rc.SearchCount,
		NeedContent: rc.SearchNeedContent,
		UserAgent:   s.cfg.Tools.WebFetch.UserAgent,
		HTTP:        newHTTPClient(3, 120),
	})
	if err != nil {
		s.warn("构造检索后端失败，回退到自建检索", "provider", p.Name, "kind", kind, "err", err)
		return nil, nil, "none"
	}
	if backend == nil {
		return nil, nil, "none"
	}

	// 抓取是否交给服务商由 use_for_fetch 决定；关掉时 fetcher 为 nil，
	// FetchTool 会自己回退到本地 HTTP 抓取。
	var useFetcher tools.Fetcher
	if rc.FetchEnabled() {
		useFetcher = fetcher
	}
	s.info("检索后端就绪", "kind", kind, "backend", backend.Name(), "model", model, "fetch", useFetcher != nil)
	return backend, useFetcher, backend.Name()
}

// retrievalAPIKey 解析检索接口要用的密钥，命令行覆盖优先。
func (s *PlannerPhase) retrievalAPIKey(p *config.Provider) string {
	if s.resolved != nil && s.resolved.Provider.Name == p.Name {
		if k := strings.TrimSpace(s.resolved.APIKey); k != "" {
			return k
		}
	}
	k, err := p.ResolveAPIKey()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(k)
}

// buildSearchBackend 选择自带检索后端。
//
// 服务商原生检索在 llm 层生效（请求里带上服务端工具），
// 这里的后端是「模型主动调用 web_search 工具」时的实现，
// 同时也是原生检索不可用时的降级通道。
func (s *PlannerPhase) buildSearchBackend() (tools.SearchBackend, string) {
	ws := s.cfg.Tools.WebSearch
	httpClient := newHTTPClient(5, ws.TimeoutS)

	var backend tools.SearchBackend
	switch strings.ToLower(ws.BuiltinBackend) {
	case "searxng":
		if ws.BaseURL == "" {
			s.warn("配置了 searxng 但 base_url 为空，检索后端不可用")
		} else {
			backend = &tools.SearXNGBackend{BaseURL: ws.BaseURL, HTTP: httpClient}
		}
	case "duckduckgo", "":
		backend = &tools.DuckDuckGoBackend{HTTP: httpClient}
	case "none":
		// 明确禁用自带检索
	default:
		s.warn("未知的检索后端，按 duckduckgo 处理", "backend", ws.BuiltinBackend)
		backend = &tools.DuckDuckGoBackend{HTTP: httpClient}
	}

	name := "none"
	if backend != nil {
		name = backend.Name()
	}
	if s.resolved.NativeWeb {
		name = "native"
	}
	return backend, name
}

// info 写一条普通日志（PlannerPhase 的日志器可能为空）。
func (s *PlannerPhase) info(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Info(msg, args...)
	}
}

func (s *PlannerPhase) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

func floatPtr(v float64) *float64 { return &v }

// -----------------------------------------------------------------------------
// 产物落盘
// -----------------------------------------------------------------------------

// writeArtifacts 落盘规划产物。
//
// planner 的会话与工具调用放在 <任务>/planner/ 下，**与 worker 的 workers/ 严格分开**：
// 两边的 transcript 与 tool_calls 用途不同，混在一个目录里没法排查。
func (s *PlannerPhase) writeArtifacts(st *RunState, res *planner.Result) error {
	dir := st.OutDir
	plannerDir := filepath.Join(dir, "planner")
	if err := os.MkdirAll(plannerDir, 0o755); err != nil {
		return err
	}

	if err := writeJSON(filepath.Join(dir, "input.json"), st.Task); err != nil {
		return err
	}
	if err := writePlanFiles(dir, res.Plan); err != nil {
		return err
	}
	if res.RunResult != nil {
		if err := writeJSON(filepath.Join(plannerDir, "transcript.json"), res.RunResult.Messages); err != nil {
			return err
		}
		if err := writeToolCalls(filepath.Join(plannerDir, "tool_calls.jsonl"), res.RunResult.ToolRecords); err != nil {
			return err
		}
	}
	if err := writeText(filepath.Join(plannerDir, "raw.txt"), res.RawAnswer); err != nil {
		return err
	}
	return nil
}

// WriteReport 写人类可读的汇总报告。
//
// 刻意保持简短：完整计划在 plan.json / plan.yaml，完整过程在 planner/ workers/ llm/。
// summary.md 只回答「任务是什么、环境有哪些、每个检查点什么状态、交付是否验证」，
// 不再把设计说明、假设、逐条探针全部抄一遍。
func WriteReport(st *RunState) error {
	if st == nil || st.OutDir == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString("# 任务摘要\n\n")
	if st.Task != nil {
		fmt.Fprintf(&b, "- 任务标识：%s\n", st.Task.ID)
	}
	if st.Plan != nil {
		g := &st.Plan.Guide
		fmt.Fprintf(&b, "- 计划：%s（第 %d 版）\n", st.Plan.PlanID, st.Plan.Revision)
		fmt.Fprintf(&b, "- 类型：%s\n", g.Task.Kind)
		fmt.Fprintf(&b, "- 决策：%s\n", st.Plan.Decision)
		if g.Task.Summary != "" {
			fmt.Fprintf(&b, "- 目标：%s\n", g.Task.Summary)
		}
		if len(g.Task.FrozenPaths) > 0 {
			fmt.Fprintf(&b, "- 冻结路径：%s\n", strings.Join(g.Task.FrozenPaths, ", "))
		}
	} else {
		b.WriteString("- 计划：未能产出\n")
	}

	if st.Plan != nil {
		g := &st.Plan.Guide
		b.WriteString("\n## 环境\n\n")
		for _, c := range g.Containers {
			fmt.Fprintf(&b, "- `%s`：`%s`（%s）\n", c.Name, c.Image, c.Role)
		}
		if len(g.Mounts) > 0 {
			b.WriteString("\n物料：\n")
			for _, m := range g.Mounts {
				ext := ""
				if m.External {
					ext = "，外部提供（不 COPY）"
				}
				fmt.Fprintf(&b, "- `%s` → %s:%s%s\n", m.Name, m.Container, m.To, ext)
			}
		}

		b.WriteString("\n## 检查点\n\n")
		b.WriteString("| 检查点 | 容器 | 阶段 | 状态 | 目标 |\n|---|---|---|---|---|\n")
		for _, s := range g.Stages {
			state := "待执行"
			if st.Graph != nil {
				if n, ok := st.Graph.Node(s.ID); ok && n != nil {
					state = n.State.String()
				}
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n",
				s.ID, s.Container, s.Phase, state, oneLine(s.Goal, 120))
		}
		if st.Graph != nil {
			done, total := st.Graph.Progress()
			fmt.Fprintf(&b, "\n完成度：%d/%d\n", done, total)
			for _, n := range st.Graph.Nodes() {
				if n.State.Satisfied() || n.LastReport == "" {
					continue
				}
				fmt.Fprintf(&b, "- **%s 未通过**：%s\n", n.Stage.ID, oneLine(n.LastReport, 300))
			}
		}

		b.WriteString("\n## 验收\n\n")
		if st.Acceptance == nil {
			b.WriteString("- 尚未执行\n")
		} else {
			fmt.Fprintf(&b, "- 状态：**%s**\n", st.Acceptance.State)
			fmt.Fprintf(&b, "- 理由：%s\n", oneLine(st.Acceptance.Reason, 300))
			fmt.Fprintf(&b, "- 命令：`%s` @ %s\n", oneLine(g.Acceptance.Cmd, 300), g.Acceptance.RunIn)
			fmt.Fprintf(&b, "- 期望：%s\n", expectText(g.Acceptance.Expect))
			if len(st.Acceptance.Probes) > 0 && st.Acceptance.Probes[0].Observed != "" {
				fmt.Fprintf(&b, "- 实测：%s\n", oneLine(st.Acceptance.Probes[0].Observed, 500))
			}
		}

		b.WriteString("\n## 交付\n\n")
		if st.Export == nil {
			b.WriteString("- 尚未导出\n")
		} else {
			fmt.Fprintf(&b, "- 目录：`%s`\n", st.Export.Dir)
			fmt.Fprintf(&b, "- 单容器：%v\n", st.Export.Single)
			fmt.Fprintf(&b, "- 导出验证：%v\n", st.Export.Verified)
			if st.Export.AnswerDir != "" {
				fmt.Fprintf(&b, "- 比赛交付：`%s`\n", st.Export.AnswerDir)
			}
			if st.Export.AnswerZip != "" {
				fmt.Fprintf(&b, "- answer.zip：`%s`\n", st.Export.AnswerZip)
			}
			if st.Export.Failure != "" {
				fmt.Fprintf(&b, "- 失败原因：%s\n", oneLine(st.Export.Failure, 400))
			}
		}

		if st.Plan.DecisionReason != "" {
			b.WriteString("\n## 诊断结论\n\n")
			b.WriteString(st.Plan.DecisionReason)
			b.WriteString("\n")
		}
		if st.Replans > 0 {
			fmt.Fprintf(&b, "\n重规划：%d 次\n", st.Replans)
		}
	}

	if len(st.PlanWarnings) > 0 {
		b.WriteString("\n## 警告\n\n")
		for _, w := range st.PlanWarnings {
			fmt.Fprintf(&b, "- %s\n", w)
		}
	}
	return writeText(filepath.Join(st.OutDir, "summary.md"), b.String())
}

// writeReportVerbose 是旧版的完整报告，保留给需要逐条探针的场景（当前未使用）。
func writeReportVerbose(st *RunState) error {
	if st == nil || st.OutDir == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString("# 规划结果\n\n")
	b.WriteString(fmt.Sprintf("- 任务标识：%s\n", st.Task.ID))
	if st.Plan != nil {
		g := &st.Plan.Guide
		if st.Plan.PlanID != "" {
			b.WriteString(fmt.Sprintf("- 计划标识：%s（第 %d 版）\n", st.Plan.PlanID, st.Plan.Revision))
		}
		if summary := strings.TrimSpace(g.Task.Summary); summary != "" {
			b.WriteString(fmt.Sprintf("- 任务摘要：%s\n", summary))
		}
		b.WriteString(fmt.Sprintf("- 任务类型：%s\n", g.Task.Kind))
		if g.Task.CVE != nil {
			b.WriteString(fmt.Sprintf("- 漏洞：%s（%s %s）\n",
				g.Task.CVE.ID, g.Task.CVE.Component, g.Task.CVE.VulnerableVersion))
		}
		if p := g.Task.Project; p != nil {
			if p.RunHint != "" {
				b.WriteString(fmt.Sprintf("- 运行方式：%s\n", p.RunHint))
			}
			if p.Language != "" {
				b.WriteString(fmt.Sprintf("- 语言/构建：%s / %s\n", p.Language, p.BuildSystem))
			}
		}
		b.WriteString(fmt.Sprintf("- 处置建议：%s\n", st.Plan.Decision))
		if st.Plan.DecisionReason != "" {
			b.WriteString(fmt.Sprintf("- 理由：%s\n", st.Plan.DecisionReason))
		}
		b.WriteString(fmt.Sprintf("- 置信度：%.2f\n", st.Plan.Confidence))
		b.WriteString(fmt.Sprintf("- 容器数：%d，物料数：%d，里程碑数：%d\n",
			len(g.Containers), len(g.Mounts), len(g.Stages)))
		rs := st.Plan.Recon
		b.WriteString(fmt.Sprintf("- 侦察：工具调用 %d 次，检索后端 %s（%d 次查询），抓取 %d 个地址，取得物料 %d 份\n",
			rs.ToolCalls, rs.SearchBackend, rs.SearchQueries, rs.URLsFetched, rs.MaterialsFetched))
	} else {
		b.WriteString("- 计划：未能产出\n")
	}

	if st.Plan != nil {
		b.WriteString("\n## 容器\n\n")
		for _, t := range st.Plan.Guide.Containers {
			b.WriteString(fmt.Sprintf("- `%s`（%s）镜像 `%s`\n", t.Name, t.Role, t.Image))
		}
		if len(st.Plan.Guide.Mounts) > 0 {
			b.WriteString("\n## 物料\n\n")
			for _, m := range st.Plan.Guide.Mounts {
				mode := "只读"
				if !m.IsReadonly() {
					mode = "可写"
				}
				b.WriteString(fmt.Sprintf("- `%s`（%s）→ %s:%s（%s）\n",
					m.Name, m.Origin, m.Container, m.To, mode))
			}
		}
		b.WriteString("\n## 里程碑\n\n")
		for _, sg := range st.Plan.Guide.Stages {
			b.WriteString(fmt.Sprintf("### %s → %s\n\n", sg.ID, sg.Container))
			b.WriteString(fmt.Sprintf("- 目标：%s\n", sg.Goal))
			b.WriteString(fmt.Sprintf("- 阶段：%s\n", sg.Phase))
			b.WriteString("- 探针：\n")
			for _, pr := range sg.Check {
				b.WriteString(fmt.Sprintf("  - `%s` → %s\n", pr.Cmd, expectText(pr.Expect)))
			}
			if len(sg.MustNot) > 0 {
				b.WriteString("- 约束：\n")
				for _, c := range sg.MustNot {
					b.WriteString(fmt.Sprintf("  - %s\n", c))
				}
			}
			b.WriteString("\n")
		}

		// 执行完之后才有图状态；把每个节点的最终状态与快照落进报告。
		if st.Graph != nil {
			done, total := st.Graph.Progress()
			b.WriteString("\n## 执行结果\n\n")
			b.WriteString(fmt.Sprintf("- 已完成：%d/%d\n\n", done, total))
			b.WriteString("| 里程碑 | 容器 | 状态 | 轮次 | 快照 |\n|---|---|---|---|---|\n")
			for _, n := range st.Graph.Nodes() {
				b.WriteString(fmt.Sprintf("| %s | %s | %s | %d | %s |\n",
					n.Stage.ID, n.Stage.Container, n.State, n.Round, orDash(n.Snapshot)))
			}
			if failed := st.Graph.ByState(contracts.NodeBlocked); len(failed) > 0 {
				b.WriteString(fmt.Sprintf("\n未完成（被阻塞）：%s\n", strings.Join(failed, ", ")))
			}
			b.WriteString("\n")
		}

		// 构建配方：翻译 Dockerfile 的输入。
		if st.Recipe != nil {
			entries := st.Recipe.Entries()
			if len(entries) > 0 {
				b.WriteString("\n## 构建配方\n\n")
				b.WriteString(fmt.Sprintf("共 %d 条成功命令（按容器/stage 顺序）：\n\n", len(entries)))
				for _, e := range entries {
					b.WriteString(fmt.Sprintf("- [%s/%s/%s] `%s`\n", e.Container, e.Stage, e.Phase, e.Command))
				}
			}
		}

		acc := st.Plan.Guide.Acceptance
		b.WriteString("\n## 验收标准（计划声明）\n\n")
		b.WriteString(fmt.Sprintf("- 类型：%s\n", acc.Kind))
		b.WriteString(fmt.Sprintf("- 执行：`%s` @ %s\n", acc.Cmd, acc.RunIn))
		b.WriteString(fmt.Sprintf("- 期望：%s\n", expectText(acc.Expect)))
		if acc.NegativeOnImage != "" {
			b.WriteString(fmt.Sprintf("- 反向验证镜像：%s\n", acc.NegativeOnImage))
		}

		// 任务级验收的实际结论：这是「任务是否完成」的唯一信号。
		if st.Acceptance != nil {
			b.WriteString("\n## 任务级验收结论\n\n")
			b.WriteString(fmt.Sprintf("- 状态：**%s**\n", st.Acceptance.State))
			b.WriteString(fmt.Sprintf("- 理由：%s\n", st.Acceptance.Reason))
			for _, pr := range st.Acceptance.Probes {
				state := "通过"
				if !pr.Passed {
					state = "未通过"
				}
				b.WriteString(fmt.Sprintf("- `%s` → %s（退出码 %d）\n", pr.Cmd, state, pr.ExitCode))
				if pr.Observed != "" {
					b.WriteString(fmt.Sprintf("  - 实测：%s\n", oneLine(pr.Observed, 300)))
				}
			}
			if st.Acceptance.Diagnosis != "" {
				b.WriteString("\n### 归因说明（模型给出，仅供参考）\n\n")
				b.WriteString(st.Acceptance.Diagnosis)
				b.WriteString("\n")
			}
		}

		if st.Replans > 0 {
			b.WriteString(fmt.Sprintf("\n## 重规划\n\n- 共发生 %d 次局部重规划（失败 stage + 下游子图）\n", st.Replans))
		}

		// 导出产物与导出验证。
		if st.Export != nil {
			ex := st.Export
			b.WriteString("\n## 导出产物\n\n")
			b.WriteString(fmt.Sprintf("- 目录：`%s`\n", ex.Dir))
			b.WriteString(fmt.Sprintf("- compose：`%s`\n", ex.ComposeFile))
			for _, p := range ex.Plans {
				b.WriteString(fmt.Sprintf("- **%s**：构建命令 %d 条 / 运行阶段命令 %d 条 / 物料 %d 份\n",
					p.Container, len(p.Build), len(p.Runtime), len(p.Materials)))
			}
			b.WriteString(fmt.Sprintf("- 导出验证：构建 %v，启动 %v，验收通过 %v\n",
				ex.BuildLog != "", ex.Started, ex.Verified))
			if ex.Failure != "" {
				b.WriteString(fmt.Sprintf("- 失败原因：%s\n", ex.Failure))
			}
		}

		if len(st.Plan.DesignNotes) > 0 {
			b.WriteString("\n## 设计理由\n\n")
			for _, tr := range st.Plan.DesignNotes {
				b.WriteString(fmt.Sprintf("- **%s**：%s\n", tr.Stage, tr.Why))
			}
		}

		if len(st.Plan.Assumptions) > 0 {
			b.WriteString("\n## 假设\n\n")
			for _, a := range st.Plan.Assumptions {
				b.WriteString(fmt.Sprintf("- **%s**\n  - 依据：%s\n  - 如果错了：%s\n",
					a.What, a.Why, a.IfWrong))
			}
		}
		if len(st.Plan.OpenQuestions) > 0 {
			b.WriteString("\n## 待补充信息\n\n")
			for _, q := range st.Plan.OpenQuestions {
				b.WriteString(fmt.Sprintf("- %s\n", q))
			}
		}
	}

	if len(st.PlanWarnings) > 0 {
		b.WriteString("\n## 警告\n\n")
		for _, w := range st.PlanWarnings {
			b.WriteString(fmt.Sprintf("- %s\n", w))
		}
	}
	return writeText(filepath.Join(st.OutDir, "summary.md"), b.String())
}

func expectText(e contracts.Expect) string {
	var parts []string
	if e.ExitCode != nil {
		parts = append(parts, fmt.Sprintf("exit_code=%d", *e.ExitCode))
	}
	if e.StdoutMatches != "" {
		parts = append(parts, fmt.Sprintf("stdout 匹配 /%s/", e.StdoutMatches))
	}
	if e.StdoutEquals != "" {
		parts = append(parts, fmt.Sprintf("stdout == %q", e.StdoutEquals))
	}
	if e.NotTriggered != nil {
		parts = append(parts, fmt.Sprintf("not_triggered=%v", *e.NotTriggered))
	}
	if len(parts) == 0 {
		return "（未给出期望值）"
	}
	return strings.Join(parts, "，")
}

func shortSHA(s string) string {
	if s == "" {
		return "(未提供)"
	}
	if len(s) > 16 {
		return s[:16] + "…"
	}
	return s
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeText(path, string(raw)+"\n")
}

func writeText(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func writeToolCalls(path string, records []agent.ToolRecord) error {
	var b strings.Builder
	for _, r := range records {
		line, err := json.Marshal(map[string]any{
			"step":     r.Step,
			"tool":     r.Name,
			"args":     r.Args,
			"error":    r.Error,
			"output":   r.Output,
			"duration": r.Duration.String(),
		})
		if err != nil {
			continue
		}
		b.Write(line)
		b.WriteString("\n")
	}
	return writeText(path, b.String())
}
