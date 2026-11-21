package contracts

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Issue 是校验发现的一个问题。
type Issue struct {
	// Level: "error" 硬拒绝 | "warning" 警告放行
	Level  string
	Field  string
	Detail string
}

func (i Issue) String() string {
	return fmt.Sprintf("[%s] %s: %s", i.Level, i.Field, i.Detail)
}

// Report 是校验结果。
type Report struct {
	Issues []Issue
}

// HasError 判断是否存在硬拒绝项。
func (r Report) HasError() bool {
	for _, i := range r.Issues {
		if i.Level == "error" {
			return true
		}
	}
	return false
}

// Errors 返回所有硬拒绝项。
func (r Report) Errors() []Issue {
	var out []Issue
	for _, i := range r.Issues {
		if i.Level == "error" {
			out = append(out, i)
		}
	}
	return out
}

// Warnings 返回所有警告项。
func (r Report) Warnings() []Issue {
	var out []Issue
	for _, i := range r.Issues {
		if i.Level == "warning" {
			out = append(out, i)
		}
	}
	return out
}

// Render 把报告渲染成给模型或人看的文本。
func (r Report) Render() string {
	if len(r.Issues) == 0 {
		return "（没有问题）"
	}
	var b strings.Builder
	for _, i := range r.Issues {
		b.WriteString(i.String())
		b.WriteString("\n")
	}
	return b.String()
}

func (r *Report) errf(level, field, format string, args ...any) {
	r.Issues = append(r.Issues, Issue{Level: level, Field: field, Detail: fmt.Sprintf(format, args...)})
}

// -----------------------------------------------------------------------------
// 缺省值物化
// -----------------------------------------------------------------------------

// Normalize 补齐缺省值。
//
// 规则：只有「字段为空/零」时才填默认值；模型显式给出的非零值一律尊重。
// 注意布尔与整数的歧义：这里采用「零值即未设定」的保守规则，
// 并且对可安全默认的字段（如 allow_network_egress）在提示词里要求模型明确给出。
func Normalize(p *Plan) {
	if p.Guide.SchemaVersion == "" {
		p.Guide.SchemaVersion = SchemaVersion
	}
	if p.Guide.Base.Provider == "" {
		p.Guide.Base.Provider = "docker"
	}
	if p.Guide.Base.Arch == "" {
		p.Guide.Base.Arch = "amd64"
	}
	if p.Guide.Base.NetworkPolicy.Egress == "" {
		p.Guide.Base.NetworkPolicy.Egress = "allow"
	}

	b := &p.Guide.Budget
	if b.MaxRounds <= 0 {
		b.MaxRounds = 30
	}
	if b.MaxWallClockSec <= 0 {
		b.MaxWallClockSec = 1800
	}
	if b.MaxCmdsPerStage <= 0 {
		b.MaxCmdsPerStage = 40
	}
	if b.MaxLLMCalls <= 0 {
		b.MaxLLMCalls = 120
	}
	if b.MaxReplans <= 0 {
		b.MaxReplans = 3
	}
	if b.MaxPlanRetries <= 0 {
		b.MaxPlanRetries = 3
	}

	e := &p.Guide.Evidence
	if e.StdoutTailLines <= 0 {
		e.StdoutTailLines = 80
	}
	if e.Dir == "" {
		e.Dir = "/var/lib/envgear/evidence"
	}

	n := &p.Guide.Network
	if n.Mode == "" {
		n.Mode = "task_bridge"
	}
	if n.Name == "" {
		n.Name = "env"
	}

	for i := range p.Guide.Targets {
		t := &p.Guide.Targets[i]
		if len(t.Command) == 0 {
			t.Command = []string{"sleep", "infinity"}
		}
		if t.Workdir == "" {
			t.Workdir = "/root"
		}
		if t.Resources.CPUs <= 0 {
			t.Resources.CPUs = 1
		}
		if t.Resources.Memory == "" {
			t.Resources.Memory = "1Gi"
		}
		if t.Env == nil {
			t.Env = map[string]string{}
		}
	}

	for i := range p.Guide.Materials {
		m := &p.Guide.Materials[i]
		for j := range m.Expose {
			if m.Expose[j].Mode == "" {
				m.Expose[j].Mode = "ro"
			}
		}
	}

	for i := range p.Guide.Stages {
		s := &p.Guide.Stages[i]
		if s.Action.TimeoutSec <= 0 {
			s.Action.TimeoutSec = 600
		}
		if s.ExpectedPhase == "" {
			s.ExpectedPhase = "build"
		}
		if s.MaxRounds <= 0 {
			s.MaxRounds = 3
		}
	}

	o := &p.Guide.Oracle
	if o.Fetch.Strategy == "" {
		o.Fetch.Strategy = "inline"
	}
	if o.Runner.TimeoutSec <= 0 {
		o.Runner.TimeoutSec = 300
	}
	if o.InconclusivePolicy == "" {
		o.InconclusivePolicy = "escalate"
	}
	// 验收类型做同义词归一，而不是让模型为一两个词跑一轮修复。
	switch strings.ToLower(strings.TrimSpace(o.Type)) {
	case "healthcheck", "health_check", "http", "probe", "smoke":
		o.Type = "health"
	case "script", "test", "test-script", "pytest", "unittest", "testcase":
		o.Type = "test_script"
	case "exploit", "exp", "run_poc", "poc_script":
		o.Type = "poc"
	}

	c := &p.Guide.Cleanup
	if c.OnSuccess == "" {
		c.OnSuccess = "keep"
	}
	if c.OnFailure == "" {
		c.OnFailure = "keep"
	}

	if len(p.Guide.Export.Targets) == 0 {
		p.Guide.Export.Targets = []string{"dockerfile", "compose"}
	}
	if p.Revision <= 0 {
		p.Revision = 1
	}
	if p.Decision == "" {
		p.Decision = "proceed"
	}
}

