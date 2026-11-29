package scheduler

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"envgear/internal/contracts"
)

func usageRunState(t *testing.T, kind string) *RunState {
	t.Helper()
	plan := &contracts.Plan{
		TaskID: "t1",
		Guide: contracts.Guide{
			Version: contracts.SchemaVersion,
			Task: contracts.Task{
				ID:      "t1",
				Kind:    kind,
				Summary: "示例任务",
			},
			Containers: []contracts.Container{
				{Name: "app", Image: "debian:12", Role: "service", Ports: []int{8000}},
			},
			Network: contracts.Network{
				Name:    "net",
				Publish: []contracts.Publish{{Container: "app", HostPort: 0, ContainerPort: 8000}},
			},
		},
	}
	st := &RunState{
		Task:           &Task{ID: "t1"},
		OutDir:         t.TempDir(),
		Plan:           plan,
		ContainerNames: map[string]string{"app": "proj-app"},
		HostPorts:      map[string]map[int]int{"app": {8000: 36955}},
		Log:            slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		Acceptance: &AcceptanceResult{
			State:  AcceptancePass,
			Reason: "验收断言全部满足",
		},
	}
	return st
}

// CVE 模板：触发命令要用**宿主端口**，不是容器内端口。
func TestWriteUsageCVETemplate(t *testing.T) {
	st := usageRunState(t, "cve_repro")
	st.Plan.Guide.Task.CVE = &contracts.CVETask{
		ID: "CVE-2021-26120", Component: "Smarty", VulnerableVersion: "3.1.38",
		PatchVersion: "3.1.39", TriggerPrecondition: "应用把用户可控模板交给 Smarty 渲染",
	}
	st.Plan.Guide.Mounts = []contracts.Mount{
		{Name: "poc-harness", Container: "app", LocalPath: "/host/poc", To: "/poc/cve.php", Origin: "fetched"},
	}
	st.Plan.Guide.Acceptance = contracts.Acceptance{
		Kind: "poc", RunIn: "app", Cmd: "php -r '...'",
		Expect: contracts.Expect{StdoutMatches: "uid="},
	}
	st.Plan.Guide.Usage = contracts.Usage{
		Entry: contracts.UsageEntry{Container: "app", Path: "/poc", Desc: "靶场目录"},
		POC: &contracts.UsagePOC{
			Harness:     "material:poc-harness",
			TriggerHTTP: "GET /cve.php?poc=string:%7Bfunction...",
			TriggerCLI:  "php /poc/cve.php /src/smarty-3.1.38/libs",
			Expect:      "uid=0(root)",
			Negative: &contracts.UsageNegative{
				Cmd: "php /poc/cve.php /src/smarty-3.1.39/libs", Expect: "SMARTY_BLOCKED",
			},
		},
		Notes: []string{"payload 需要 URL 编码"},
	}

	WriteUsage(st)

	raw, err := os.ReadFile(filepath.Join(st.OutDir, "USAGE.md"))
	if err != nil {
		t.Fatalf("应生成 USAGE.md: %v", err)
	}
	out := string(raw)

	for _, want := range []string{
		"CVE-2021-26120",           // 漏洞编号
		"3.1.38",                   // 脆弱版
		"3.1.39",                   // 修复版
		"proj-app",                 // 实际容器名
		"http://127.0.0.1:36955/",  // 入口用宿主端口
		"docker exec -it proj-app", // 怎么进容器
		"/poc/cve.php",             // harness 的容器内路径
		"php /poc/cve.php /src/smarty-3.1.38/libs",
		"SMARTY_BLOCKED", // 修复版对照
		"payload 需要 URL 编码",
		"pass", // 验收结论
	} {
		if !strings.Contains(out, want) {
			t.Errorf("USAGE.md 缺少 %q\n---\n%s", want, out)
		}
	}
	// 触发 URL 必须是宿主端口，不能出现容器内端口 8000
	if strings.Contains(out, "127.0.0.1:8000") {
		t.Errorf("触发地址不该用容器内端口:\n%s", out)
	}
}

// 项目模板：列出多个入口 + 宿主地址。
func TestWriteUsageProjectTemplate(t *testing.T) {
	st := usageRunState(t, "project_run")
	st.Plan.Guide.Task.Project = &contracts.ProjectTask{
		Name: "paopao-ce", Language: "go", BuildSystem: "go build",
		RunHint: "docker compose up",
	}
	st.Plan.Guide.Acceptance = contracts.Acceptance{
		Kind: "script", RunIn: "app", Cmd: "wget -q -O - http://127.0.0.1:8000/ | grep -q '<title>'",
		Expect: contracts.Expect{ExitCode: intPtr(0)},
	}
	st.Plan.Guide.Usage = contracts.Usage{
		Entry: contracts.UsageEntry{Container: "app", Path: "/", Desc: "站点首页"},
		Access: []contracts.UsageAccess{
			{Container: "app", Port: 8000, Path: "/", Desc: "首页"},
			{Container: "app", Port: 8000, Path: "/api/v1/posts", Desc: "API"},
		},
	}

	WriteUsage(st)

	raw, err := os.ReadFile(filepath.Join(st.OutDir, "USAGE.md"))
	if err != nil {
		t.Fatalf("应生成 USAGE.md: %v", err)
	}
	out := string(raw)
	for _, want := range []string{
		"paopao-ce", "docker compose up",
		"http://127.0.0.1:36955/",
		"http://127.0.0.1:36955/api/v1/posts",
		"首页", "API",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("USAGE.md 缺少 %q\n---\n%s", want, out)
		}
	}
}

