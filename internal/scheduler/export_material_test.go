package scheduler

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"envgear/internal/contracts"
)

// readFile 读文件内容，失败即终止测试。
func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return string(raw)
}

// 「项目必须产出 Dockerfile」：一个只有物料的容器也要出镜像。
//
// 这类容器（CVE 复现最常见）把所有内容都放在物料里，worker 只做核对，
// 因此配方里一条 build/runtime 命令都没有。之前这种容器会被直接跳过，
// 结果用户拿到「验收通过但没有任何镜像」的环境。
func TestMaterialOnlyContainerStillExports(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "php:7.4-cli", Ports: []int{8000}}
	mounts := []contracts.Mount{
		{Name: "poc", Container: "app", To: "/poc"},
		{Name: "vuln-libs", Container: "app", To: "/src/vuln-libs"},
		{Name: "other-container", Container: "db", To: "/var/lib/postgresql"},
	}
	// 全是 probe（核对版本），没有任何 build/runtime 命令
	entries := []RecipeEntry{
		specEntry(1, "app", "v1", "build", "probe", "ls -la /src/vuln-libs"),
		specEntry(2, "app", "v2", "verify", "build", "/usr/local/bin/php /poc/cve.php /src/vuln-libs"),
	}

	spec := buildExportSpec(c, mounts, entries, nil, "")

	if spec.MaterialOnly {
		t.Fatalf("有命令时不应标记 MaterialOnly")
	}
	if !spec.OnlyObservations {
		t.Fatalf("全是 probe/verify 时应标记 OnlyObservations")
	}
	if len(spec.All) != 2 {
		t.Fatalf("所有成功命令都应保留在 All 里，实际 %d 条", len(spec.All))
	}
	if len(spec.Materials) != 2 {
		t.Fatalf("只应包含本容器的物料，实际 %d 份", len(spec.Materials))
	}
	for _, m := range spec.Materials {
		if !m.Referenced {
			t.Errorf("OnlyObservations 时所有物料都必须 COPY（%s 被标成未引用）", m.Name)
		}
	}

	body := spec.prompt()
	for _, want := range []string{
		"有命令，但看起来都是只读观测",
		"必须让容器常驻", // 不能产出会立即退出的 CMD
		"sleep",   // 兜底方案要写清楚
	} {
		if !strings.Contains(body, want) {
			t.Errorf("提示词里缺少 %q\n---\n%s", want, body)
		}
	}
}

// 计划声明了入口命令时，提示词要把它当作 CMD 的来源。
func TestSpecPromptCarriesEntryCmd(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "php:7.4-cli", Ports: []int{8000}}
	entries := []RecipeEntry{specEntry(1, "app", "v1", "build", "probe", "php -v")}

	spec := buildExportSpec(c, nil, entries, nil, "/usr/local/bin/php -S 0.0.0.0:8000 -t /poc")
	body := spec.prompt()

	if !strings.Contains(body, "php -S 0.0.0.0:8000") {
		t.Errorf("提示词应带上计划声明的入口命令\n---\n%s", body)
	}
	if !strings.Contains(body, "启动方式") {
		t.Errorf("提示词应有「启动方式」一节\n---\n%s", body)
	}
}

// 没有入口命令时不能凭空编，要明确给出常驻兜底方案。
func TestSpecPromptWithoutEntryCmd(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "php:7.4-cli"}
	entries := []RecipeEntry{specEntry(1, "app", "v1", "build", "probe", "php -v")}

	spec := buildExportSpec(c, nil, entries, nil, "")
	body := spec.prompt()

	if !strings.Contains(body, "计划没有声明入口命令") {
		t.Errorf("没有入口命令时应如实说明\n---\n%s", body)
	}
	if strings.Contains(body, "计划声明该容器的入口命令是") {
		t.Errorf("不该声称有入口命令\n---\n%s", body)
	}
}

