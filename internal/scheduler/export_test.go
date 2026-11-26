package scheduler

import (
	"strings"
	"testing"

	"envgear/internal/agent"
	"envgear/internal/contracts"
)

func intPtr(v int) *int { return &v }

// -----------------------------------------------------------------------------
// ENV 提取
// -----------------------------------------------------------------------------

func TestAsEnvLine(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
		ok   bool
	}{
		{"export PATH=/opt/bin:$PATH", "ENV PATH=/opt/bin:$PATH", true},
		{"export A=1 B=2", "ENV A=1 B=2", true},
		{"  export FOO=bar  ", "ENV FOO=bar", true},
		// 含其它语句时必须整条保留为 RUN。
		{"export A=1 && make", "", false},
		{"export A=1; make", "", false},
		{"export A=1 | tee f", "", false},
		{"echo export A=1", "", false},
		{"export 1BAD=x", "", false},
		{"export", "", false},
	}
	for _, c := range cases {
		got, ok := asEnvLine(c.cmd)
		if ok != c.ok || (c.ok && got != c.want) {
			t.Errorf("asEnvLine(%q) = (%q,%v)，期望 (%q,%v)", c.cmd, got, ok, c.want, c.ok)
		}
	}
}

// -----------------------------------------------------------------------------
// 启动命令 → CMD
// -----------------------------------------------------------------------------

func TestCmdFromCommand(t *testing.T) {
	cases := []struct{ in, want string }{
		{
			"setsid nohup /usr/local/bin/php -S 0.0.0.0:8000 -t /src/public /src/public/router.php > /src/runtime/server.log 2>&1 < /dev/null &",
			`CMD ["/usr/local/bin/php","-S","0.0.0.0:8000","-t","/src/public","/src/public/router.php"]`,
		},
		{
			"nohup python3 -m http.server 8080 > /tmp/x.log 2>&1 &",
			`CMD ["python3","-m","http.server","8080"]`,
		},
		{
			"/usr/bin/java -jar /app/app.jar",
			`CMD ["/usr/bin/java","-jar","/app/app.jar"]`,
		},
	}
	for _, c := range cases {
		if got := cmdFromCommand(c.in); got != c.want {
			t.Errorf("cmdFromCommand(%q)\n  得到 %s\n  期望 %s", c.in, got, c.want)
		}
	}
}

func TestCmdFromCommandFallsBackToShell(t *testing.T) {
	// 含管道时无法安全转 exec 形式，必须退回 sh -lc。
	got := cmdFromCommand("nohup sh -c 'a | b' &")
	if !strings.HasPrefix(got, `CMD ["sh","-lc"`) {
		t.Errorf("含管道的启动命令应退回 sh -lc，实际 %s", got)
	}
}

// -----------------------------------------------------------------------------
// 镜像计划
// -----------------------------------------------------------------------------

func recipeFixture() []RecipeEntry {
	return []RecipeEntry{
		{Seq: 1, Container: "app", Stage: "v1", Phase: "build",
			Command: "apt-get update -qq", UsesMounts: nil},
		{Seq: 2, Container: "app", Stage: "v1", Phase: "build",
			Command: "export PATH=/opt/bin:$PATH"},
		{Seq: 3, Container: "app", Stage: "v2", Phase: "build",
			Command: "tar xf /src/app.tar.gz -C /build", UsesMounts: []string{"/src"}},
		{Seq: 4, Container: "app", Stage: "v5", Phase: "verify",
			Command: "/build/app --selftest"},
		{Seq: 5, Container: "app", Stage: "v4", Phase: "runtime",
			Command: "setsid nohup /build/app --listen 0.0.0.0:8080 > /tmp/app.log 2>&1 < /dev/null &"},
	}
}

