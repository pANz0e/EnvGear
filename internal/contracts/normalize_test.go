package contracts

import (
	"strings"
	"testing"
)

func intPtr(v int) *int { return &v }

// projectPlan 返回一份最小的、应当通过校验的 project_run 计划。
func projectPlan() *Plan {
	return &Plan{
		PlanID:   "plan-t1-1",
		TaskID:   "t1",
		Decision: "proceed",
		Guide: Guide{
			Version: SchemaVersion,
			Task: Task{
				ID:      "t1",
				Kind:    "project_run",
				Summary: "把示例服务跑起来",
				Project: &ProjectTask{
					Name:        "sample",
					Language:    "go",
					BuildSystem: "go mod",
					RunHint:     "go run . --addr :8080",
				},
			},
			Containers: []Container{{
				Name:  "app",
				Image: "golang:1.21",
				Role:  "service",
				Ports: []int{8080},
			}},
			Mounts: []Mount{{
				Name:      "src",
				Container: "app",
				LocalPath: "/tmp/src",
				To:        "/src",
				Origin:    "user",
			}},
			Network: Network{Name: "net", Publish: []Publish{{Container: "app", ContainerPort: 8080}}},
			Stages: []Stage{{
				ID:        "v1",
				Container: "app",
				After:     []string{},
				Goal:      "编译通过",
				PreCheck:  []Probe{},
				Hint:      "在 /src 里构建",
				Phase:     "build",
				Check: []Probe{{
					Cmd:    "test -f /build/app",
					Expect: Expect{ExitCode: intPtr(0)},
				}},
			}},
			Acceptance: Acceptance{
				Kind:   "script",
				RunIn:  "app",
				Cmd:    "/build/app --selftest",
				Expect: Expect{ExitCode: intPtr(0), StdoutMatches: "OK"},
			},
			Budget: Budget{MaxWallClockSec: 600, MaxCmdsPerStage: 20},
		},
	}
}

// cvePlan 返回一份最小的、应当通过校验的 cve_repro 计划。
func cvePlan() *Plan {
	p := projectPlan()
	p.Guide.Task.Kind = "cve_repro"
	p.Guide.Task.Project = nil
	p.Guide.Task.CVE = &CVETask{
		ID:                  "CVE-2021-41773",
		Component:           "Apache HTTP Server",
		VulnerableVersion:   "2.4.49",
		TriggerPrecondition: "mod_cgi 已加载且根目录 Require all granted",
		POCSource:           "inline",
	}
	p.Guide.Acceptance = Acceptance{
		Kind:   "poc",
		RunIn:  "app",
		Cmd:    "curl -s 'http://127.0.0.1/cgi-bin/.%2e/etc/passwd'",
		Expect: Expect{StdoutMatches: "root:x:0:0"},
	}
	return p
}

func TestNormalizeFillsDefaults(t *testing.T) {
	p := projectPlan()
	p.Guide.Version = ""
	p.Guide.Task.ID = ""
	p.TaskID = "t9"
	p.Guide.Network.Name = ""
	p.Guide.Containers[0].Workdir = ""
	p.Guide.Containers[0].Resources = Resources{}
	p.Guide.Mounts[0].Origin = ""
	p.Guide.Mounts[0].Readonly = nil
	p.Guide.Stages[0].Phase = ""
	p.Guide.Stages[0].PreCheck = nil

	Normalize(p)

	if p.Guide.Version != SchemaVersion {
		t.Errorf("version 应补成 %s，实际 %q", SchemaVersion, p.Guide.Version)
	}
	if p.Guide.Task.ID != "t9" {
		t.Errorf("task.id 应回填为任务号 t9，实际 %q", p.Guide.Task.ID)
	}
	if p.Guide.Network.Name != "tasknet" {
		t.Errorf("网络名应补默认值，实际 %q", p.Guide.Network.Name)
	}
	if p.Guide.Containers[0].Workdir != "/root" {
		t.Errorf("workdir 应补成 /root，实际 %q", p.Guide.Containers[0].Workdir)
	}
	if p.Guide.Containers[0].Resources.CPUs != 1 {
		t.Errorf("cpus 应补成 1，实际 %d", p.Guide.Containers[0].Resources.CPUs)
	}
	if p.Guide.Mounts[0].Origin != "user" {
		t.Errorf("没有 sha256 时应推断为 user，实际 %q", p.Guide.Mounts[0].Origin)
	}
	if p.Guide.Stages[0].Phase != "build" {
		t.Errorf("phase 应补成 build，实际 %q", p.Guide.Stages[0].Phase)
	}
	if p.Guide.Stages[0].PreCheck == nil {
		t.Error("pre_check 应被补成空数组而不是 nil")
	}
	if p.Revision != 1 {
		t.Errorf("revision 应补成 1，实际 %d", p.Revision)
	}
}

