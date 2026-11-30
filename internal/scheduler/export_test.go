package scheduler

import (
	"strings"
	"testing"

	"envgear/internal/contracts"
)

// -----------------------------------------------------------------------------
// 容器事实（exportSpec）：调度器唯一负责的部分
// -----------------------------------------------------------------------------

func specEntry(seq int, container, stage, phase, kind, cmd string) RecipeEntry {
	return RecipeEntry{Seq: seq, Container: container, Stage: stage, Phase: phase, Kind: kind, Command: cmd}
}

// 事实清单只做分类，不改写命令文本。
func TestBuildExportSpecClassifies(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "golang:1.25", Ports: []int{8080}}
	mounts := []contracts.Mount{
		{Name: "src", Container: "app", To: "/src"},
		{Name: "unused", Container: "app", To: "/opt/unused"},
	}
	entries := []RecipeEntry{
		specEntry(1, "app", "v1", "build", "probe", "ls -la /src"),
		specEntry(2, "app", "v1", "build", "build", "cd /src && go build -o /src/bin/app ./cmd"),
		specEntry(3, "app", "v2", "verify", "probe", "test -x /src/bin/app"),
		specEntry(4, "app", "v3", "runtime", "build", "psql postgres://u:p@db:5432/x -c 'select 1'"),
		specEntry(5, "app", "v4", "runtime", "build", "cd /src && ./bin/app --listen 0.0.0.0:8080"),
	}

	spec := buildExportSpec(c, mounts, entries, []string{"db"}, "")

	if len(spec.Build) != 1 || !strings.Contains(spec.Build[0].Command, "go build") {
		t.Errorf("构建命令应只保留 kind=build 且不跨容器的：%+v", spec.Build)
	}
	if len(spec.Unbuildable) != 1 || !strings.Contains(spec.Unbuildable[0].Command, "db:5432") {
		t.Errorf("连 peer 的命令应归入 Unbuildable：%+v", spec.Unbuildable)
	}
	if len(spec.Runtime) != 1 || !strings.Contains(spec.Runtime[0].Command, "--listen") {
		t.Errorf("运行阶段命令应单独归类：%+v", spec.Runtime)
	}
	// 启动顺序只依赖「最后一条 runtime 命令所在的 stage」
	if spec.LaunchStage != "v4" {
		t.Errorf("LaunchStage 应为 v4，实际 %q", spec.LaunchStage)
	}
	// 命令一个字都不该被改写
	if spec.Runtime[0].Command != "cd /src && ./bin/app --listen 0.0.0.0:8080" {
		t.Errorf("命令不应被改写，实际 %q", spec.Runtime[0].Command)
	}
	// 物料引用标记
	ref := map[string]bool{}
	for _, m := range spec.Materials {
		ref[m.Name] = m.Referenced
	}
	if !ref["src"] {
		t.Error("被命令引用的物料应标记 Referenced")
	}
	if ref["unused"] {
		t.Error("没被引用的物料不该标记 Referenced")
	}
	if len(spec.Materials) > 0 && !strings.HasPrefix(spec.Materials[0].CtxPath, "materials/") {
		t.Errorf("物料应给出构建上下文路径，实际 %q", spec.Materials[0].CtxPath)
	}
}

// probe 一律不进环境构建；旧配方（没有 kind）退回字面启发式。
func TestBuildExportSpecDropsProbes(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "debian:12"}
	entries := []RecipeEntry{
		specEntry(1, "app", "v1", "build", "probe", "cat /etc/os-release"),
		specEntry(2, "app", "v1", "build", "", "apt-get install -y curl"),
		specEntry(3, "app", "v1", "build", "", "ls -la /etc"),
	}
	spec := buildExportSpec(c, nil, entries, nil, "")
	if len(spec.Build) != 1 || !strings.Contains(spec.Build[0].Command, "apt-get") {
		t.Errorf("只应保留真正的构建命令：%+v", spec.Build)
	}
}