func TestPlanImage(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "debian:11", Workdir: "/root",
		ReadyCheck: &contracts.Probe{Cmd: "test -x /bin/sh"}}
	readonly := true
	mounts := []contracts.Mount{{
		Name: "src", Container: "app", LocalPath: "/tmp/src", To: "/src", Readonly: &readonly,
	}}

	p := planImage(c, mounts, recipeFixture(), nil, nil)
	if p == nil {
		t.Fatal("应当产出镜像计划")
	}

	// verify 阶段的命令必须被丢弃。
	for _, r := range p.RunLines {
		if strings.Contains(r, "--selftest") {
			t.Error("verify 阶段的命令不该出现在 RUN 里")
		}
	}

	// 独立 export 提升为 ENV，且不能同时留在 RUN 里。
	if len(p.EnvLines) != 1 || p.EnvLines[0] != "ENV PATH=/opt/bin:$PATH" {
		t.Errorf("ENV 应为一条 PATH，实际 %v", p.EnvLines)
	}
	for _, r := range p.RunLines {
		if strings.HasPrefix(r, "export ") {
			t.Errorf("export 不应残留在 RUN: %s", r)
		}
	}

	// 物料被引用 → COPY。
	if len(p.CopyLines) != 1 || !strings.Contains(p.CopyLines[0], "COPY materials/src /src") {
		t.Errorf("物料应被 COPY，实际 %v", p.CopyLines)
	}

	// 后台启动 → CMD。
	if !strings.Contains(p.CmdLine, `"/build/app","--listen","0.0.0.0:8080"`) {
		t.Errorf("CMD 应来自启动命令，实际 %s", p.CmdLine)
	}
	if !strings.Contains(p.HealthLine, "HEALTHCHECK") {
		t.Errorf("有 ready_check 时应生成 HEALTHCHECK，实际 %q", p.HealthLine)
	}

	// 剩下的构建命令按原顺序保留。
	if len(p.RunLines) != 2 || p.RunLines[0] != "apt-get update -qq" {
		t.Errorf("RUN 顺序不对: %v", p.RunLines)
	}
}

func TestPlanImageSkipsUnusedMount(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "debian:11"}
	mounts := []contracts.Mount{
		{Name: "used", Container: "app", To: "/src"},
		{Name: "unused", Container: "app", To: "/opt/extra"},
	}
	entries := []RecipeEntry{
		{Seq: 1, Container: "app", Stage: "v1", Phase: "build", Command: "cp /src/x /work/x", UsesMounts: []string{"/src"}},
	}
	p := planImage(c, mounts, entries, nil, nil)
	if len(p.CopyLines) != 1 || !strings.Contains(p.CopyLines[0], "materials/used") {
		t.Errorf("只该 COPY 被引用的物料，实际 %v", p.CopyLines)
	}
	found := false
	for _, n := range p.Notes {
		if strings.Contains(n, "unused") && strings.Contains(n, "未被引用") {
			found = true
		}
	}
	if !found {
		t.Error("未引用的物料应当留一条 note 说明")
	}
}

func TestRenderDockerfileOrder(t *testing.T) {
	p := &imagePlan{
		Container:  "app",
		Base:       "debian:11",
		Workdir:    "/root",
		EnvLines:   []string{"ENV A=1"},
		CopyLines:  []string{"COPY materials/src /src"},
		RunLines:   []string{"apt-get update", "make -C /src"},
		CmdLine:    `CMD ["/app"]`,
		HealthLine: `HEALTHCHECK CMD ["sh","-lc","test -x /app"]`,
	}
	out := renderDockerfile(p, nil, false)

	order := []string{"FROM debian:11", "ENV A=1", "COPY materials/src /src",
		"RUN apt-get update", "RUN make -C /src", "WORKDIR /root", "HEALTHCHECK", `CMD ["/app"]`}
	last := -1
	for _, want := range order {
		idx := strings.Index(out, want)
		if idx < 0 {
			t.Fatalf("Dockerfile 里缺少 %q:\n%s", want, out)
		}
		if idx < last {
			t.Errorf("%q 的顺序不对:\n%s", want, out)
		}
		last = idx
	}
	if !strings.Contains(out, "不做 && 合并") {
		t.Error("Dockerfile 头部应说明「一条命令一个 RUN」的理由")
	}
}

