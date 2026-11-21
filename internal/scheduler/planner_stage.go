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

	"gopkg.in/yaml.v3"

	"envgear/internal/agent"
	"envgear/internal/config"
	"envgear/internal/contracts"
	"envgear/internal/llm"
	"envgear/internal/planner"
	"envgear/internal/prompts"
	"envgear/internal/tools"
)

// PlannerStage 是流水线的第一个阶段：跑规划器，产出计划。
type PlannerStage struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
	logger   *slog.Logger
}

// Name 返回阶段名。
func (s *PlannerStage) Name() string { return "planner" }

// Run 执行规划。
func (s *PlannerStage) Run(ctx context.Context, st *RunState) error {
	if s.cfg == nil || s.resolved == nil {
		return fmt.Errorf("调度器缺少模型配置")
	}

	env := s.buildToolEnv(st)
	backend, backendName := s.buildSearchBackend()

	nativeNote := ""
	if s.resolved.NativeWeb {
		nativeNote = "（服务商已提供原生检索，通常不必调用本工具；仅当原生检索没有返回结果时再用）"
	}
	recon := tools.NewReconRegistry(tools.ReconOptions{
		Env:              env,
		SearchBackend:    backend,
		NativeSearchNote: nativeNote,
	})

	// 先建智能体，再把「派生子智能体」工具补进注册表——
	// 子智能体工具需要持有智能体本身，因此注册顺序必须如此。
	ag, err := agent.New(agent.Options{
		Name:            "planner",
		Client:          s.buildClient(),
		Prompts:         s.prompts,
		Registry:        recon.Registry,
		MaxSteps:        s.resolved.MaxSteps,
		MaxContextChar:  s.cfg.Agent.MaxContextChars,
		KeepRecent:      s.cfg.Agent.KeepRecentMsgs,
		MaxRetries:      s.cfg.Agent.MaxRetries,
		ToolTimeout:     time.Duration(s.cfg.Agent.ToolTimeoutS) * time.Second,
		ToolMaxChars:    s.cfg.Agent.ToolOutputMaxChar,
		ParallelTools:   s.cfg.Agent.ParallelToolCalls,
		Temperature:     s.cfg.Agent.Temperature,
		NativeWebSearch: s.resolved.NativeWeb,
		MaxWallClock:    time.Duration(s.cfg.Agent.MaxWallClockS) * time.Second,
		Logger:          st.Log,
	})
	if err != nil {
		return fmt.Errorf("创建规划器失败: %w", err)
	}
	recon.Registry.Add(tools.NewSubAgentTool(ag))

	pl := planner.New(ag, s.prompts, st.Log)

	req := planner.Request{
		TaskID:        st.Task.ID,
		RawInput:      st.Task.RawInput,
		SourceDir:     st.Task.SourceDir,
		StagingDir:    st.StagingDir,
		AllowAutofill: st.Task.AllowAutofill,
		MaxStages:     20,
		MaxRepair:     1,
		SearchBackend: backendName,
		NativeSearch:  s.resolved.NativeWeb,
	}
	if req.MaxStages > 20 {
		req.MaxStages = 20
	}
	// 纯代码校验管不到磁盘：物料的 staging_path 必须真的存在，否则控制面挂载时会失败。
	req.ExtraCheck = func(p *contracts.Plan) []string {
		var problems []string
		for _, m := range p.Guide.Materials {
			sp := m.StagingPath
			if sp == "" {
				continue
			}
			if _, err := os.Stat(sp); err != nil {
				problems = append(problems,
					fmt.Sprintf("物料 %q 的 staging_path 在磁盘上不存在: %s。"+
						"如果这份物料其实没取到，就不要写进 materials，改为让容器用包管理器安装"+
						"（version_pin.source 写 apt:/pypi/npm/go）", m.Name, sp))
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

func (s *PlannerStage) buildClient() llm.Client {
	p := s.resolved.Provider
	return llm.NewOpenAI(llm.OpenAIOptions{
		Name:               p.Name,
		BaseURL:            p.BaseURL,
		APIKey:             s.resolved.APIKey,
		Model:              s.resolved.Model,
		Timeout:            time.Duration(p.TimeoutS) * time.Second,
		NativeWebSearch:    s.resolved.NativeWeb,
		ReturnsPageContent: p.Caps.WebSearch.ReturnsPageContent,
		UserAgent:          s.cfg.Tools.WebFetch.UserAgent,
	})
}

func (s *PlannerStage) buildToolEnv(st *RunState) *tools.Env {
	root := st.Task.SourceDir
	if root == "" {
		root = st.OutDir
	}
	wt := s.cfg.Tools
	return &tools.Env{
		RootDir:      root,
		StagingDir:   st.StagingDir,
		AllowShell:   wt.AllowShellTools,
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
			DenyPrivate:        wt.WebFetch.DenyPrivate,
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

// buildSearchBackend 选择自带检索后端。
//
// 服务商原生检索在 llm 层生效（请求里带上服务端工具），
// 这里的后端是「模型主动调用 web_search 工具」时的实现，
// 同时也是原生检索不可用时的降级通道。
func (s *PlannerStage) buildSearchBackend() (tools.SearchBackend, string) {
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

func (s *PlannerStage) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

// -----------------------------------------------------------------------------
// 产物落盘
// -----------------------------------------------------------------------------

func (s *PlannerStage) writeArtifacts(st *RunState, res *planner.Result) error {
	dir := st.OutDir

	if err := writeJSON(filepath.Join(dir, "input.json"), st.Task); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, "plan.json"), res.Plan); err != nil {
		return err
	}
	if raw, err := yaml.Marshal(res.Plan); err == nil {
		if err := writeText(filepath.Join(dir, "plan.yaml"), string(raw)); err != nil {
			return err
		}
	}
	if res.RunResult != nil {
		if err := writeJSON(filepath.Join(dir, "transcript.json"), res.RunResult.Messages); err != nil {
			return err
		}
		if err := writeToolCalls(filepath.Join(dir, "tool_calls.jsonl"), res.RunResult.ToolRecords); err != nil {
			return err
		}
	}
	if err := writeText(filepath.Join(dir, "planner_raw.txt"), res.RawAnswer); err != nil {
		return err
	}
	return nil
}

// WriteReport 写人类可读的汇总报告。
func WriteReport(st *RunState) error {
	if st == nil || st.OutDir == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString("# 规划结果\n\n")
	b.WriteString(fmt.Sprintf("- 任务标识：%s\n", st.Task.ID))
	if st.Plan != nil {
		b.WriteString(fmt.Sprintf("- 处置建议：%s\n", st.Plan.Decision))
		if st.Plan.DecisionReason != "" {
			b.WriteString(fmt.Sprintf("- 理由：%s\n", st.Plan.DecisionReason))
		}
		b.WriteString(fmt.Sprintf("- 置信度：%.2f\n", st.Plan.Confidence))
		b.WriteString(fmt.Sprintf("- 容器数：%d，物料数：%d，里程碑数：%d\n",
			len(st.Plan.Guide.Targets), len(st.Plan.Guide.Materials), len(st.Plan.Guide.Stages)))
		rs := st.Plan.ReconSummary
		b.WriteString(fmt.Sprintf("- 侦察：工具调用 %d 次，检索后端 %s（%d 次查询），抓取 %d 个地址，取得物料 %d 份\n",
			rs.ToolCalls, rs.SearchBackend, rs.SearchQueries, rs.URLsFetched, rs.MaterialsFetched))
	} else {
		b.WriteString("- 计划：未能产出\n")
	}

	if st.Plan != nil {
		b.WriteString("\n## 容器\n\n")
		for _, t := range st.Plan.Guide.Targets {
			b.WriteString(fmt.Sprintf("- `%s`（%s）镜像 `%s`\n", t.Name, t.Role, t.Image))
		}
		if len(st.Plan.Guide.Materials) > 0 {
			b.WriteString("\n## 物料\n\n")
			for _, m := range st.Plan.Guide.Materials {
				mounts := make([]string, 0, len(m.Expose))
				for _, e := range m.Expose {
					mounts = append(mounts, fmt.Sprintf("%s→%s", e.Target, e.To))
				}
				b.WriteString(fmt.Sprintf("- `%s`（%s）:%s，sha256=%s\n",
					m.Name, m.Kind, strings.Join(mounts, " "), shortSHA(m.SHA256)))
				if m.Origin.URL != "" {
					b.WriteString(fmt.Sprintf("  - 来源：%s\n", m.Origin.URL))
				}
			}
		}
		b.WriteString("\n## 里程碑\n\n")
		for _, sg := range st.Plan.Guide.Stages {
			b.WriteString(fmt.Sprintf("### %s → %s\n\n", sg.ID, sg.Target))
			b.WriteString(fmt.Sprintf("- 目标：%s\n", sg.Goal))
			b.WriteString(fmt.Sprintf("- 阶段：%s\n", sg.ExpectedPhase))
			b.WriteString("- 探针：\n")
			for _, pr := range sg.Probe {
				b.WriteString(fmt.Sprintf("  - `%s` → %s\n", pr.Cmd, expectText(pr.Expect)))
			}
			if len(sg.Action.Constraints) > 0 {
				b.WriteString("- 约束：\n")
				for _, c := range sg.Action.Constraints {
					b.WriteString(fmt.Sprintf("  - %s\n", c))
				}
			}
			b.WriteString("\n")
		}
		b.WriteString("## 验收\n\n")
		b.WriteString(fmt.Sprintf("- 类型：%s\n", st.Plan.Guide.Oracle.Type))
		b.WriteString(fmt.Sprintf("- 执行：`%s` @ %s\n",
			st.Plan.Guide.Oracle.Runner.Cmd, st.Plan.Guide.Oracle.Runner.Target))
		b.WriteString(fmt.Sprintf("- 期望：%s\n", expectText(st.Plan.Guide.Oracle.Expect)))

		if len(st.Plan.Assumptions) > 0 {
			b.WriteString("\n## 假设\n\n")
			for _, a := range st.Plan.Assumptions {
				b.WriteString(fmt.Sprintf("- **%s**：%s\n  - 依据：%s\n  - 如果错了：%s\n",
					a.ID, a.Statement, a.Basis, a.IfWrong))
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
	if e.FileExists != "" {
		parts = append(parts, fmt.Sprintf("文件存在 %s", e.FileExists))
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