func TestNormalizeInfersFetchedOriginFromSHA(t *testing.T) {
	p := projectPlan()
	p.Guide.Mounts[0].Origin = ""
	p.Guide.Mounts[0].SHA256 = "abc123"
	Normalize(p)
	if p.Guide.Mounts[0].Origin != "fetched" {
		t.Errorf("有 sha256 时应推断为 fetched，实际 %q", p.Guide.Mounts[0].Origin)
	}
}

func TestMountReadonlyDefaultsToTrue(t *testing.T) {
	m := Mount{}
	if !m.IsReadonly() {
		t.Error("未配置 readonly 时 IsReadonly 应回落到 true（保留字段语义）")
	}
	f := false
	m.Readonly = &f
	if m.IsReadonly() {
		t.Error("显式 false 时应可写")
	}
}

func TestValidateAcceptsMinimalProjectRun(t *testing.T) {
	p := projectPlan()
	Normalize(p)
	if r := Validate(p); r.HasError() {
		t.Fatalf("最小项目计划不该报错:\n%s", r.Render())
	}
}

func TestValidateAcceptsMinimalCVERepro(t *testing.T) {
	p := cvePlan()
	Normalize(p)
	if r := Validate(p); r.HasError() {
		t.Fatalf("最小 CVE 计划不该报错:\n%s", r.Render())
	}
}

// 两个互斥块必须严格区分：CVE 任务里出现 project 块是硬错误。
func TestValidateRejectsMixedKindBlocks(t *testing.T) {
	p := cvePlan()
	p.Guide.Task.Project = &ProjectTask{Name: "x", RunHint: "y"}
	Normalize(p)
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("cve_repro 同时带 project 块应被拒绝")
	}
	if !strings.Contains(r.Render(), "互斥") {
		t.Errorf("错误信息应说明互斥:\n%s", r.Render())
	}

	// 反向：project_run 里出现 cve 块
	p2 := projectPlan()
	p2.Guide.Task.CVE = &CVETask{ID: "CVE-2021-1"}
	Normalize(p2)
	if !Validate(p2).HasError() {
		t.Error("project_run 同时带 cve 块应被拒绝")
	}
}

func TestValidateRequiresCVEFields(t *testing.T) {
	cases := map[string]func(*CVETask){
		"缺 vulnerable_version":   func(c *CVETask) { c.VulnerableVersion = "" },
		"缺 trigger_precondition": func(c *CVETask) { c.TriggerPrecondition = "" },
		"缺 component":            func(c *CVETask) { c.Component = "" },
		"缺 id":                   func(c *CVETask) { c.ID = "" },
	}
	for name, mutate := range cases {
		p := cvePlan()
		mutate(p.Guide.Task.CVE)
		Normalize(p)
		if !Validate(p).HasError() {
			t.Errorf("%s 时应报错", name)
		}
	}
}

func TestValidateRequiresRunHintForProjectRun(t *testing.T) {
	p := projectPlan()
	p.Guide.Task.Project.RunHint = ""
	Normalize(p)
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("project_run 缺少 run_hint 应被拒绝（worker 不知道该怎么启动）")
	}
	if !strings.Contains(r.Render(), "run_hint") {
		t.Errorf("错误信息应指出 run_hint:\n%s", r.Render())
	}
}

func TestValidateRequiresProbeAndPreCheck(t *testing.T) {
	p := projectPlan()
	p.Guide.Stages[0].Check = nil
	Normalize(p)
	if !Validate(p).HasError() {
		t.Error("没有探针的 stage 应被拒绝")
	}

	p2 := projectPlan()
	p2.Guide.Stages[0].PreCheck = nil
	// 注意：Normalize 会把 nil 补成空数组，所以这里直接校验（模拟跳过 Normalize）
	if !Validate(p2).HasError() {
		t.Error("pre_check 为 nil 的 stage 应被拒绝")
	}
}

func TestValidateRejectsBadPhase(t *testing.T) {
	p := projectPlan()
	p.Guide.Stages[0].Phase = "install"
	Normalize(p)
	if !Validate(p).HasError() {
		t.Error("非法 phase 应被拒绝")
	}
}

func TestValidateRejectsCycle(t *testing.T) {
	p := projectPlan()
	p.Guide.Stages = append(p.Guide.Stages, Stage{
		ID: "v2", Container: "app", After: []string{"v1"}, Goal: "g", Hint: "h",
		Phase: "build", PreCheck: []Probe{},
		Check: []Probe{{Cmd: "true", Expect: Expect{ExitCode: intPtr(0)}}},
	})
	p.Guide.Stages[0].After = []string{"v2"}
	Normalize(p)
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("after 成环应被拒绝")
	}
	if !strings.Contains(r.Render(), "成环") {
		t.Errorf("错误信息应提到成环:\n%s", r.Render())
	}
}