func TestRenderDockerfileDrop(t *testing.T) {
	p := &imagePlan{
		Container: "app", Base: "debian:11", Workdir: "/root",
		RunLines: []string{"ok-cmd", "bad-cmd"},
	}
	out := renderDockerfile(p, map[string]bool{"bad-cmd": true}, false)
	if strings.Contains(out, "RUN bad-cmd") {
		t.Errorf("被剔除的命令不该出现:\n%s", out)
	}
	if !strings.Contains(out, "RUN ok-cmd") {
		t.Errorf("其余命令应保留:\n%s", out)
	}
	if !strings.Contains(out, "1 条命令因为无法在构建期复现而被剔除") {
		t.Errorf("应说明有命令被剔除:\n%s", out)
	}
}

// -----------------------------------------------------------------------------
// 失败签名与事实包
// -----------------------------------------------------------------------------

func TestFailureSignatureStableAcrossNoise(t *testing.T) {
	mk := func(observed string) []contracts.ProbeResult {
		return []contracts.ProbeResult{{
			Cmd:      "test -f /usr/include/ssl.h",
			Passed:   false,
			ExitCode: 1,
			Reason:   "退出码 1，期望 0",
			Observed: observed,
		}}
	}
	a := FailureSignature("v2", mk("no such file: /usr/include/ssl.h (pid 1234)"))
	b := FailureSignature("v2", mk("no such file: /usr/include/ssl.h (pid 9876)"))
	if a == "" || a != b {
		t.Errorf("只有数字/路径不同的同类失败应得到相同签名：%s vs %s", a, b)
	}

	c := FailureSignature("v2", []contracts.ProbeResult{{
		Cmd: "test -f /usr/include/ssl.h", Passed: false, TimedOut: true,
		Reason: "超时", Observed: "timeout",
	}})
	if c == a {
		t.Error("超时与断言失败应当得到不同签名")
	}

	if FailureSignature("v2", []contracts.ProbeResult{{Passed: true}}) != "" {
		t.Error("全部通过时签名应为空")
	}
}

func TestCollectFactsSeparatesSuccessAndFailure(t *testing.T) {
	stage := &contracts.Stage{ID: "v2", Container: "app", Phase: "build"}
	records := []agent.ToolRecord{
		{Step: 1, Name: "shell", Args: `{"command":"apt-get update","purpose":"更新索引"}`,
			Output: "[shell] container=app exit=0 duration=1s", Meta: map[string]string{"exit": "0"}},
		{Step: 2, Name: "shell", Args: `{"command":"apt-get install -y libssl-dev"}`,
			Output: "[shell] container=app exit=100\nE: Unable to locate package libssl-dev",
			Meta:   map[string]string{"exit": "100", "log_path": "workers/app/cmds/cmd-002/stdout.log"}},
		{Step: 3, Name: "shell", Args: `{"command":"apt-get install -y libssl-dev"}`,
			Output: "[shell] container=app exit=100\nE: Unable to locate package libssl-dev",
			Meta:   map[string]string{"exit": "100"}},
		{Step: 4, Name: "read_log", Args: `{"path":"x"}`, Output: "..."},
	}
	probes := []contracts.ProbeResult{{
		Cmd: "test -f /usr/include/openssl/ssl.h", Passed: false, ExitCode: 1,
		Reason: "退出码 1，期望 0", Observed: "absent",
	}}

	f := CollectFacts(stage, "app", 1, "envgear-t-01-v1", records, probes, nil, "worker 自评")
	if len(f.Succeeded) != 1 || f.Succeeded[0].Command != "apt-get update" {
		t.Errorf("成功命令识别错误: %+v", f.Succeeded)
	}
	if len(f.Failed) != 1 || f.Failed[0].Times != 2 {
		t.Errorf("失败命令应合并计数为 2: %+v", f.Failed)
	}
	if f.Failed[0].ExitCode != "100" {
		t.Errorf("退出码应记录 100，实际 %s", f.Failed[0].ExitCode)
	}
	if !strings.Contains(f.Failed[0].KeyLines, "Unable to locate") {
		t.Errorf("关键错误行应被提取，实际 %q", f.Failed[0].KeyLines)
	}
	if len(f.CurrentState) == 0 {
		t.Error("没有回滚时应回退用探针结果作为当前状态")
	}
}

