package contracts

import (
	"strings"
	"testing"
)

func intPtr(v int) *int { return &v }

// minimalPlan 返回一份通过校验所需的骨架计划。
func minimalPlan() *Plan {
	return &Plan{
		PlanID:   "plan-t1-1",
		TaskID:   "t1",
		Decision: "proceed",
		Guide: Guide{
			SchemaVersion: SchemaVersion,
			Task: Task{
				TaskID: "t1",
				Kind:   "project_run",
				Inputs: Inputs{},
				Planning: Planning{
					AllowAutofill:      true,
					MaxStageCount:      20,
					AllowNetworkEgress: true,
				},
			},
			Targets: []Target{{
				Name:  "app",
				Role:  "service",
				Image: "debian:11",
				Ports: []Port{{Port: 8080, Protocol: "tcp"}},
			}},
			Links: []Link{},
			Stages: []Stage{{
				ID:           "v1",
				Target:       "app",
				Depends:      []string{},
				Goal:         "装依赖",
				Precondition: []Probe{},
				Action:       Action{Hint: "安装编译工具链"},
				Probe: []Probe{{
					Cmd:    "gcc --version",
					Expect: Expect{ExitCode: intPtr(0)},
				}},
			}},
			Oracle: Oracle{
				Type:               "health",
				Runner:             OracleRunner{Target: "app", Cmd: "curl -sf http://127.0.0.1:8080/healthz"},
				Expect:             Expect{StdoutMatches: "ok"},
				InconclusivePolicy: "escalate",
			},
			Cleanup: Cleanup{},
		},
	}
}

func TestNormalizeFillsDefaults(t *testing.T) {
	p := minimalPlan()
	Normalize(p)

	if p.Guide.Budget.MaxRounds != 30 {
		t.Errorf("MaxRounds 应补成 30，实际 %d", p.Guide.Budget.MaxRounds)
	}
	if p.Guide.Network.Mode != "task_bridge" {
		t.Errorf("Network.Mode 应补成 task_bridge，实际 %q", p.Guide.Network.Mode)
	}
	if len(p.Guide.Targets[0].Command) == 0 {
		t.Error("Target.Command 应补成 sleep infinity")
	}
	if p.Guide.Stages[0].ExpectedPhase != "build" {
		t.Errorf("ExpectedPhase 应补成 build，实际 %q", p.Guide.Stages[0].ExpectedPhase)
	}
	if p.Guide.Stages[0].MaxRounds != 3 {
		t.Errorf("MaxRounds 应补成 3，实际 %d", p.Guide.Stages[0].MaxRounds)
	}
	if p.Guide.Oracle.Fetch.Strategy != "inline" {
		t.Errorf("Oracle.Fetch.Strategy 应补成 inline，实际 %q", p.Guide.Oracle.Fetch.Strategy)
	}
}

func TestValidateAcceptsMinimalPlan(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	r := Validate(p)
	if r.HasError() {
		t.Fatalf("最小计划不应有硬拒绝项:\n%s", r.Render())
	}
}

func TestValidateRejectsMissingProbe(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Stages[0].Probe = nil
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("缺少探针应当被硬拒绝")
	}
	if !strings.Contains(r.Render(), "probe") {
		t.Errorf("错误信息应提到 probe:\n%s", r.Render())
	}
}

func TestValidateRejectsNilPrecondition(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Stages[0].Precondition = nil // 显式置空，模拟模型漏写该字段
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("缺少 precondition 字段应当被硬拒绝（空数组可以，字段不能缺）")
	}
}

func TestValidateAcceptsEmptyPreconditionSlice(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Stages[0].Precondition = []Probe{} // 空数组是合法的
	r := Validate(p)
	if r.HasError() {
		t.Fatalf("空 precondition 数组应当合法:\n%s", r.Render())
	}
}

func TestValidateRejectsUnknownTarget(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Stages[0].Target = "ghost"
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("未知执行容器应当被硬拒绝")
	}
}

func TestValidateRejectsLinkPortMismatch(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Targets = append(p.Guide.Targets, Target{
		Name: "attacker", Role: "attacker", Image: "python:3.11-slim",
	})
	p.Guide.Links = []Link{{From: "attacker", To: "app", Protocol: "http", Port: 9999}}
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("链路端口未在目标容器 ports 里声明，应当被硬拒绝")
	}
}

func TestValidateRejectsCycle(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	second := p.Guide.Stages[0]
	second.ID = "v2"
	second.Depends = []string{"v1"}
	p.Guide.Stages = append(p.Guide.Stages, second)
	p.Guide.Stages[0].Depends = []string{"v2"}
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("依赖成环应当被硬拒绝")
	}
	if !strings.Contains(r.Render(), "成环") {
		t.Errorf("错误信息应提到成环:\n%s", r.Render())
	}
}

func TestValidateRejectsMissingMaterialReference(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Stages[0].VersionPin = VersionPin{
		Package: "foo", Version: "1.0", Source: "material:not-exist",
	}
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("引用不存在的物料应当被硬拒绝")
	}
}

func TestValidateWarnsOnMissingSHA256(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Materials = []Material{{
		Name:        "src",
		Kind:        "source_archive",
		StagingPath: "/tmp/src.tar.gz",
		Expose:      []Expose{{Target: "app", To: "/src"}},
	}}
	r := Validate(p)
	if r.HasError() {
		t.Fatalf("缺 sha256 只应警告，不应硬拒绝:\n%s", r.Render())
	}
	if len(r.Warnings()) == 0 {
		t.Fatal("缺 sha256 应当产生一条警告")
	}
}

func TestValidateRejectsURLAsContainerPath(t *testing.T) {
	p := minimalPlan()
	Normalize(p)
	p.Guide.Materials = []Material{{
		Name:        "src",
		Kind:        "source_archive",
		StagingPath: "/tmp/src.tar.gz",
		SHA256:      "abc",
		Expose:      []Expose{{Target: "app", To: "https://example.com/src.tar.gz"}},
	}}
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("挂载路径写成 URL 应当被硬拒绝")
	}
}

func TestValidateRejectsCVETaskWithoutID(t *testing.T) {
	p := minimalPlan()
	p.Guide.Task.Kind = "cve_repro"
	Normalize(p)
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("漏洞复现任务缺 CVE 编号且 decision=proceed，应当被硬拒绝")
	}
}

func TestSourceMaterial(t *testing.T) {
	cases := map[string]string{
		"material:httpd-src":  "httpd-src",
		"apt:debian/bookworm": "",
		"":                    "",
		"material: ":          "",
	}
	for in, want := range cases {
		if got := SourceMaterial(in); got != want {
			t.Errorf("SourceMaterial(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestExpectZeroExitCodeIsNotMissing(t *testing.T) {
	// exit_code: 0 是常见写法，不能被当成「没给期望值」。
	p := minimalPlan()
	Normalize(p)
	p.Guide.Stages[0].Probe[0].Expect = Expect{ExitCode: intPtr(0)}
	r := Validate(p)
	if r.HasError() {
		t.Fatalf("exit_code=0 是合法断言:\n%s", r.Render())
	}

	empty := Expect{}
	if !empty.IsEmpty() {
		t.Error("零值 Expect 应被判为空")
	}
}
