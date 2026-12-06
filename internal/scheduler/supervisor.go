package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"envgear/internal/agent"
	"envgear/internal/llmlog"
	"envgear/internal/prompts"
	"envgear/internal/tools"
)

// phaseSupervisor 是「阶段失败修复」的短会话。
//
// 它不是长会话调度器：只在固定流水线的某个阶段失败时启动，复用同一套阶段工具
// （run_prepare / run_execute / ...），修好失败阶段就交回流水线。
// 这样正常路径仍然是纯代码推进，LLM 只在真正需要判断/修复时付费。
type phaseSupervisor struct {
	s  *Scheduler
	st *RunState
	o  *Orchestrator
	ag *agent.Agent

	phase   string
	failure string

	mu       sync.Mutex
	ok       map[string]bool
	finished bool
	status   string
	reason   string
}

// supervisorToolPhase 把阶段工具名映射到阶段名。
var supervisorToolPhase = map[string]string{
	"run_planner":       "planner",
	"run_prepare":       "prepare",
	"run_execute":       "execute",
	"run_verify":        "verify",
	"run_export":        "export",
	"run_verify_export": "verify-export",
}

func newPhaseSupervisor(s *Scheduler, st *RunState, phase string, failure error) (*phaseSupervisor, error) {
	if s == nil || s.opts.Config == nil {
		return nil, fmt.Errorf("修复会话缺少配置")
	}
	if st == nil {
		return nil, fmt.Errorf("修复会话缺少任务状态")
	}
	resolved := s.opts.SchedulerResolved
	if resolved == nil {
		resolved = s.opts.Resolved
	}
	if resolved == nil {
		return nil, fmt.Errorf("修复会话没有解析出模型配置")
	}
	if s.opts.Prompts == nil {
		return nil, fmt.Errorf("修复会话缺少提示词加载器")
	}

	cfg := s.opts.Config
	v := &phaseSupervisor{
		s: s, st: st, phase: phase,
		failure: failureText(failure),
		o:       &Orchestrator{s: s, st: st},
		ok:      map[string]bool{},
	}

	// 复用长会话调度器的阶段工具，但去掉 finish：修复会话有独立的结束语义。
	base := v.o.buildRegistry()
	reg := tools.NewRegistry()
	for _, name := range base.Names() {
		if name == "finish" {
			continue
		}
		t, ok := base.Get(name)
		if !ok {
			continue
		}
		key := supervisorToolPhase[name]
		reg.Add(&trackedTool{
			inner: t,
			onOK: func() {
				if key != "" {
					v.markOK(key)
				}
			},
			skipOK: func(out string) bool {
				// run_planner 在「已有计划且没给 extra_instruction」时会跳过，
				// 这不是修复：planner 阶段失败时不能靠它冒充 repaired。
				return key == "planner" && strings.HasPrefix(out, "已有计划")
			},
		})
	}

	// 宿主机兜底：阶段失败经常是网络/残留容器这类环境问题，给修复者一条
	// 受限制的 shell（工作目录受限、破坏性命令被拦截、子进程剥离密钥）。
	if cfg.Tools.AllowShellTools && cfg.Tools.Shell.Enabled {
		reg.Add(tools.NewShellTool(buildToolEnv(cfg, st), tools.ShellOptions{
			Enabled:        true,
			TimeoutSec:     cfg.Tools.Shell.TimeoutSec,
			MaxOutputBytes: cfg.Tools.Shell.MaxOutputBytes,
			PreferBash:     cfg.Tools.Shell.PreferBash,
		}))
	}

	reg.Add(&orchTool{
		o:    v.o,
		name: "finish_supervision",
		desc: "结束修复会话。只有失败阶段在本次会话里真正成功后才能声明 repaired。",
		schema: `{"type":"object","properties":{` +
			`"status":{"type":"string","enum":["repaired","failed"],"description":"修复结果"},` +
			`"reason":{"type":"string","description":"一句话说明依据"}},"required":["status","reason"]}`,
		slow: false,
		fn:   v.toolFinish,
	})

	wall := cfg.Scheduler.SupervisorWallClock()
	ag, err := agent.New(agent.Options{
		Name:           "scheduler/supervisor",
		Client:         llmlog.Wrap(newLLMClient(cfg, resolved), st.LLMLog, "scheduler/supervisor"),
		Prompts:        s.opts.Prompts,
		Registry:       reg,
		MaxSteps:       cfg.Scheduler.SupervisorStepsValue(),
		MaxContextChar: cfg.ContextCharsFor(resolved.Provider),
		KeepRecent:     cfg.Agent.KeepRecentMsgs,
		MaxRetries:     1,
		ToolTimeout:    wall,
		ToolMaxChars:   cfg.Agent.ToolOutputMaxChar,
		ParallelTools:  false,
		Temperature:    floatPtr(0.1),
		MaxWallClock:   wall,
		Logger:         st.Log,
	})
	if err != nil {
		return nil, fmt.Errorf("创建修复会话失败: %w", err)
	}
	v.ag = ag
	return v, nil
}