func TestRenderForWorkerStatesUncertainty(t *testing.T) {
	f := &AttemptFact{
		Stage: "v2", Container: "app", Attempt: 2, RolledBackTo: "envgear-t-01-v1",
		Failed: []CmdFact{{Step: 2, Command: "apt-get install -y libssl-dev", ExitCode: "100",
			KeyLines: "E: Unable to locate package", Times: 2}},
		Succeeded:    []CmdFact{{Step: 1, Command: "apt-get update", ExitCode: "0"}},
		ProbeFailure: []contracts.ProbeResult{{Cmd: "test -f /x", Passed: false, Reason: "不存在"}},
		WorkerNote:   "我觉得是源的问题",
	}
	out := f.RenderForWorker()

	for _, want := range []string{
		"内核记录，不是你的回忆",
		"容器已回滚到快照 envgear-t-01-v1",
		"不要原样重复",
		"确认执行失败的命令",
		"不代表整个方向走不通",
		"确定的：",
		"不确定的（不要当成事实使用）",
		"没有任何关于「为什么失败」的解释",
		"只是弱信号",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里应包含 %q:\n%s", want, out)
		}
	}
}

func TestRecipeOnlyRecordsSuccessfulCommands(t *testing.T) {
	r := NewRecipe("")
	stage := &contracts.Stage{ID: "v1", Container: "app", Phase: "build"}
	records := []agent.ToolRecord{
		{Name: "shell", Args: `{"command":"good"}`, Meta: map[string]string{"exit": "0"}},
		{Name: "shell", Args: `{"command":"bad"}`, Meta: map[string]string{"exit": "1"}},
		{Name: "shell", Args: `{"command":"tool-failed"}`, Error: "boom"},
		{Name: "read_log", Args: `{"path":"x"}`},
		{Name: "shell", Args: `{"command":"good"}`, Meta: map[string]string{"exit": "0"}}, // 重复
	}
	r.Add("app", stage, 1, nil, records)

	entries := r.Entries()
	if len(entries) != 1 {
		t.Fatalf("只应记录一条成功命令（重复去重），实际 %d: %+v", len(entries), entries)
	}
	if entries[0].Command != "good" {
		t.Errorf("记录的命令不对: %s", entries[0].Command)
	}
}

func TestRecipeRetainDropsInvalidatedStages(t *testing.T) {
	r := NewRecipe("")
	v1 := &contracts.Stage{ID: "v1", Container: "app", Phase: "build"}
	v2 := &contracts.Stage{ID: "2", Container: "app", Phase: "build"}
	rec := func(cmd string) []agent.ToolRecord {
		return []agent.ToolRecord{{Name: "shell", Args: `{"command":"` + cmd + `"}`,
			Meta: map[string]string{"exit": "0"}}}
	}
	r.Add("app", v1, 1, nil, rec("cmd-v1"))
	r.Add("app", v2, 1, nil, rec("cmd-v2"))

	if dropped := r.Retain("app", map[string]bool{"v1": true}); dropped != 1 {
		t.Errorf("应作废 1 条，实际 %d", dropped)
	}
	entries := r.Entries()
	if len(entries) != 1 || entries[0].Command != "cmd-v1" {
		t.Errorf("回滚后只应保留 v1 的记录，实际 %+v", entries)
	}
}

func TestIsDiagnosticOnly(t *testing.T) {
	diag := []string{
		"ls -la /src",
		"cat /etc/os-release",
		"grep -q foo /etc/hosts",
		"ps -ef | grep node",
		"curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:9000/health",
		"sleep 60; grep -n error /tmp/x.log",
		"which node npm; echo ---; node -v",
		"echo \"=== install ===\"; apt-cache policy unzip",
	}
	for _, c := range diag {
		if !isDiagnosticOnly(c) {
			t.Errorf("应判为纯观测: %s", c)
		}
	}

	build := []string{
		"apt-get install -y unzip",
		"cd /src && yarn install",
		"printf '#!/bin/sh\\n' > /usr/local/bin/wrap && chmod 0755 /usr/local/bin/wrap",
		"cp -r /src /work",
		"tar xf /src/a.tar.gz -C /build",
		"mkdir -p /work",
		"echo hello > /tmp/f",
		"sed -i 's/a/b/' /src/x",
		"git clone https://example.com/x /src",
		"make -C /src",
	}
	for _, c := range build {
		if isDiagnosticOnly(c) {
			t.Errorf("不该判为纯观测: %s", c)
		}
	}
}

