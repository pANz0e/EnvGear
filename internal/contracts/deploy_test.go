package contracts

import "testing"

// official 模式：给全 compose + 服务映射就应当通过，且允许没有 stage。
func TestValidateOfficialDeploy(t *testing.T) {
	plan := &Plan{
		Decision: "proceed",
		Guide: Guide{
			Version: SchemaVersion,
			Task: Task{
				ID: "t1", Kind: "project_run", Summary: "部署并运行",
				Project: &ProjectTask{Name: "paopao-ce", Language: "go", RunHint: "docker compose up"},
			},
			Deploy: Deploy{
				Mode:        DeployOfficial,
				ComposeFile: "src/paopao-ce/docker-compose.yml",
				Services: []DeployService{
					{Service: "web", As: "app", Port: 8008, Ready: "wget -q -O - http://127.0.0.1:8008/ >/dev/null"},
				},
			},
			Containers: []Container{{Name: "app", Image: "rocboss/paopao-ce:0.5.0"}},
			Mounts:     []Mount{{Name: "src", Container: "app", LocalPath: "/m/src", To: "/src", Origin: "fetched"}},
			Network:    Network{Name: "net"},
			Stages:     nil, // official 模式允许没有 stage
			Acceptance: Acceptance{
				Kind: "script", RunIn: "app",
				Cmd:    "curl -s http://127.0.0.1:8008/ | grep -q '<title>'",
				Expect: Expect{ExitCode: intPtrLocal(0)},
			},
			Budget: Budget{MaxWallClockSec: 600},
		},
	}
	rep := Validate(plan)
	if rep.HasError() {
		t.Fatalf("official 计划不该报错: %v", rep.Errors())
	}
	if plan.Guide.Deploy.Mode != DeployOfficial {
		t.Errorf("模式应归一为 official，实际 %q", plan.Guide.Deploy.Mode)
	}
}

// official 模式缺 compose_file 必须报错。
func TestValidateOfficialRequiresCompose(t *testing.T) {
	plan := officialPlan()
	plan.Guide.Deploy.ComposeFile = ""
	if rep := Validate(plan); !rep.HasError() {
		t.Fatal("缺 compose_file 应报错")
	}
}

// official 模式不许出现 worker 里程碑（它根本不派发 worker）。
func TestValidateOfficialRejectsWorkerStage(t *testing.T) {
	plan := officialPlan()
	plan.Guide.Stages = []Stage{{
		ID: "v1", Container: "app", Phase: "build", Goal: "不该存在",
		Check: []Probe{{Cmd: "true", Expect: Expect{ExitCode: intPtrLocal(0)}}},
	}}
	if rep := Validate(plan); !rep.HasError() {
		t.Fatal("official 模式下 worker stage 应被拒")
	}
}

// 服务映射里的逻辑名必须同时出现在 containers 里，否则探针无处可寻。
func TestValidateOfficialRequiresContainerForService(t *testing.T) {
	plan := officialPlan()
	plan.Guide.Deploy.Services[0].As = "not-declared"
	if rep := Validate(plan); !rep.HasError() {
		t.Fatal("服务映射指向未声明的容器应报错")
	}
}

// CVE：poc_source 指向不存在的物料必须报错（验收要用的 PoC 不在环境里 = 复现不可信）。
func TestValidateRejectsPoCWithoutMaterial(t *testing.T) {
	plan := &Plan{
		Decision: "proceed",
		Guide: Guide{
			Version: SchemaVersion,
			Task: Task{
				ID: "t1", Kind: "cve_repro", Summary: "复现",
				CVE: &CVETask{
					ID: "CVE-2021-44228", Component: "log4j",
					VulnerableVersion: "2.14.1", TriggerPrecondition: "JNDI 可达",
					POCSource: "poc-jar",
				},
			},
			Containers: []Container{{Name: "victim", Image: "eclipse-temurin:11-jdk"}},
			Network:    Network{Name: "net"},
			Acceptance: Acceptance{
				Kind: "poc", RunIn: "victim", Cmd: "java -jar /poc/exploit.jar",
				Expect: Expect{StdoutMatches: "callback"},
			},
		},
	}
	if rep := Validate(plan); !rep.HasError() {
		t.Fatal("poc_source 指向未声明物料应报错")
	}

	// 声明了对应物料就应当通过（CVE 任务仍然需要里程碑，这里补一个最小的）。
	plan.Guide.Mounts = []Mount{{
		Name: "poc-jar", Container: "victim", LocalPath: "/m/poc.jar", To: "/poc/exploit.jar", Origin: "user",
	}}
	plan.Guide.Stages = []Stage{{
		ID: "v1", Container: "victim", Phase: "build", Goal: "环境就绪",
		Hint: "安装 JDK 与 PoC 依赖", PreCheck: []Probe{},
		Check: []Probe{{Cmd: "test -x /bin/sh", Expect: Expect{ExitCode: intPtrLocal(0)}}},
	}}
	if rep := Validate(plan); rep.HasError() {
		t.Fatalf("声明了 PoC 物料后不该报错: %v", rep.Errors())
	}
}

func officialPlan() *Plan {
	return &Plan{
		Decision: "proceed",
		Guide: Guide{
			Version: SchemaVersion,
			Task: Task{
				ID: "t1", Kind: "project_run", Summary: "x",
				Project: &ProjectTask{Name: "p", Language: "go", RunHint: "compose up"},
			},
			Deploy: Deploy{
				Mode:        DeployOfficial,
				ComposeFile: "src/p/docker-compose.yml",
				Services:    []DeployService{{Service: "web", As: "app", Port: 8008}},
			},
			Containers: []Container{{Name: "app", Image: "p:1.0"}},
			Network:    Network{Name: "net"},
			Acceptance: Acceptance{
				Kind: "script", RunIn: "app", Cmd: "true",
				Expect: Expect{ExitCode: intPtrLocal(0)},
			},
		},
	}
}

func intPtrLocal(v int) *int { return &v }