// Run 执行一次修复会话。返回 nil 表示失败阶段已经修好。
func (v *phaseSupervisor) Run(ctx context.Context) error {
	if v.ag == nil {
		return fmt.Errorf("修复会话未初始化")
	}
	steps := v.s.opts.Config.Scheduler.SupervisorStepsValue()
	res, err := v.ag.Run(ctx, agent.Input{
		PromptName: prompts.SchedulerSupervise,
		PromptVars: map[string]string{
			"Phase":    v.phase,
			"Error":    v.failure,
			"State":    v.o.inspect("summary"),
			"MaxSteps": strconv.Itoa(steps),
		},
		User: fmt.Sprintf("阶段 %s 失败了。请修复它，成功后调用 finish_supervision。", v.phase),
	})
	if res != nil {
		v.saveArtifacts(res)
	}
	if err != nil {
		return fmt.Errorf("修复会话运行失败: %w", err)
	}
	if !v.finished {
		return fmt.Errorf("修复会话没有调用 finish_supervision")
	}
	if !strings.EqualFold(v.status, "repaired") {
		return fmt.Errorf("修复会话放弃：%s", v.reason)
	}
	v.mu.Lock()
	phaseOK := v.ok[v.phase]
	v.mu.Unlock()
	if !phaseOK {
		return fmt.Errorf("修复会话声称已修复，但阶段 %s 没有成功执行记录", v.phase)
	}
	return nil
}

func (v *phaseSupervisor) markOK(name string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.ok[name] = true
}

func (v *phaseSupervisor) toolFinish(_ context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &a)
	status := strings.ToLower(strings.TrimSpace(a.Status))
	if status != "repaired" && status != "failed" {
		return "", fmt.Errorf("status 只能是 repaired 或 failed")
	}
	if status == "repaired" {
		v.mu.Lock()
		ok := v.ok[v.phase]
		v.mu.Unlock()
		if !ok {
			return "", fmt.Errorf("阶段 %s 还没有在本次会话里成功跑过；先重试并确认成功，再声明 repaired", v.phase)
		}
	}
	v.mu.Lock()
	v.finished = true
	v.status = status
	v.reason = strings.TrimSpace(a.Reason)
	v.mu.Unlock()
	return fmt.Sprintf("修复结论：%s（%s）", status, v.reason), nil
}

func (v *phaseSupervisor) saveArtifacts(res *agent.Result) {
	if res == nil || v.st == nil || v.st.OutDir == "" || !v.st.keepSupervisorArtifacts() {
		return
	}
	dir := filepath.Join(v.st.OutDir, "supervisor")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = writeJSON(filepath.Join(dir, "transcript.json"), res.Messages)
	_ = writeToolCalls(filepath.Join(dir, "tool_calls.jsonl"), res.ToolRecords)
	_ = writeJSON(filepath.Join(dir, "last.json"), map[string]any{
		"phase":  v.phase,
		"error":  v.failure,
		"status": v.status,
		"reason": v.reason,
		"ts":     time.Now().Format(time.RFC3339),
	})
}

// trackedTool 在复用原有工具的同时记录「哪个阶段成功过」。
type trackedTool struct {
	inner  tools.Tool
	onOK   func()
	skipOK func(string) bool
}

func (t *trackedTool) Name() string        { return t.inner.Name() }
func (t *trackedTool) Description() string { return t.inner.Description() }
func (t *trackedTool) Schema() string      { return t.inner.Schema() }
func (t *trackedTool) Slow() bool          { return t.inner.Slow() }

func (t *trackedTool) Run(ctx context.Context, args json.RawMessage) (string, error) {
	out, err := t.inner.Run(ctx, args)
	if err == nil && t.onOK != nil {
		if t.skipOK == nil || !t.skipOK(out) {
			t.onOK()
		}
	}
	return out, err
}

func failureText(err error) string {
	if err == nil {
		return "（未知错误）"
	}
	s := err.Error()
	if len(s) > 12000 {
		s = s[:12000] + "\n…[错误信息已截断]"
	}
	return s
}

// supervisePhaseFailure 在固定流水线的阶段失败时启动一次短会话修复。
// 返回 true 表示失败阶段已在本次会话里成功重跑，流水线可以从下一阶段继续。
func (s *Scheduler) supervisePhaseFailure(ctx context.Context, st *RunState, phase string, cause error) bool {
	if st == nil || st.Log == nil {
		return false
	}
	st.Log.Info("启动阶段修复会话", "phase", phase)
	v, err := newPhaseSupervisor(s, st, phase, cause)
	if err != nil {
		st.Log.Warn("无法启动修复会话", "err", err)
		return false
	}
	if err := v.Run(ctx); err != nil {
		st.Log.Warn("阶段修复未完成", "phase", phase, "err", err)
		return false
	}
	st.Log.Info("阶段修复完成", "phase", phase)
	return true
}