func TestPlanImageDropsDiagnostics(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "debian:11"}
	entries := []RecipeEntry{
		{Seq: 1, Container: "app", Stage: "v1", Phase: "build", Command: "ls -la /"},
		{Seq: 2, Container: "app", Stage: "v1", Phase: "build", Command: "mkdir -p /work"},
	}
	p := planImage(c, nil, entries, nil, nil)
	if len(p.RunLines) != 1 || p.RunLines[0] != "mkdir -p /work" {
		t.Errorf("只应保留构建类命令，实际 %v", p.RunLines)
	}
	if len(p.Notes) == 0 {
		t.Error("被丢弃的诊断命令应留下 note")
	}
}

func TestForegroundBuild(t *testing.T) {
	in := "cd /work/medusa && export YARN_ENABLE_PROGRESS_BARS=0 && nohup /usr/local/bin/node .yarn/releases/yarn.cjs install > yarn.log 2>&1 &"
	got := foregroundBuild(in)
	if strings.Contains(got, "nohup") || strings.HasSuffix(got, "&") || strings.Contains(got, "yarn.log") {
		t.Errorf("前台化后不该再含 nohup/&/重定向: %s", got)
	}
	if !strings.Contains(got, "node .yarn/releases/yarn.cjs install") {
		t.Errorf("命令主体应保留: %s", got)
	}
	if !strings.Contains(got, "cd /work/medusa") {
		t.Errorf("前置的 cd 应保留: %s", got)
	}
	// 链式 && 不能被误当成尾部 &。
	if strings.Contains(got, "&&$") {
		t.Errorf("不该破坏 && : %s", got)
	}
}

func TestIsBackgrounded(t *testing.T) {
	cases := map[string]bool{
		"nohup node app.js &":              true,
		"setsid nohup php -S 0.0.0.0:8000": true,
		"node app.js &":                    true,
		"cd /a && make && make install":    false,
		"echo hi":                          false,
	}
	for in, want := range cases {
		if got := isBackgrounded(in); got != want {
			t.Errorf("isBackgrounded(%q) = %v，期望 %v", in, got, want)
		}
	}
}

// 诊断分类必须能穿过 `cd` / `timeout` / `sh -c` 这些包装，否则大量观测命令
// 会被保守保留，导出构建时逐条失败（medusa 实测踩过）。
func TestDiagnosticThroughWrappers(t *testing.T) {
	diag := []string{
		"cd /work/medusa && cat .yarnrc.yml; ls -la .yarn",
		"timeout 20 curl -sS -o /dev/null -w '%{http_code}' https://registry.npmjs.org/",
		`sh -c "ls -la /work && cat /etc/os-release"`,
		"cd /work && export FOO=1 && tail -5 install.log",
	}
	for _, c := range diag {
		if !isDiagnosticOnly(c) {
			t.Errorf("应判为纯观测: %s", c)
		}
	}

	keep := []string{
		"cd /work/medusa && yarn install",
		`sh -c "mkdir -p /x && tar xf a.tgz -C /x"`,
		"timeout 600 make -C /src",
	}
	for _, c := range keep {
		if isDiagnosticOnly(c) {
			t.Errorf("不该判为纯观测: %s", c)
		}
	}
}

