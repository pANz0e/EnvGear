package contracts

import (
	"strings"
	"testing"
)

// exampleGuide 是设计讨论里用的双容器例子：
//
//	v1 → v2 → v3 → v4 ─┐
//	                    ├→ a2
//	a1 ────────────────┘
func exampleGuide() *Guide {
	stage := func(id, target string, deps ...string) Stage {
		return Stage{
			ID:           id,
			Target:       target,
			Depends:      deps,
			Goal:         "goal-" + id,
			Precondition: []Probe{},
			Action:       Action{Hint: "do " + id},
			Probe: []Probe{{
				Cmd:    "true",
				Expect: Expect{ExitCode: intPtr(0)},
			}},
		}
	}
	return &Guide{
		Stages: []Stage{
			stage("v1", "victim"),
			stage("v2", "victim", "v1"),
			stage("v3", "victim", "v2"),
			stage("v4", "victim", "v3"),
			stage("a1", "attacker"),
			stage("a2", "attacker", "v4", "a1"),
		},
	}
}

func mustMaterialize(t *testing.T, g *Guide) *StageGraph {
	t.Helper()
	graph, err := Materialize(g)
	if err != nil {
		t.Fatalf("物化失败: %v", err)
	}
	return graph
}

func ids(nodes []*Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.Stage.ID)
	}
	return out
}

func TestMaterializeProducesStableTopoOrder(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	want := []string{"a1", "v1", "v2", "v3", "v4", "a2"}
	got := graph.Order()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("拓扑序应为 %v，实际 %v（同层要按 ID 稳定排序，才能复现）", want, got)
	}
}

func TestMaterializeBuildsReverseEdges(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	v4, _ := graph.Node("v4")
	if strings.Join(v4.Dependents, ",") != "a2" {
		t.Errorf("v4 的后继应为 [a2]，实际 %v", v4.Dependents)
	}
	a2, _ := graph.Node("a2")
	if strings.Join(a2.Deps, ",") != "v4,a1" {
		t.Errorf("a2 的前驱应为 [v4 a1]，实际 %v", a2.Deps)
	}
}

func TestInitialReadyOnlyHasNoDependencyNodes(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	got := ids(graph.Ready())
	if strings.Join(got, ",") != "a1,v1" {
		t.Fatalf("初始就绪应为 [a1 v1]，实际 %v", got)
	}
}

func TestReadyFollowsPassing(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	graph.MarkRunning("v1")
	graph.MarkPassed("v1", "", nil)

	// a1 还没跑，v2 已就绪。
	got := ids(graph.Ready())
	if strings.Join(got, ",") != "a1,v2" {
		t.Fatalf("v1 通过后应为 [a1 v2]，实际 %v", got)
	}

	graph.MarkRunning("a1")
	graph.MarkPassed("a1", "", nil)
	graph.MarkRunning("v2")
	graph.MarkPassed("v2", "", nil)
	if got := ids(graph.Ready()); strings.Join(got, ",") != "v3" {
		t.Fatalf("应为 [v3]，实际 %v", got)
	}
}

// Skipped 必须算「满足」，否则幂等跳过会把下游永久卡死。
func TestSkippedSatisfiesDependents(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	graph.MarkSkipped("v1")
	got := ids(graph.Ready())
	if strings.Join(got, ",") != "a1,v2" {
		t.Fatalf("v1 被跳过后 v2 应就绪，实际 %v", got)
	}
}

func TestFanInRequiresBothPredecessors(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	// 让整条 victim 链走完，但 attacker 的 a1 还没跑。
	for _, id := range []string{"v1", "v2", "v3", "v4"} {
		graph.MarkRunning(id)
		graph.MarkPassed(id, "", nil)
	}
	// a2 依赖 v4 与 a1，a1 未完成 → a2 不该就绪；a1 自己应该就绪。
	if got := ids(graph.Ready()); strings.Join(got, ",") != "a1" {
		t.Fatalf("a2 的前驱未全部满足时不应就绪，实际 %v", got)
	}

	graph.MarkRunning("a1")
	graph.MarkPassed("a1", "", nil)
	if got := ids(graph.Ready()); strings.Join(got, ",") != "a2" {
		t.Fatalf("a1 通过后 a2 应就绪，实际 %v", got)
	}
}

