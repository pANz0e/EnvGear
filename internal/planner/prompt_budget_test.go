package planner

import (
	"strings"
	"testing"
	"text/template"

	"envgear/internal/prompts"
)

func TestPlannerPromptRendersBudget(t *testing.T) {
	raw, err := prompts.New("").Get(prompts.PlannerSystem)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := template.New("planner").Option("missingkey=zero").Parse(raw)
	if err != nil {
		t.Fatalf("解析提示词失败: %v", err)
	}
	vars := map[string]string{
		"TaskID": "task-0001", "RawInput": "x", "SourceMode": "unknown",
		"WorkspaceDir": "/w", "StagingDir": "/s", "PocDir": "/p",
		"AllowAutofill": "true", "MaxStages": "8", "MaxSteps": "30",
		"MaxWallClockSec": "360", "MaxWallClockMin": "6",
		"MaxValidationExperiment": "2", "MaxCmdsPerStage": "80",
		"MaxStageRounds": "2", "MaxReplans": "1",
		"ShellTimeoutSec": "120", "MaxParallelWorkers": "4",
	}
	var b strings.Builder
	if err := tpl.Execute(&b, vars); err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	out := b.String()
	if strings.Contains(out, "<no value>") {
		t.Errorf("提示词里有未提供的变量:\n%s", out)
	}
	if !strings.Contains(out, "30 次工具调用") || !strings.Contains(out, "80 条命令") {
		t.Errorf("预算数字没有进入提示词:\n%s", out)
	}
}