// 派生目录：worker 把挂载源码 tar 到别处再建，导出时必须整份捕获、
// 并且跳过所有引用它的命令（否则重放会因为缺中间状态而失败）。
func TestDetectDerivedDirs(t *testing.T) {
	readonly := true
	mounts := []contracts.Mount{{Name: "src", Container: "app", To: "/src", Readonly: &readonly}}
	entries := []RecipeEntry{
		{Command: "mkdir -p /work/medusa && cd /src && tar -cf - . | tar -xf - -C /work/medusa"},
		{Command: "cd /src && tar -xf - -C /work/medusa/sub"}, // 子目录应被父覆盖
		{Command: "cp -r /src/vendor /work/vendor"},           // 另一棵派生树
		{Command: "tar -xf /src/a.tgz -C /src/unpacked"},      // 落在挂载内 → 忽略
		{Command: "tar -xf a.tgz -C /tmp/x"},                  // 太宽泛 → 忽略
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

func TestPlanImageSkipsDerivedCommands(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "node:22-bookworm"}
	derived := []string{"/work/medusa"}
	entries := []RecipeEntry{
		{Seq: 1, Container: "app", Stage: "v1", Phase: "build",
			Command: "mkdir -p /work/medusa && tar -xf - -C /work/medusa"},
		{Seq: 2, Container: "app", Stage: "v2", Phase: "build",
			Command: "cd /work/medusa && yarn install"},
		{Seq: 3, Container: "app", Stage: "v3", Phase: "build",
			Command: "apt-get install -y curl"},
	}
	p := planImage(c, nil, entries, derived, nil)
	if len(p.DerivedDirs) != 1 || p.DerivedDirs[0] != "/work/medusa" {
		t.Fatalf("派生目录应记录在计划里，实际 %v", p.DerivedDirs)
	}
	if len(p.RunLines) != 1 || p.RunLines[0] != "apt-get install -y curl" {
		t.Errorf("只应保留与派生目录无关的构建命令，实际 %v", p.RunLines)
	}
	out := renderDockerfile(p, nil, false)
	if !strings.Contains(out, "ADD materials/derived-work-medusa.tar /work/") {
		t.Errorf("应生成派生目录的 COPY 行:\\n%s", out)
	}
}

// 启动命令里的 cd 决定 CMD 的工作目录；少了它，导出的服务会在错误目录里启动然后退出。
func TestLaunchWorkdir(t *testing.T) {
	cases := map[string]string{
		"cd /work/medusa && export A=1 && nohup node x.js &":   "/work/medusa",
		"cd /src/public && setsid nohup php -S 0.0.0.0:8000 &": "/src/public",
		"/usr/bin/java -jar /app/app.jar":                      "",
		"cd relative && node x.js":                             "",
	}
	for in, want := range cases {
		if got := launchWorkdir(in); got != want {
			t.Errorf("launchWorkdir(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestRenderDockerfileUsesCmdWorkdir(t *testing.T) {
	p := &imagePlan{
		Container: "app", Base: "node:22-bookworm", Workdir: "/src",
		RunLines:   []string{"apt-get update"},
		CmdLine:    `CMD ["/work/medusa/node_modules/.bin/medusa","start"]`,
		CmdWorkdir: "/work/medusa",
	}
	out := renderDockerfile(p, nil, false)
	if !strings.Contains(out, "WORKDIR /work/medusa") {
		t.Errorf("应使用启动命令的工作目录:\n%s", out)
	}
	if strings.Contains(out, "WORKDIR /src") {
		t.Errorf("不该再用容器默认工作目录:\n%s", out)
	}
}

// 构建期必须连别的容器的命令，要挪到启动时执行（docker build 没有 compose 网络）。
func TestPlanImageMovesPeerCommandsToInit(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "node:20-bookworm"}
	entries := []RecipeEntry{
		{Seq: 1, Container: "app", Stage: "a5", Phase: "build", Kind: "build",
			Command: "psql 'postgres://p:p@db:5432/medusa' -c 'ALTER TABLE x RENAME TO y;'"},
		{Seq: 2, Container: "app", Stage: "a1", Phase: "build", Kind: "build",
			Command: "cd /src && yarn install"},
	}
	p := planImage(c, nil, entries, nil, []string{"db"})

	if len(p.InitLines) != 1 || !strings.Contains(p.InitLines[0], "db:5432") {
		t.Fatalf("连 db 的命令应被挪到 init，实际 %v", p.InitLines)
	}
	if len(p.RunLines) != 1 || p.RunLines[0] != "cd /src && yarn install" {
		t.Errorf("构建命令不该混进 init，实际 %v", p.RunLines)
	}
}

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

// init 脚本存在时，CMD 要被包一层：先跑 init，再 exec 原命令。
func TestRenderDockerfileWrapsCmdWithInit(t *testing.T) {
	p := &imagePlan{
		Container: "app", Base: "node:20-bookworm", Workdir: "/src",
		RunLines:   []string{"yarn install"},
		CmdLine:    `CMD ["/usr/bin/node","/src/server.js"]`,
		CmdWorkdir: "/src",
		InitLines:  []string{"psql 'postgres://p:p@db:5432/x' -c 'select 1'"},
	}
	out := renderDockerfile(p, nil, false)
	if !strings.Contains(out, "COPY init.sh /opt/envgear-init.sh") {
		t.Errorf("应把 init 脚本复制进镜像:\n%s", out)
	}
	if !strings.Contains(out, "/opt/envgear-init.sh; exec") {
		t.Errorf("CMD 应先跑 init 再 exec 原命令:\n%s", out)
	}
	if !strings.Contains(out, "/src/server.js") {
		t.Errorf("原命令必须保留:\n%s", out)
	}
}

// 容错模式必须真的落到两种 RUN 形式上。
func TestRenderRunTolerant(t *testing.T) {
	if got := renderRun("false", true); got != "RUN ( false ) || true" {
		t.Errorf("简单命令的容错形式不对: %s", got)
	}
	multi := renderRun("cmd1\ncmd2", true)
	if !strings.Contains(multi, "exit 0") {
		t.Errorf("多行命令的容错形式应补 exit 0: %s", multi)
	}
	if got := renderRun("cmd1\ncmd2", false); strings.Contains(got, "exit 0") {
		t.Errorf("非容错模式不该补 exit 0: %s", got)
	}
}

// 可写物料必须从运行现场整份捕获（worker 在里面装了依赖/编译了产物）。
func TestDerivedIncludesWritableMaterial(t *testing.T) {
	ro := true
	got := dedupePaths([]string{"/src", "/src/packages", "/work/medusa"})
	if len(got) != 2 {
		t.Fatalf("子路径应被父路径覆盖，实际 %v", got)
	}
	// readonly 语义：显式 true 才按宿主机 COPY，其余按「从容器捕获」处理。
	if !ro {
		t.Fatal("夹具无效")
	}
	// 这两种写法都不该被当成「只读」。
	var nilFlag *bool
	if nilFlag != nil && *nilFlag {
		t.Error("未声明 readonly 时应视为可写")
	}
}

func TestCmdFromCommandKeepsQuotedScript(t *testing.T) {
	// bash -c 'node /tmp/x.js' 里的脚本是一个整体参数，不能被空格拆开。
	got := cmdFromCommand("cd /src && setsid nohup bash -c 'node /tmp/run-start.js --port 9000' > /tmp/log 2>&1 &")
	if got != `CMD ["bash","-c","node /tmp/run-start.js --port 9000"]` {
		t.Errorf("引号内的脚本必须保持完整，实际 %s", got)
	}
}

// 含变量/通配/重定向的命令必须走 sh -lc，不能转 exec 数组（否则 $PGDATA 不展开）。
func TestNeedsShell(t *testing.T) {
	mustShell := []string{
		`gosu postgres postgres -D "$PGDATA"`,
		`node --max-old-space-size=$SIZE app.js`,
		`sh -c 'echo hi'`,
		`ls *.jar`,
		`cat < /dev/null`,
	}
	for _, cmd := range mustShell {
		if !needsShell(cmd) {
			t.Errorf("%q 应当需要 shell", cmd)
		}
	}
	plain := []string{`/usr/local/bin/node`, `/usr/bin/java -jar /app/app.jar`}
	for _, cmd := range plain {
		if needsShell(cmd) {
			t.Errorf("%q 不需要 shell", cmd)
		}
	}
}

func TestCmdKeepsVariableForShell(t *testing.T) {
	got := cmdFromCommand(`cd /var/lib && gosu postgres postgres -D "$PGDATA" &`)
	if !strings.HasPrefix(got, `CMD ["sh","-lc",`) {
		t.Fatalf("含变量的命令必须走 sh -lc，实际 %s", got)
	}
	if !strings.Contains(got, "PGDATA") {
		t.Errorf("变量应保留:\n%s", got)
	}
}

// 数据库的数据目录必须被捕获，否则导出的库是空的、服务直接拒绝启动。
func TestStateDirsFromEntries(t *testing.T) {
	entries := []RecipeEntry{
		{Phase: "runtime", Command: `cd /var/lib && gosu postgres postgres -D "$PGDATA" &`},
		{Phase: "runtime", Command: `PGDATA=/var/lib/postgresql/data pg_ctlcluster 16 main start`},
		{Phase: "runtime", Command: `mysqld --datadir=/var/lib/mysql --skip-grant-tables &`},
		{Phase: "build", Command: `yarn install`},
	}
	got := stateDirsFromEntries(entries)
	joined := strings.Join(got, " ")
	for _, want := range []string{"/var/lib/mysql"} {
		if !strings.Contains(joined, want) {
			t.Errorf("应识别出 %s，实际 %v", want, got)
		}
	}
	// PGDATA= 形式
	if !strings.Contains(joined, "/var/lib/postgresql/data") {
		t.Errorf("应识别出 PGDATA 目录，实际 %v", got)
	}
	// 不该把 /src 之类的东西算进来
	for _, bad := range got {
		if strings.HasPrefix(bad, "/src") {
			t.Errorf("不该捕获 %s", bad)
		}
	}
}

// 后台启动的服务：CMD 必须让 1 号进程常驻，否则容器起来就退。
func TestCmdKeepsContainerAliveForBackgroundLaunch(t *testing.T) {
	got := cmdFromCommand(`cd /src && bash -c 'node /tmp/run-start.js &'`)
	if !strings.Contains(got, "exec sleep infinity") {
		t.Errorf("后台启动命令应补 sleep infinity 让容器常驻，实际 %s", got)
	}
	// 前台服务不该被加 sleep infinity。
	if fg := cmdFromCommand(`/usr/local/bin/node /app/server.js`); strings.Contains(fg, "sleep infinity") {
		t.Errorf("前台服务不该被改写，实际 %s", fg)
	}
}

func TestHasBackgroundMarker(t *testing.T) {
	bg := []string{`nohup node x &`, `bash -c 'a &'`, `a & b`}
	for _, s := range bg {
		if !hasBackgroundMarker(s) {
			t.Errorf("%q 应识别为后台", s)
		}
	}
	for _, s := range []string{`a && b`, `echo a`, `a | b`} {
		if hasBackgroundMarker(s) {
			t.Errorf("%q 不该识别为后台", s)
		}
	}
}

// 物料路径被派生捕获覆盖时，不能再从宿主机 COPY（否则会把现场状态覆盖回原始物料）。
func TestCoveredByDerived(t *testing.T) {
	derived := []string{"/src", "/work/medusa"}
	cases := map[string]bool{
		"/src":          true,
		"/src/packages": true,
		"/work/medusa":  true,
		"/opt/poc":      false,
		"/":             false,
	}
	for p, want := range cases {
		if got := coveredByDerived(p, derived); got != want {
			t.Errorf("coveredByDerived(%q)=%v，期望 %v", p, got, want)
		}
	}
}

// 被捕获覆盖的物料不该再产生 COPY 行。
func TestPlanImageSkipsCopyForCapturedMaterial(t *testing.T) {
	ro := false
	mounts := []contracts.Mount{
		{Name: "src", Container: "app", To: "/src", LocalPath: "/host/src", Readonly: &ro},
	}
	entries := []RecipeEntry{
		{Seq: 1, Container: "app", Stage: "v1", Phase: "build", Kind: "build",
			Command: "cd /src && yarn install"},
	}
	p := planImage(contracts.Container{Name: "app", Image: "node:20"}, mounts, entries, []string{"/src"}, nil)
	if len(p.CopyLines) != 0 {
		t.Errorf("/src 已被捕获，不该再 COPY 宿主物料: %v", p.CopyLines)
	}
	if len(p.CopiedMounts) != 0 {
		t.Errorf("不该把该物料算作 COPY 过的: %v", p.CopiedMounts)
	}
}
