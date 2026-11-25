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

	p := planImage(c, mounts, recipeFixture(), nil)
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
	p := planImage(c, mounts, entries, nil)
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
	p := planImage(c, nil, entries, nil)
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
	p := planImage(c, nil, entries, derived)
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