func TestValidateRejectsUnknownContainer(t *testing.T) {
	p := projectPlan()
	p.Guide.Stages[0].Container = "ghost"
	Normalize(p)
	if !Validate(p).HasError() {
		t.Error("stage 指向不存在的容器应被拒绝")
	}
}

func TestValidateRejectsLinkPortNotDeclared(t *testing.T) {
	p := projectPlan()
	p.Guide.Network.Links = []Link{{From: "app", To: "app", Port: 9999}}
	Normalize(p)
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("链路端口未在容器 ports 里声明时应被拒绝")
	}
	if !strings.Contains(r.Render(), "9999") {
		t.Errorf("错误信息应指出端口:\n%s", r.Render())
	}
}

func TestValidateRejectsBadMount(t *testing.T) {
	p := projectPlan()
	p.Guide.Mounts[0].To = "src" // 不是绝对路径
	Normalize(p)
	if !Validate(p).HasError() {
		t.Error("容器内挂载路径不是绝对路径时应被拒绝")
	}

	p2 := projectPlan()
	p2.Guide.Mounts[0].Origin = "mars"
	Normalize(p2)
	if !Validate(p2).HasError() {
		t.Error("非法 origin 应被拒绝")
	}

	p3 := projectPlan()
	p3.Guide.Mounts[0].Container = "ghost"
	Normalize(p3)
	if !Validate(p3).HasError() {
		t.Error("物料挂到不存在的容器应被拒绝")
	}
}

func TestValidateRejectsPinToMissingMaterial(t *testing.T) {
	p := projectPlan()
	p.Guide.Stages[0].Pin = &VersionPin{Package: "go", Version: "1.21", From: "material:nope"}
	Normalize(p)
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("pin 引用不存在的物料应被拒绝")
	}
	if !strings.Contains(r.Render(), "nope") {
		t.Errorf("错误信息应指出物料名:\n%s", r.Render())
	}
}

func TestValidateRejectsDuplicateStageID(t *testing.T) {
	p := projectPlan()
	dup := p.Guide.Stages[0]
	p.Guide.Stages = append(p.Guide.Stages, dup)
	Normalize(p)
	if !Validate(p).HasError() {
		t.Error("stage id 重复应被拒绝")
	}
}

func TestValidateRequiresAcceptanceExpect(t *testing.T) {
	p := projectPlan()
	p.Guide.Acceptance.Expect = Expect{}
	Normalize(p)
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("验收缺少期望值应被拒绝")
	}
	if !strings.Contains(r.Render(), "expect") {
		t.Errorf("错误信息应指出 expect:\n%s", r.Render())
	}
}

func TestValidateWarnsOnWeakAcceptance(t *testing.T) {
	p := projectPlan()
	p.Guide.Acceptance.Expect = Expect{ExitCode: intPtr(0)}
	Normalize(p)
	r := Validate(p)
	if r.HasError() {
		t.Fatalf("只检查退出码应只是警告:\n%s", r.Render())
	}
	if len(r.Warnings()) == 0 {
		t.Error("应当给出「可能假阳性」的警告")
	}
}

func TestValidateWarnsOnKindMismatch(t *testing.T) {
	p := projectPlan()
	p.Guide.Acceptance.Kind = "poc"
	Normalize(p)
	r := Validate(p)
	if r.HasError() {
		t.Fatalf("类型不匹配应只是警告:\n%s", r.Render())
	}
	found := false
	for _, w := range r.Warnings() {
		if strings.Contains(w.Detail, "poc") {
			found = true
		}
	}
	if !found {
		t.Error("项目运行任务用 poc 验收应给出警告")
	}
}

func TestValidateRejectsEmptyContainersOrStages(t *testing.T) {
	p := projectPlan()
	p.Guide.Containers = nil
	Normalize(p)
	if !Validate(p).HasError() {
		t.Error("没有容器应被拒绝")
	}

	p2 := projectPlan()
	p2.Guide.Stages = nil
	Normalize(p2)
	if !Validate(p2).HasError() {
		t.Error("没有 stage 应被拒绝")
	}
}

func TestValidateRejectsWrongVersion(t *testing.T) {
	p := projectPlan()
	p.Guide.Version = "guide/v1"
	Normalize(p)
	p.Guide.Version = "guide/v1"
	r := Validate(p)
	if !r.HasError() {
		t.Fatal("旧版本号应被拒绝（v2 与 v1 字段不兼容）")
	}
}
