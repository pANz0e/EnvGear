package scheduler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"text/template"

	"envgear/internal/config"
	"envgear/internal/prompts"
)

func TestSchedulerConfigModeSupervised(t *testing.T) {
	cases := map[string]string{
		"":           "pipeline",
		"pipeline":   "pipeline",
		"supervised": "supervised",
		"supervise":  "supervised",
		"llm":        "llm",
		"unknown":    "pipeline",
	}
	for in, want := range cases {
		got := config.SchedulerConfig{Mode: in}.SchedulerMode()
		if got != want {
			t.Errorf("Mode %q -> %q, want %q", in, got, want)
		}
	}
}

func TestSchedulerUseSupervisor(t *testing.T) {
	mk := func(mode string) *Scheduler {
		return &Scheduler{opts: Options{Config: &config.File{
			Scheduler: config.SchedulerConfig{Mode: mode},
		}}}
	}
	if !mk("supervised").useSupervisor() {
		t.Error("supervised 模式应启用失败修复")
	}
	if !mk("supervise").useSupervisor() {
		t.Error("supervise 别名应启用失败修复")
	}
	if mk("pipeline").useSupervisor() {
		t.Error("pipeline 模式不应启用失败修复")
	}
	if mk("llm").useLLMScheduler() != true {
		t.Error("llm 模式应走长会话调度")
	}
	if mk("supervised").useLLMScheduler() {
		t.Error("supervised 模式不应走长会话调度")
	}
}

func TestSupervisorFinishRequiresPhaseSuccess(t *testing.T) {
	v := &phaseSupervisor{phase: "prepare", ok: map[string]bool{}}

	raw, _ := json.Marshal(map[string]string{"status": "repaired", "reason": "fixed"})
	if _, err := v.toolFinish(context.Background(), raw); err == nil {
		t.Fatal("阶段没有成功记录时不应允许 repaired")
	}

	v.markOK("prepare")
	out, err := v.toolFinish(context.Background(), raw)
	if err != nil {
		t.Fatalf("阶段成功记录后应允许 repaired: %v", err)
	}
	if !v.finished || v.status != "repaired" {
		t.Errorf("finish 状态未记录: finished=%v status=%q", v.finished, v.status)
	}
	if !strings.Contains(out, "repaired") {
		t.Errorf("返回文本应包含结论: %s", out)
	}
}

func TestSupervisorFailureDoesNotRequirePhaseSuccess(t *testing.T) {
	v := &phaseSupervisor{phase: "execute", ok: map[string]bool{}}
	raw, _ := json.Marshal(map[string]string{"status": "failed", "reason": "external"})
	if _, err := v.toolFinish(context.Background(), raw); err != nil {
		t.Fatalf("failed 结论不应要求阶段成功: %v", err)
	}
	if v.status != "failed" {
		t.Errorf("status = %q, want failed", v.status)
	}
}

func TestTrackedToolMarksOnlyOnSuccess(t *testing.T) {
	calls := 0
	tool := &trackedTool{
		inner: fakeTool{err: nil},
		onOK:  func() { calls++ },
	}
	if _, err := tool.Run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("成功调用应记一次，实际 %d", calls)
	}

	failing := &trackedTool{
		inner: fakeTool{err: context.DeadlineExceeded},
		onOK:  func() { calls++ },
	}
	if _, err := failing.Run(context.Background(), nil); err == nil {
		t.Fatal("应返回错误")
	}
	if calls != 1 {
		t.Errorf("失败调用不应记录成功，实际 %d", calls)
	}
}

type fakeTool struct {
	err error
	out string
}

func (f fakeTool) Name() string        { return "fake" }
func (f fakeTool) Description() string { return "fake" }
func (f fakeTool) Schema() string      { return "{}" }
func (f fakeTool) Slow() bool          { return false }
func (f fakeTool) Run(context.Context, json.RawMessage) (string, error) {
	return f.out, f.err
}

func TestSupervisePromptRenders(t *testing.T) {
	raw, err := prompts.New("").Get(prompts.SchedulerSupervise)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := template.New("supervise").Option("missingkey=zero").Parse(raw)
	if err != nil {
		t.Fatalf("解析提示词失败: %v", err)
	}
	var b strings.Builder
	if err := tpl.Execute(&b, map[string]string{
		"Phase": "prepare", "Error": "boom", "State": "state", "MaxSteps": "8",
	}); err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	out := b.String()
	if strings.Contains(out, "<no value>") {
		t.Errorf("提示词里有未提供的变量:\n%s", out)
	}
	if !strings.Contains(out, "prepare") || !strings.Contains(out, "boom") {
		t.Errorf("失败阶段/错误没有进入提示词:\n%s", out)
	}
}

func TestTrackedToolHonorsSkip(t *testing.T) {
	calls := 0
	tool := &trackedTool{
		inner: fakeTool{out: "已有计划，无需重复规划"},
		onOK:  func() { calls++ },
		skipOK: func(out string) bool {
			return strings.HasPrefix(out, "已有计划")
		},
	}
	if _, err := tool.Run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Errorf("跳过不应记为成功，实际 %d", calls)
	}
}
