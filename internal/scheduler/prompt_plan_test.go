package scheduler

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"envgear/internal/agent"
	"envgear/internal/contracts"
	"envgear/internal/worker"
)

// shellRecord 造一条 shell 工具返回的记录。
func shellRecord(cmd, kind, exit string) agent.ToolRecord {
	args, _ := json.Marshal(map[string]string{"command": cmd, "kind": kind})
	meta := map[string]string{"exit": exit}
	if kind != "" {
		meta["kind"] = kind
	}
	return agent.ToolRecord{Name: "shell", Args: string(args), Meta: meta}
}

// -----------------------------------------------------------------------------
// shell 的 kind 参数
// -----------------------------------------------------------------------------

func TestParseCommandKind(t *testing.T) {
	for _, ok := range []string{"build", "probe", "BUILD", "  Probe  "} {
		if _, err := worker.ParseCommandKind(ok); err != nil {
			t.Errorf("%q 应当被接受: %v", ok, err)
		}
	}
	for _, bad := range []string{"check", "env", "b"} {
		if _, err := worker.ParseCommandKind(bad); err == nil {
			t.Errorf("%q 应当被拒绝", bad)
		}
	}
	// 缺参数时给出可操作的提示，而不是含糊的「参数错误」。
	if _, err := worker.ParseCommandKind(""); err == nil {
		t.Error("空 kind 应报错")
	} else if !strings.Contains(err.Error(), "必需参数") {
		t.Errorf("空 kind 的错误信息应说明它是必需参数: %v", err)
	}
}

// worker 标注的 kind 必须原样进入配方：它是导出的唯一依据。
func TestRecipeCarriesKind(t *testing.T) {
	r := NewRecipe("")
	stage := &contracts.Stage{ID: "v1", Container: "app", Phase: "build"}
	r.Add("app", stage, 1, nil, []agent.ToolRecord{
		shellRecord("apt-get install -y curl", "build", "0"),
		shellRecord("ls -la /", "probe", "0"),
		shellRecord("echo x > /tmp/f", "build", "0"),
	})

	entries := r.Entries()
	if len(entries) != 3 {
		t.Fatalf("配方应记录全部成功命令（保留原始事实），实际 %d 条", len(entries))
	}
	byCmd := map[string]string{}
	for _, e := range entries {
		byCmd[e.Command] = e.Kind
	}
	if byCmd["ls -la /"] != "probe" {
		t.Errorf("probe 命令应带 kind=probe，实际 %q", byCmd["ls -la /"])
	}
	if byCmd["apt-get install -y curl"] != "build" {
		t.Errorf("build 命令应带 kind=build，实际 %q", byCmd["apt-get install -y curl"])
	}
}

// 老配方（没有 kind）必须能继续工作：kind 留空，导出走启发式。
func TestRecipeWithoutKindStaysEmpty(t *testing.T) {
	r := NewRecipe("")
	stage := &contracts.Stage{ID: "v1", Container: "app", Phase: "build"}
	r.Add("app", stage, 1, nil, []agent.ToolRecord{
		{Name: "shell", Args: `{"command":"ls -la"}`, Meta: map[string]string{"exit": "0"}},
	})
	entries := r.Entries()
	if len(entries) != 1 || entries[0].Kind != "" {
		t.Fatalf("没有 kind 时应留空，实际 %+v", entries)
	}
}

// -----------------------------------------------------------------------------
// 导出的 kind 决策
// -----------------------------------------------------------------------------

func TestPlanImageUsesDeclaredKind(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "node:22-bookworm"}
	entries := []RecipeEntry{
		// 标了 build：即使字面上像探测（纯 ls），也必须保留。
		{Seq: 1, Container: "app", Stage: "v1", Phase: "build", Kind: "build",
			Command: "ls -la /src"},
		// 标了 probe：即使字面上像构建（写文件），也必须丢弃。
		{Seq: 2, Container: "app", Stage: "v1", Phase: "build", Kind: "probe",
			Command: "echo x > /tmp/f"},
		// 没标：走启发式（mkdir 是构建）。
		{Seq: 3, Container: "app", Stage: "v2", Phase: "build",
			Command: "mkdir -p /work"},
	}
	p := planImage(c, nil, entries, nil, nil)

	if len(p.RunLines) != 2 {
		t.Fatalf("应保留 2 条构建命令，实际 %v", p.RunLines)
	}
	if p.RunLines[0] != "ls -la /src" || p.RunLines[1] != "mkdir -p /work" {
		t.Errorf("RUN 内容不对: %v", p.RunLines)
	}
	if p.ProbeSkipped != 1 {
		t.Errorf("应统计到 1 条被丢弃的 probe 命令，实际 %d", p.ProbeSkipped)
	}
}

// -----------------------------------------------------------------------------
// 计划落盘与备份
// -----------------------------------------------------------------------------

func TestPersistPlanAfterReplan(t *testing.T) {
	dir := t.TempDir()
	st := &RunState{
		OutDir: dir,
		Log:    slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		Plan: &contracts.Plan{
			PlanID:   "p1",
			TaskID:   "t1",
			Revision: 1,
			Decision: "proceed",
			Guide:    contracts.Guide{Version: contracts.SchemaVersion},
		},
	}
	if err := writePlanFiles(dir, st.Plan); err != nil {
		t.Fatal(err)
	}

	// 模拟重规划：多了一个 stage，然后落盘。
	st.Plan.Guide.Stages = []contracts.Stage{{ID: "v3b", Container: "app"}}
	if err := persistPlanAfterReplan(st); err != nil {
		t.Fatal(err)
	}

	if st.Plan.Revision != 2 {
		t.Errorf("revision 应自增到 2，实际 %d", st.Plan.Revision)
	}
	if _, err := os.Stat(filepath.Join(dir, "plans", "plan-r1.json")); err != nil {
		t.Errorf("应备份旧版计划: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got contracts.Plan
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 {
		t.Errorf("磁盘上的 revision 应为 2，实际 %d", got.Revision)
	}
	if len(got.Guide.Stages) != 1 || got.Guide.Stages[0].ID != "v3b" {
		t.Errorf("磁盘上的计划应包含重规划后的 stage，实际 %+v", got.Guide.Stages)
	}
	if _, err := os.Stat(filepath.Join(dir, "plan.yaml")); err != nil {
		t.Errorf("plan.yaml 也应被重写: %v", err)
	}
}

func TestBackupPlanTolerantWhenNoExistingPlan(t *testing.T) {
	if err := backupPlan(t.TempDir(), 1); err != nil {
		t.Errorf("没有旧计划时备份不该报错: %v", err)
	}
}

func TestPersistPlanSkippedWithoutOutDir(t *testing.T) {
	st := &RunState{Plan: &contracts.Plan{}, Log: slog.Default()}
	if err := persistPlanAfterReplan(st); err != nil {
		t.Errorf("没有产出目录时应安静返回: %v", err)
	}
}