// 依赖目录作为「不要 COPY」的事实交给模型。
func TestBuildExportSpecReportsDependencyDirs(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "node:20"}
	mounts := []contracts.Mount{{Name: "src", Container: "app", To: "/src"}}
	entries := []RecipeEntry{
		specEntry(1, "app", "v1", "build", "build", "mkdir -p /work/app && tar -cf - -C /src . | tar -xf - -C /work/app"),
		specEntry(2, "app", "v1", "build", "build", "cd /work/app && npm ci"),
	}
	spec := buildExportSpec(c, mounts, entries, nil, "")
	joined := strings.Join(spec.DependencyDirs, " ")
	if !strings.Contains(joined, "/work/app") {
		t.Errorf("应识别出派生的依赖目录，实际 %v", spec.DependencyDirs)
	}
	if len(spec.Notes) == 0 {
		t.Error("应给出边界提示")
	}
}

// 提示词里必须带上原始命令与边界，而不是任何预制好的 Dockerfile 片段。
func TestExportSpecPromptCarriesRawCommands(t *testing.T) {
	spec := &exportSpec{
		Container: "app",
		Base:      "golang:1.25",
		Materials: []exportMaterial{{Name: "src", To: "/src", CtxPath: "materials/src", Referenced: true}},
		Build:     []exportCommand{{Stage: "v1", Phase: "build", Command: "cd /src && go build ./..."}},
		Runtime:   []exportCommand{{Stage: "v2", Phase: "runtime", Command: "cd /src && ./app"}},
		Notes:     []string{"依赖必须由 RUN 安装"},
	}
	out := spec.prompt()
	for _, want := range []string{"golang:1.25", "materials/src", "cd /src && go build ./...",
		"cd /src && ./app", "依赖必须由 RUN 安装"} {
		if !strings.Contains(out, want) {
			t.Errorf("提示词缺少 %q：\n%s", want, out)
		}
	}
	// 提示词不得包含任何**预制好的 Dockerfile 指令行**（说明文字里提到 RUN 是允许的）
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, bad := range []string{"RUN ", "CMD ", "WORKDIR ", "COPY ", "ADD "} {
			if strings.HasPrefix(trimmed, bad) {
				t.Errorf("提示词里不该出现预制指令行：%q", trimmed)
			}
		}
	}
}

// -----------------------------------------------------------------------------
// 模型输出的边界校验
// -----------------------------------------------------------------------------

func TestValidateDockerfileRejectsDependencyCopy(t *testing.T) {
	spec := &exportSpec{
		Container: "app",
		Materials: []exportMaterial{{Name: "src", To: "/src", CtxPath: "materials/src", Referenced: true}},
		Runtime:   []exportCommand{{Stage: "v2", Phase: "runtime", Command: "run"}},
	}
	cases := map[string]bool{
		"FROM node:20\nCOPY materials/src /src\nCMD [\"node\",\"x.js\"]\n":               true,
		"FROM node:20\nCOPY materials/src/node_modules /src/node_modules\nCMD [\"x\"]\n": false,
		"FROM node:20\nCOPY . /app\nCMD [\"x\"]\n":                                       false,
		"FROM node:20\nCOPY materials/other /x\nCMD [\"x\"]\n":                           false,
		"COPY materials/src /src\nCMD [\"x\"]\n":                                         false, // 缺 FROM
		"FROM node:20\nCOPY materials/src /src\n":                                        false, // 缺 CMD
	}
	for text, wantOK := range cases {
		err := validateDockerfile(text, spec)
		if wantOK && err != nil {
			t.Errorf("应当通过，却报错: %v\n%s", err, text)
		}
		if !wantOK && err == nil {
			t.Errorf("应当被拒，却通过了:\n%s", text)
		}
	}
}

func TestExtractDockerfile(t *testing.T) {
	if got := extractDockerfile("```dockerfile\nFROM a\n```"); got != "FROM a" {
		t.Errorf("应抠出代码块，实际 %q", got)
	}
	if got := extractDockerfile("FROM a\nCMD [\"x\"]"); !strings.HasPrefix(got, "FROM a") {
		t.Errorf("无代码块时若整段像 Dockerfile 也应接受，实际 %q", got)
	}
	if got := extractDockerfile("我觉得应该这样写"); got != "" {
		t.Errorf("没有 Dockerfile 时返回空，实际 %q", got)
	}
}