// 没有 usage 块时安静跳过，不生成误导性的文件。
func TestWriteUsageSkipsWithoutBlock(t *testing.T) {
	st := usageRunState(t, "project_run")
	WriteUsage(st)
	if _, err := os.Stat(filepath.Join(st.OutDir, "USAGE.md")); err == nil {
		t.Error("没有 usage 块时不该生成 USAGE.md")
	}
}

// 端口没发布到宿主时，如实说明要在容器内访问，而不是编一个地址。
func TestWriteUsageWithoutPublishedPort(t *testing.T) {
	st := usageRunState(t, "project_run")
	st.HostPorts = nil
	st.Plan.Guide.Usage = contracts.Usage{
		Entry:  contracts.UsageEntry{Container: "app", Path: "/"},
		Access: []contracts.UsageAccess{{Container: "app", Port: 8000, Path: "/"}},
	}
	WriteUsage(st)
	raw, err := os.ReadFile(filepath.Join(st.OutDir, "USAGE.md"))
	if err != nil {
		t.Fatalf("应生成 USAGE.md: %v", err)
	}
	out := string(raw)
	if strings.Contains(out, "http://127.0.0.1:0") {
		t.Errorf("不该出现端口 0 的假地址:\n%s", out)
	}
	if !strings.Contains(out, "未发布到宿主") {
		t.Errorf("应说明端口未发布:\n%s", out)
	}
}

// usage 块要能覆盖两类任务的必填约束：项目部署必须有 access，CVE 必须有 poc。
func TestUsageValidation(t *testing.T) {
	base := func(kind string) *contracts.Plan {
		return &contracts.Plan{
			Decision: "proceed",
			Guide: contracts.Guide{
				Version: contracts.SchemaVersion,
				Task:    contracts.Task{ID: "t1", Kind: kind, Summary: "x"},
				Containers: []contracts.Container{
					{Name: "app", Image: "debian:12", Ports: []int{8000}},
				},
				Network: contracts.Network{
					Name:    "net",
					Publish: []contracts.Publish{{Container: "app", ContainerPort: 8000}},
				},
				Stages: []contracts.Stage{{
					ID: "v1", Container: "app", Phase: "build", Goal: "g", Hint: "h",
					PreCheck: []contracts.Probe{},
					Check:    []contracts.Probe{{Cmd: "true", Expect: contracts.Expect{ExitCode: intPtr(0)}}},
				}},
				Acceptance: contracts.Acceptance{
					Kind: "script", RunIn: "app", Cmd: "true",
					Expect: contracts.Expect{ExitCode: intPtr(0)},
				},
			},
		}
	}

	// 项目任务缺 access → 报错
	p := base("project_run")
	p.Guide.Task.Project = &contracts.ProjectTask{Name: "p", RunHint: "x"}
	p.Guide.Usage = contracts.Usage{Entry: contracts.UsageEntry{Container: "app"}}
	if !contracts.Validate(p).HasError() {
		t.Error("项目任务没有 access 应当报错")
	}

	// 补上合法 access → 通过
	p.Guide.Usage.Access = []contracts.UsageAccess{{Container: "app", Port: 8000, Path: "/"}}
	if contracts.Validate(p).HasError() {
		t.Errorf("合法 access 不该报错: %v", contracts.Validate(p).Errors())
	}

	// access 指向未发布的端口 → 报错
	p.Guide.Usage.Access = []contracts.UsageAccess{{Container: "app", Port: 9999}}
	if !contracts.Validate(p).HasError() {
		t.Error("access 端口未声明应当报错")
	}

	// CVE 任务：poc 块 + 合法 harness
	c := base("cve_repro")
	c.Guide.Task.CVE = &contracts.CVETask{
		ID: "CVE-2021-26120", Component: "Smarty", VulnerableVersion: "3.1.38",
		PatchVersion: "3.1.39", TriggerPrecondition: "x", POCSource: "inline",
	}
	c.Guide.Acceptance = contracts.Acceptance{
		Kind: "poc", RunIn: "app", Cmd: "true",
		Expect: contracts.Expect{StdoutMatches: "uid="},
	}
	c.Guide.Mounts = []contracts.Mount{{Name: "h", Container: "app", LocalPath: "/host/h", To: "/poc", Origin: "fetched"}}
	c.Guide.Usage = contracts.Usage{
		Entry: contracts.UsageEntry{Container: "app"},
		POC: &contracts.UsagePOC{
			Harness: "material:h", TriggerCLI: "php /poc/x.php",
			Negative: &contracts.UsageNegative{Cmd: "php /poc/x.php 3.1.39"},
		},
	}
	if contracts.Validate(c).HasError() {
		t.Errorf("合法 CVE usage 不该报错: %v", contracts.Validate(c).Errors())
	}

	// harness 指向不存在的物料 → 报错
	c.Guide.Usage.POC.Harness = "material:not-exist"
	if !contracts.Validate(c).HasError() {
		t.Error("harness 指向未声明物料应当报错")
	}
}

// 端口映射采集：从 `docker port` 输出里解析（纯函数级别验证解析逻辑）。
func TestHostURLUsesHostPort(t *testing.T) {
	st := usageRunState(t, "project_run")
	if got := hostURL(st, "app", 8000, "/admin"); got != "http://127.0.0.1:36955/admin" {
		t.Errorf("hostURL 应回填宿主端口，实际 %q", got)
	}
	if got := hostURL(st, "app", 9999, "/"); got != "" {
		t.Errorf("未发布端口应返回空，实际 %q", got)
	}
}