// 纯物料容器必须写 CMD；只有基础设施镜像允许继承。
func TestValidateDockerfileRequiresKeepAliveCmd(t *testing.T) {
	spec := &exportSpec{Container: "app", Base: "php:7.4-cli", MaterialOnly: true,
		Materials: []exportMaterial{{Name: "poc", To: "/poc", CtxPath: "materials/poc", Referenced: true}}}

	bare := "FROM php:7.4-cli\nCOPY materials/poc /poc\n"
	if err := validateDockerfile(bare, spec); err == nil {
		t.Error("纯物料容器没有 CMD 应当被拒（镜像会启动即退出）")
	}

	withCmd := "FROM php:7.4-cli\nCOPY materials/poc /poc\nCMD [\"sleep\",\"infinity\"]\n"
	if err := validateDockerfile(withCmd, spec); err != nil {
		t.Errorf("带常驻 CMD 的片段应当通过: %v", err)
	}

	// 数据库镜像自带入口，允许继承
	infra := &exportSpec{Container: "db", Base: "postgres:16", MaterialOnly: true}
	if err := validateDockerfile("FROM postgres:16\n", infra); err != nil {
		t.Errorf("基础设施镜像应允许继承 CMD: %v", err)
	}

	// 但有运行命令的容器即使是基础设施镜像也必须自己写 CMD
	infraRuntime := &exportSpec{Container: "db", Base: "postgres:16", MaterialOnly: false,
		Runtime: []exportCommand{{Stage: "v2", Phase: "runtime", Command: "pg_ctl start"}}}
	if err := validateDockerfile("FROM postgres:16\n", infraRuntime); err == nil {
		t.Error("有运行命令时必须显式写 CMD")
	}

	// cve_repro 也不能忽略计划声明的 entry.cmd：0279 的导出漏了 CMD，
	// 镜像继承 php-apache 的 apache2-foreground，验收时端口被抢占。
	cve := &exportSpec{Container: "app", Base: "saiti1/task-0279:base", TaskKind: "cve_repro",
		EntryCmd: "sleep infinity"}
	if err := validateDockerfile("FROM saiti1/task-0279:base\nRUN true\n", cve); err == nil {
		t.Error("计划声明了 entry.cmd 时必须显式写 CMD/ENTRYPOINT")
	}
	withEntryCmd := "FROM saiti1/task-0279:base\nRUN true\nCMD [\"sleep\",\"infinity\"]\n"
	if err := validateDockerfile(withEntryCmd, cve); err != nil {
		t.Errorf("带 entry CMD 的 cve 镜像应当通过: %v", err)
	}
}

// 导出 compose 的 depends_on 条件要按 Dockerfile 实际是否带 HEALTHCHECK 决定，
// 而不是按计划的 ready_check——否则会出现 service_healthy 指向没有 healthcheck 的容器。
func TestExportComposeDependencyCondition(t *testing.T) {
	g := &contracts.Guide{
		Version: contracts.SchemaVersion,
		Task:    contracts.Task{ID: "t1", Kind: "project_run", Summary: "x"},
		Containers: []contracts.Container{
			{Name: "app", Image: "x", Ports: []int{80}, StartAfter: []string{"db", "cache"},
				ReadyCheck: &contracts.Probe{Cmd: "true", Expect: contracts.Expect{ExitCode: intPtr(0)}}},
			{Name: "db", Image: "postgres:16"},
			{Name: "cache", Image: "redis:7"},
		},
		Network: contracts.Network{Name: "env"},
	}
	plans := []*exportSpec{
		{Container: "app", Base: "x", HasHealthcheck: true},
		{Container: "db", Base: "postgres:16", HasHealthcheck: false},
		{Container: "cache", Base: "redis:7", HasHealthcheck: false},
	}
	deps := map[string][]string{"app": {"db", "cache"}}

	conds := func(path string) map[string]string {
		t.Helper()
		raw := readFile(t, path)
		var cf exportCompose
		if err := yaml.Unmarshal([]byte(raw), &cf); err != nil {
			t.Fatalf("解析导出 compose 失败: %v\n%s", err, raw)
		}
		out := map[string]string{}
		for name, dep := range cf.Services["app"].DependsOn {
			out[name] = dep.Condition
		}
		return out
	}

	path, err := writeExportCompose(t.TempDir(), "t1", g, plans, deps)
	if err != nil {
		t.Fatal(err)
	}
	got := conds(path)
	if got["db"] != "service_started" || got["cache"] != "service_started" {
		t.Errorf("没有 HEALTHCHECK 时依赖条件必须是 service_started，实际 %v", got)
	}

	// 有一个真的带 HEALTHCHECK 时，只有它用 service_healthy
	plans[1].HasHealthcheck = true
	path2, err := writeExportCompose(t.TempDir(), "t1", g, plans, deps)
	if err != nil {
		t.Fatal(err)
	}
	got2 := conds(path2)
	if got2["db"] != "service_healthy" {
		t.Errorf("db 带 HEALTHCHECK 时应为 service_healthy，实际 %v", got2)
	}
	if got2["cache"] != "service_started" {
		t.Errorf("cache 没有 HEALTHCHECK 时应保持 service_started，实际 %v", got2)
	}
}