// -----------------------------------------------------------------------------
// 校验
// -----------------------------------------------------------------------------

var (
	// 探针里出现裸 IP 直连通常是计划缺陷：容器间应走容器名以便验证解析。
	reIPLiteral = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	// localhost / 127.0.0.1 是站内自检，合理，不警告。
	reLocalCheck = regexp.MustCompile(`(localhost|127\.0\.0\.1|0\.0\.0\.0)`)
)

// Validate 校验计划。返回的 Report 里 error 表示硬拒绝，warning 表示警告放行。
func Validate(p *Plan) Report {
	var r Report

	if p == nil {
		r.errf("error", "plan", "计划为空")
		return r
	}
	if p.TaskID == "" {
		r.errf("error", "task_id", "缺少任务标识")
	}
	switch p.Decision {
	case "proceed", "need_info", "need_confirmation":
	default:
		r.errf("error", "decision", "取值非法: %q（应为 proceed / need_info / need_confirmation）", p.Decision)
	}

	g := &p.Guide
	if g.SchemaVersion != SchemaVersion {
		r.errf("error", "guide.schema_version", "应为 %s，实际 %q", SchemaVersion, g.SchemaVersion)
	}
	switch g.Task.Kind {
	case "cve_repro", "project_run":
	default:
		r.errf("error", "guide.task.kind", "取值非法: %q（应为 cve_repro 或 project_run）", g.Task.Kind)
	}
	if g.Task.Kind == "cve_repro" && strings.TrimSpace(g.Task.Inputs.CVEID) == "" {
		if p.Decision != "need_info" {
			r.errf("error", "guide.task.inputs.cve_id",
				"漏洞复现任务必须给出 CVE 编号；若确实拿不到，decision 应为 need_info")
		}
	}

	// 容器
	if len(g.Targets) == 0 {
		r.errf("error", "guide.targets", "至少要有一个容器")
	}
	targets := map[string]bool{}
	for i, t := range g.Targets {
		field := fmt.Sprintf("guide.targets[%d]", i)
		if t.Name == "" {
			r.errf("error", field+".name", "容器名不能为空")
			continue
		}
		if targets[t.Name] {
			r.errf("error", field+".name", "容器名重复: %s", t.Name)
		}
		targets[t.Name] = true
		if t.Image == "" {
			r.errf("error", field+".image", "缺少基础镜像")
		} else if strings.HasSuffix(t.Image, ":latest") || !strings.Contains(t.Image, ":") {
			r.warnf(field+".image", "镜像应固定 tag，避免用 latest 或不带 tag: %s", t.Image)
		}
	}

	// 端口与链接
	ports := map[string]map[int]bool{}
	for _, t := range g.Targets {
		m := map[int]bool{}
		for _, pt := range t.Ports {
			if pt.Port > 0 {
				m[pt.Port] = true
			}
		}
		ports[t.Name] = m
	}
	for _, pub := range g.Network.Publish {
		if pub.Target != "" && !targets[pub.Target] {
			r.errf("error", "guide.network.publish", "发布端口指向不存在的容器: %s", pub.Target)
		}
		if pub.ContainerPort <= 0 {
			r.errf("error", "guide.network.publish", "容器端口必须为正数（target=%s）", pub.Target)
		}
	}
	for i, l := range g.Links {
		field := fmt.Sprintf("guide.links[%d]", i)
		if !targets[l.From] {
			r.errf("error", field+".from", "发起方容器不存在: %s", l.From)
		}
		if !targets[l.To] {
			r.errf("error", field+".to", "接收方容器不存在: %s", l.To)
		}
		if l.Port <= 0 {
			r.errf("error", field+".port", "端口必须为正数")
		} else if m, ok := ports[l.To]; ok && !m[l.Port] {
			r.errf("error", field+".port",
				"链路声明的端口 %d 未出现在容器 %s 的 ports 里（会导致探针访问不存在的端口）", l.Port, l.To)
		}
	}

	// 物料
	materials := map[string]bool{}
	for i, m := range g.Materials {
		field := fmt.Sprintf("guide.materials[%d]", i)
		if m.Name == "" {
			r.errf("error", field+".name", "物料名不能为空")
			continue
		}
		if materials[m.Name] {
			r.errf("error", field+".name", "物料名重复: %s", m.Name)
		}
		materials[m.Name] = true
		if m.StagingPath == "" {
			r.errf("error", field+".staging_path", "缺少宿主机暂存路径（应由 download/git_clone 返回）")
		}
		if m.SHA256 == "" {
			r.warnf(field+".sha256", "未给出 sha256，可复现性会下降（不阻塞执行）")
		}
		if len(m.Expose) == 0 {
			r.errf("error", field+".expose", "至少要给一个挂载目标，否则执行智能体拿不到物料")
		}
		for j, ex := range m.Expose {
			ef := fmt.Sprintf("%s.expose[%d]", field, j)
			if !targets[ex.Target] {
				r.errf("error", ef+".target", "挂载目标容器不存在: %s", ex.Target)
			}
			if !strings.HasPrefix(ex.To, "/") {
				r.errf("error", ef+".to", "容器内挂载路径必须是绝对路径，实际 %q", ex.To)
			}
			if strings.Contains(ex.To, "://") {
				r.errf("error", ef+".to", "这里必须是容器内路径，不能是 URL: %s", ex.To)
			}
		}
	}

	// 里程碑
	if len(g.Stages) == 0 {
		r.errf("error", "guide.stages", "至少要有一个 stage")
	}
	if len(g.Stages) > g.Task.Planning.MaxStageCount && g.Task.Planning.MaxStageCount > 0 {
		r.warnf("guide.stages", "stage 数量 %d 超过声明的上限 %d（仅提示）",
			len(g.Stages), g.Task.Planning.MaxStageCount)
	}
	stageIDs := map[string]bool{}
	for _, s := range g.Stages {
		if s.ID == "" {
			r.errf("error", "guide.stages", "存在没有 id 的 stage")
			continue
		}
		if stageIDs[s.ID] {
			r.errf("error", "guide.stages", "stage id 重复: %s", s.ID)
		}
		stageIDs[s.ID] = true
	}

	perTargetStages := map[string]int{}
	for i, s := range g.Stages {
		field := fmt.Sprintf("guide.stages[%d](%s)", i, s.ID)
		if s.ID == "" {
			continue
		}
		// 目标容器
		if s.Target == "" {
			r.errf("error", field+".target", "缺少执行容器")
		} else if s.Target != "@control" && !targets[s.Target] {
			r.errf("error", field+".target", "执行容器不存在: %s", s.Target)
		} else if s.Target != "@control" {
			perTargetStages[s.Target]++
		}
		// 依赖
		for _, dep := range s.Depends {
			if !stageIDs[dep] {
				r.errf("error", field+".depends", "依赖的 stage 不存在: %s", dep)
			}
		}
		// 探针
		if len(s.Probe) == 0 {
			r.errf("error", field+".probe", "必须有至少一条探针，否则无法判定该里程碑是否达成")
		}
		for j, pr := range s.Probe {
			pf := fmt.Sprintf("%s.probe[%d]", field, j)
			if strings.TrimSpace(pr.Cmd) == "" {
				r.errf("error", pf+".cmd", "探针命令为空")
			}
			if pr.Expect.IsEmpty() {
				r.errf("error", pf+".expect", "探针缺少期望值，无法判定")
			}
			r.checkProbeText(pf, pr.Cmd)
		}
		// 前置条件
		if s.Precondition == nil {
			r.errf("error", field+".precondition",
				"缺少 precondition 字段（可以为空数组，但必须存在，否则重试不安全）")
		}
		for j, pr := range s.Precondition {
			pf := fmt.Sprintf("%s.precondition[%d]", field, j)
			if strings.TrimSpace(pr.Cmd) == "" {
				r.errf("error", pf+".cmd", "前置检查命令为空")
			}
			if pr.Expect.IsEmpty() {
				r.errf("error", pf+".expect", "前置检查缺少期望值")
			}
		}
		// 动作
		if strings.TrimSpace(s.Action.Hint) == "" {
			r.errf("error", field+".action.hint", "缺少执行方向说明")
		}
		// 阶段标签
		switch s.ExpectedPhase {
		case "build", "runtime", "verify":
		default:
			r.errf("error", field+".expected_phase",
				"取值非法: %q（应为 build / runtime / verify）", s.ExpectedPhase)
		}
		// 版本钉引用
		if name := SourceMaterial(s.VersionPin.Source); name != "" {
			if !materials[name] {
				r.errf("error", field+".version_pin.source",
					"引用了不存在的物料 %q", name)
			}
		}
	}

	for target, n := range perTargetStages {
		if n > 12 {
			r.warnf("guide.stages", "容器 %s 上有 %d 个 stage，粒度可能切太细（仅提示）", target, n)
		}
	}

	// 依赖成环
	if cyc := findCycle(g.Stages); len(cyc) > 0 {
		r.errf("error", "guide.stages", "依赖成环: %s", strings.Join(cyc, " -> "))
	}

	// 验收
	if g.Oracle.Type == "" {
		r.errf("error", "guide.oracle.type", "缺少验收类型")
	} else {
		switch g.Oracle.Type {
		case "poc", "test_script", "health":
		default:
			r.errf("error", "guide.oracle.type", "取值非法: %q（应为 poc / test_script / health）", g.Oracle.Type)
		}
	}
	if g.Oracle.Runner.Target == "" {
		r.errf("error", "guide.oracle.runner.target", "缺少执行验收的容器")
	} else if !targets[g.Oracle.Runner.Target] {
		r.errf("error", "guide.oracle.runner.target", "容器不存在: %s", g.Oracle.Runner.Target)
	}
	if strings.TrimSpace(g.Oracle.Runner.Cmd) == "" {
		r.errf("error", "guide.oracle.runner.cmd", "缺少验收执行命令")
	}
	if g.Oracle.Expect.IsEmpty() {
		r.errf("error", "guide.oracle.expect",
			"验收必须给出具体期望值，不能只写「返回 200」这类模糊条件")
	} else if g.Oracle.Expect.ExitCode != nil && *g.Oracle.Expect.ExitCode == 0 &&
		g.Oracle.Expect.StdoutMatches == "" && g.Oracle.Expect.FileExists == "" {
		r.warnf("guide.oracle.expect",
			"验收只检查退出码 0，可能产生假阳性；建议再加一条 stdout_matches 或 file_exists")
	}
	switch g.Oracle.InconclusivePolicy {
	case "escalate", "replan":
	default:
		r.errf("error", "guide.oracle.inconclusive_policy",
			"取值非法: %q（应为 escalate 或 replan）", g.Oracle.InconclusivePolicy)
	}

	return r
}