func TestBlockCascadesDownstream(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	graph.MarkRunning("a1")
	graph.MarkPassed("a1", "", nil)
	graph.MarkRunning("v1")
	graph.MarkPassed("v1", "", nil)
	graph.MarkRunning("v2")

	graph.MarkFailed("v2", "编译失败", nil)
	blocked := graph.Block("v2")

	if strings.Join(blocked, ",") != "v3,v4,a2" {
		t.Fatalf("阻塞应沿依赖链传播为 [v3 v4 a2]，实际 %v", blocked)
	}
	v2, _ := graph.Node("v2")
	if v2.State != NodeBlocked {
		t.Errorf("v2 应为 blocked，实际 %s", v2.State)
	}
	a1, _ := graph.Node("a1")
	if a1.State != NodePassed {
		t.Errorf("已通过的 a1 不该被上游拖累，实际 %s", a1.State)
	}
	if !graph.AllSettled() {
		t.Error("全部节点阻塞后应 settled")
	}
	if graph.AllPassed() {
		t.Error("有阻塞节点时 AllPassed 应为 false")
	}
}

func TestRunningInDetectsBusyTarget(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	if graph.RunningIn("victim") {
		t.Fatal("初始不应有容器在跑")
	}
	graph.MarkRunning("v1")
	if !graph.RunningIn("victim") {
		t.Error("v1 运行中时 victim 应被视为忙碌")
	}
	if graph.RunningIn("attacker") {
		t.Error("attacker 不应被 v1 影响")
	}
}

func TestRequeueAllowsRetry(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	graph.MarkRunning("v1")
	graph.MarkFailed("v1", "探针未通过", nil)
	if got := ids(graph.Ready()); len(got) != 1 || got[0] != "a1" {
		t.Fatalf("v1 失败后不应仍在就绪集合里，实际 %v", got)
	}
	graph.Requeue("v1")
	n, _ := graph.Node("v1")
	if n.Round != 1 {
		t.Errorf("重试轮次应为 1，实际 %d", n.Round)
	}
	if n.State != NodePending {
		t.Errorf("重新排队后状态应为 pending，实际 %s", n.State)
	}
	if !graph.RunningIn("victim") == false {
		t.Error("重新排队后不应仍在运行")
	}
	if got := ids(graph.Ready()); strings.Join(got, ",") != "a1,v1" {
		t.Fatalf("重新排队后应可再派发，实际 %v", got)
	}
}

func TestBlockDoesNotResurrectPassedNodes(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	// v1 通过，v2 失败 → 只阻塞 v2 之后
	graph.MarkRunning("v1")
	graph.MarkPassed("v1", "", nil)
	graph.MarkRunning("v2")
	graph.MarkFailed("v2", "boom", nil)
	blocked := graph.Block("v2")
	for _, id := range blocked {
		if id == "v1" || id == "a1" {
			t.Errorf("不该阻塞已完成/无依赖的节点: %s", id)
		}
	}
}

func TestMaterializeRejectsCycle(t *testing.T) {
	g := exampleGuide()
	g.Stages[0].Depends = []string{"v4"} // v1 反向依赖 v4，形成环
	if _, err := Materialize(g); err == nil {
		t.Fatal("依赖成环应当报错")
	} else if !strings.Contains(err.Error(), "成环") {
		t.Errorf("错误信息应提到成环: %v", err)
	}
}

func TestMaterializeRejectsMissingDependency(t *testing.T) {
	g := exampleGuide()
	g.Stages[1].Depends = []string{"ghost"}
	if _, err := Materialize(g); err == nil {
		t.Fatal("依赖不存在的节点应当报错")
	}
}

func TestMaterializeRejectsDuplicateID(t *testing.T) {
	g := exampleGuide()
	g.Stages[1].ID = "v1"
	if _, err := Materialize(g); err == nil {
		t.Fatal("重复 ID 应当报错")
	}
}

func TestProgressAndSummary(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	graph.MarkSkipped("v1")
	done, total := graph.Progress()
	if done != 1 || total != 6 {
		t.Errorf("进度应为 1/6，实际 %d/%d", done, total)
	}
	if !strings.Contains(graph.Summary(), "v1") {
		t.Error("摘要应包含节点信息")
	}
}

func TestLatestSnapshotTracksOrder(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	if got := graph.LatestSnapshot(); got != "" {
		t.Errorf("没有快照时应返回空串，实际 %q", got)
	}
	graph.MarkRunning("v1")
	graph.MarkPassed("v1", "snap-v1", nil)
	graph.MarkRunning("v2")
	graph.MarkPassed("v2", "snap-v2", nil)
	if got := graph.LatestSnapshot(); got != "snap-v2" {
		t.Errorf("最近快照应为 snap-v2，实际 %q", got)
	}
}

func TestTargetsAndStageIDsIn(t *testing.T) {
	graph := mustMaterialize(t, exampleGuide())
	if got := strings.Join(graph.Targets(), ","); got != "attacker,victim" {
		t.Errorf("执行目标应为 attacker,victim，实际 %s", got)
	}
	if got := strings.Join(graph.StageIDsIn("victim"), ","); got != "v1,v2,v3,v4" {
		t.Errorf("victim 上的节点应为 v1..v4，实际 %s", got)
	}
}
