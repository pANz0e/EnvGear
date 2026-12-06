package scheduler

import (
	"strings"
	"testing"

	"envgear/internal/contracts"
)

func TestBuildExportSpecKeepsExcludedStateChangesForReview(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "alpine:3.20"}
	entries := []RecipeEntry{
		{
			Seq: 1, Container: "app", Stage: "v1", Phase: "build", Kind: "probe",
			Dockerfile: "exclude", Command: "rm -rf /tmp/poison",
			Purpose: "清理污染目录",
		},
		{
			Seq: 2, Container: "app", Stage: "v1", Phase: "build", Kind: "probe",
			Dockerfile: "exclude", Command: "ls -la /tmp",
		},
	}

	spec := buildExportSpec(c, nil, entries, nil, "")
	if len(spec.ExcludedChanges) != 1 {
		t.Fatalf("应只把会改状态的 exclude 命令列入复核，实际 %d 条", len(spec.ExcludedChanges))
	}
	if !strings.Contains(spec.ExcludedChanges[0].Command, "rm -rf") {
		t.Errorf("复核项应是 rm 命令，实际 %q", spec.ExcludedChanges[0].Command)
	}
	if len(spec.All) != 2 {
		t.Errorf("全部命令仍应保留在 All 里，实际 %d", len(spec.All))
	}
	prompt := spec.prompt()
	if !strings.Contains(prompt, "必须复核") {
		t.Error("提示词应包含 exclude 改状态命令的复核段")
	}
	if !strings.Contains(prompt, "dockerfile=exclude") {
		t.Error("命令行应带上 dockerfile 标注")
	}
}

func TestBuildExportSpecHintDefaultsUnsure(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "alpine:3.20"}
	spec := buildExportSpec(c, nil, []RecipeEntry{
		specEntry(1, "app", "v1", "build", "build", "mkdir -p /data"),
	}, nil, "")
	if len(spec.All) != 1 {
		t.Fatal("应保留命令")
	}
	if spec.All[0].DockerfileHint != "unsure" {
		t.Errorf("未标注 dockerfile 时应为 unsure，实际 %q", spec.All[0].DockerfileHint)
	}
}
