package scheduler

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"envgear/internal/contracts"
)

// 构造一个最小的可续跑任务目录：plan.json + （可选）state.json。
func writeResumeFixture(t *testing.T, states map[string]string) string {
	t.Helper()
	dir := t.TempDir()

	plan := &contracts.Plan{
		PlanID:   "p1",
		TaskID:   "t1",
		Revision: 1,
		Decision: "proceed",
		Guide: contracts.Guide{
			Version: contracts.SchemaVersion,
			Task:    contracts.Task{ID: "t1", Kind: "project_run", Summary: "x"},
			Deploy:  contracts.Deploy{Mode: contracts.DeploySynth},
			Containers: []contracts.Container{
				{Name: "app", Image: "debian:12"},
			},
			Network: contracts.Network{Name: "net"},
			Stages: []contracts.Stage{
				{ID: "v1", Container: "app", Phase: "build", Goal: "g1", Hint: "h1",
					PreCheck: []contracts.Probe{},
					Check:    []contracts.Probe{{Cmd: "true", Expect: contracts.Expect{ExitCode: intPtr(0)}}}},
				{ID: "v2", Container: "app", Phase: "build", Goal: "g2", Hint: "h2", After: []string{"v1"},
					PreCheck: []contracts.Probe{},
					Check:    []contracts.Probe{{Cmd: "true", Expect: contracts.Expect{ExitCode: intPtr(0)}}}},
			},
			Acceptance: contracts.Acceptance{
				Kind: "script", RunIn: "app", Cmd: "true",
				Expect: contracts.Expect{ExitCode: intPtr(0)},
			},
		},
	}
	raw, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	if states != nil {
		f := &runStateFile{Version: 1, TaskID: "t1", Phase: "execute"}
		for id, state := range states {
			f.Stages = append(f.Stages, stageStateFile{ID: id, State: state, Snapshot: "snap-" + id})
		}
		rawState, err := json.MarshalIndent(f, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, stateFileName), rawState, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// 已通过的里程碑要恢复成 passed（并带上快照），失败的回到待办。
func TestLoadResumableRestoresProgress(t *testing.T) {
	dir := writeResumeFixture(t, map[string]string{
		"v1": contracts.NodePassed.String(),
		"v2": contracts.NodeFailed.String(),
	})

	st, err := LoadResumable(dir, nil, quietLogger())
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	states := map[string]contracts.NodeState{}
	snaps := map[string]string{}
	for _, n := range st.Graph.Nodes() {
		states[n.Stage.ID] = n.State
		snaps[n.Stage.ID] = n.Snapshot
	}
	if states["v1"] != contracts.NodePassed {
		t.Errorf("v1 应恢复为 passed，实际 %s", states["v1"])
	}
	if snaps["v1"] != "snap-v1" {
		t.Errorf("v1 的快照应恢复，实际 %q", snaps["v1"])
	}
	// 失败的不恢复成 passed：续跑时应当重试
	if states["v2"] == contracts.NodePassed {
		t.Errorf("v2 不该被当成通过（失败要重试），实际 %s", states["v2"])
	}
	if st.ContainerNames["app"] == "" {
		t.Error("容器名映射应被重建")
	}
	if len(st.Recipe.Entries()) != 0 {
		t.Error("没有 recipe.jsonl 时应得到空配方而不是报错")
	}
}

// 没有 state.json 时：全部待办 + 明确警告，不假装有进度。
func TestLoadResumableWithoutStateRunsEverything(t *testing.T) {
	dir := writeResumeFixture(t, nil)
	st, err := LoadResumable(dir, nil, quietLogger())
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	for _, n := range st.Graph.Nodes() {
		if n.State == contracts.NodePassed {
			t.Errorf("%s 不该被当成通过", n.Stage.ID)
		}
	}
}

// state.json 要如实记录每个里程碑的状态与快照。
func TestSaveRunState(t *testing.T) {
	dir := writeResumeFixture(t, nil)
	st, err := LoadResumable(dir, nil, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Graph.MarkRunning("v1"); err != nil {
		t.Fatal(err)
	}
	st.Graph.MarkPassed("v1", "snap-v1", nil)
	st.Replans = 2
	SaveRunState(st, "execute")

	raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatalf("应写出 state.json: %v", err)
	}
	var f runStateFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Phase != "execute" || f.Replans != 2 {
		t.Errorf("阶段/重规划次数不对: %+v", f)
	}
	found := false
	for _, s := range f.Stages {
		if s.ID == "v1" {
			found = true
			if s.State != contracts.NodePassed.String() || s.Snapshot != "snap-v1" {
				t.Errorf("v1 状态记录不对: %+v", s)
			}
		}
	}
	if !found {
		t.Error("state.json 里应包含 v1")
	}
}

// 写入失败不该让主流程崩（产出目录不可写时静默跳过）。
func TestSaveRunStateToleratesMissingDir(t *testing.T) {
	st := &RunState{
		OutDir: filepath.Join(t.TempDir(), "not-exist"),
		Task:   &Task{ID: "t1"},
		Plan:   &contracts.Plan{},
		Log:    quietLogger(),
	}
	SaveRunState(st, "execute") // 不应 panic
}

// 续跑阶段序列必须覆盖 prepare 之后的全部阶段（export/verify-export 也要能续）。
func TestResumePhaseOrder(t *testing.T) {
	want := []string{"prepare", "execute", "verify", "export", "verify-export"}
	if len(RunResumePhases) != len(want) {
		t.Fatalf("续跑阶段数量不对: %v", RunResumePhases)
	}
	for i, name := range want {
		if RunResumePhases[i] != name {
			t.Errorf("第 %d 个阶段应为 %s，实际 %s", i+1, name, RunResumePhases[i])
		}
	}
}