func (r *Report) checkProbeText(field, cmd string) {
	if reIPLiteral.MatchString(cmd) && !reLocalCheck.MatchString(cmd) {
		r.warnf(field+".cmd", "探针里用了裸 IP 地址，建议改用容器名以便同时验证网络解析: %s", cmd)
	}
}

func (r *Report) warnf(field, format string, args ...any) {
	r.errf("warning", field, format, args...)
}

// findCycle 用深度优先找出依赖环，返回环上的节点（无环返回 nil）。
func findCycle(stages []Stage) []string {
	graph := map[string][]string{}
	for _, s := range stages {
		graph[s.ID] = s.Depends
	}
	const (
		white = 0
		grey  = 1
		black = 2
	)
	state := map[string]int{}
	var stack []string
	var cycle []string

	var dfs func(string) bool
	dfs = func(id string) bool {
		state[id] = grey
		stack = append(stack, id)
		for _, dep := range graph[id] {
			if _, ok := graph[dep]; !ok {
				continue
			}
			switch state[dep] {
			case grey:
				for i, n := range stack {
					if n == dep {
						cycle = append(append([]string{}, stack[i:]...), dep)
						return true
					}
				}
			case white:
				if dfs(dep) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = black
		return false
	}

	ids := make([]string, 0, len(graph))
	for id := range graph {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if state[id] == white {
			if dfs(id) {
				return cycle
			}
		}
	}
	return nil
}