// -----------------------------------------------------------------------------
// 辅助判定（仍由调度器负责的部分）
// -----------------------------------------------------------------------------

func TestRefsPeer(t *testing.T) {
	peers := []string{"db", "cache"}
	cases := map[string]bool{
		"psql postgres://u:p@db:5432/x": true,
		"curl http://cache/data":        true,
		"cd /src && yarn install":       false,
		"echo db":                       false,
	}
	for cmd, want := range cases {
		if got := refsPeer(cmd, peers); got != want {
			t.Errorf("refsPeer(%q)=%v，期望 %v", cmd, got, want)
		}
	}
}

func TestDetectDerivedDirs(t *testing.T) {
	ro := true
	mounts := []contracts.Mount{{Name: "src", Container: "app", To: "/src", Readonly: &ro}}
	entries := []RecipeEntry{
		{Command: "mkdir -p /work/medusa && cd /src && tar -cf - . | tar -xf - -C /work/medusa"},
		{Command: "cd /src && tar -xf - -C /work/medusa/sub"},
		{Command: "cp -r /src/vendor /work/vendor"},
		{Command: "tar -xf /src/a.tgz -C /src/unpacked"},
		{Command: "tar -xf a.tgz -C /tmp/x"},
	}
	got := detectDerivedDirs(entries, mounts)
	want := map[string]bool{"/work/medusa": true, "/work/vendor": true}
	if len(got) != len(want) {
		t.Fatalf("应识别出 2 个派生目录，实际 %v", got)
	}
	for _, d := range got {
		if !want[d] {
			t.Errorf("多识别了 %s（全部：%v）", d, got)
		}
	}
}

func TestStateDirsFromEntries(t *testing.T) {
	entries := []RecipeEntry{
		{Phase: "runtime", Command: `cd /var/lib && gosu postgres postgres -D "$PGDATA" &`},
		{Phase: "runtime", Command: `PGDATA=/var/lib/postgresql/data pg_ctlcluster 16 main start`},
		{Phase: "runtime", Command: `mysqld --datadir=/var/lib/mysql &`},
	}
	got := strings.Join(stateDirsFromEntries(entries), " ")
	if !strings.Contains(got, "/var/lib/mysql") || !strings.Contains(got, "/var/lib/postgresql/data") {
		t.Errorf("应识别出数据目录，实际 %v", got)
	}
}

func TestIsDiagnosticOnly(t *testing.T) {
	diag := []string{
		"ls -la /src", "cat /etc/os-release", "ps -ef | grep node", "ss -lntp | head",
		"cd /src && ls node_modules | wc -l",
		"curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/",
	}
	for _, c := range diag {
		if !isDiagnosticOnly(c) {
			t.Errorf("%q 应判为纯观测", c)
		}
	}
	work := []string{
		"apt-get install -y curl", "cd /src && make -j4", "echo x > /etc/f",
		"mkdir -p /work && tar -xf - -C /work", "npm ci --no-audit",
	}
	for _, c := range work {
		if isDiagnosticOnly(c) {
			t.Errorf("%q 不该判为纯观测", c)
		}
	}
}

func TestDiagnosticThroughWrappers(t *testing.T) {
	cases := []string{
		"sh -c 'ls -la /src'",
		"timeout 10 ls -la /src",
		"sudo cat /etc/os-release",
		"cd /src && ls -la",
	}
	for _, c := range cases {
		if !isDiagnosticOnly(c) {
			t.Errorf("包装后的观测命令 %q 应判为纯观测", c)
		}
	}
}

func TestMaterialNeeded(t *testing.T) {
	spec := &exportSpec{Materials: []exportMaterial{
		{Name: "used", Referenced: true},
		{Name: "unused", Referenced: false},
	}}
	if !materialNeeded(spec, "used") {
		t.Error("被引用的物料应复制进上下文")
	}
	if materialNeeded(spec, "unused") {
		t.Error("没被引用的物料不该复制")
	}
}

func TestDedupePaths(t *testing.T) {
	got := dedupePaths([]string{"/src", "/src/packages", "/work/medusa"})
	if len(got) != 2 {
		t.Fatalf("子路径应被父路径覆盖，实际 %v", got)
	}
}
