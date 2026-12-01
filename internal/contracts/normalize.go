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

func (r *Report) warnf(field, format string, args ...any) {
	r.errf("warning", field, format, args...)
}

// -----------------------------------------------------------------------------
// 缺省值物化
// -----------------------------------------------------------------------------

// Normalize 补齐缺省值。
//
// 规则：只有「字段为空/零」时才填默认值，模型显式给出的非零值一律尊重。
// 布尔字段若要「默认 true」，必须在结构体里用指针 —— 值类型无法区分
// 「没写」与「写了 false」，那正是 v1 里一堆开关悄悄失效的原因。
func Normalize(p *Plan) {
	g := &p.Guide

	if g.Version == "" {
		g.Version = SchemaVersion
	}
	if p.Revision <= 0 {
		p.Revision = 1
	}
	if p.Decision == "" {
		p.Decision = "proceed"
	}
	if g.Task.ID == "" {
		g.Task.ID = p.TaskID
	}
	if p.TaskID == "" {
		p.TaskID = g.Task.ID
	}
	if g.Task.Submission == "" && g.Task.Kind == "cve_repro" {
		// CVE 复现的交付物就是一个从基础镜像开始的增量 Dockerfile。
		g.Task.Submission = "incremental_dockerfile"
	}
	if g.Task.FrozenPaths == nil {
		g.Task.FrozenPaths = []string{}
	}
	g.Task.FrozenPaths = dedupeTrimPaths(g.Task.FrozenPaths)
	if p.Recon.SearchBackend == "" {
		p.Recon.SearchBackend = "none"
	}

	for i := range g.Containers {
		c := &g.Containers[i]
		if c.Workdir == "" {
			c.Workdir = "/root"
		}
		if c.Resources.CPUs <= 0 {
			c.Resources.CPUs = 1
		}
		if c.Resources.Memory == "" {
			c.Resources.Memory = "1Gi"
		}
		if c.Ports == nil {
			c.Ports = []int{}
		}
		if c.Env == nil {
			c.Env = map[string]string{}
		}
	}

	for i := range g.Mounts {
		m := &g.Mounts[i]
		if m.Origin == "" {
			// 有 sha256 说明是规划期取的外部制品；否则视为用户提供。
			if m.SHA256 != "" {
				m.Origin = "fetched"
			} else {
				m.Origin = "user"
			}
		}
	}

	if g.Network.Name == "" {
		g.Network.Name = "tasknet"
	}

	for i := range g.Stages {
		s := &g.Stages[i]
		if s.Phase == "" {
			s.Phase = "build"
		}
		if s.After == nil {
			s.After = []string{}
		}
		if s.PreCheck == nil {
			// 必须显式存在（可为空数组），否则「重试是否安全」无从判断。
			s.PreCheck = []Probe{}
		}
		if s.MustNot == nil {
			s.MustNot = []string{}
		}
	}
}

// dedupeTrimPaths 去掉空白、重复与非绝对路径。
func dedupeTrimPaths(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" || !strings.HasPrefix(p, "/") || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// -----------------------------------------------------------------------------
// 校验
// -----------------------------------------------------------------------------

var (
	reFixedTag = regexp.MustCompile(`:[^/]+$`)
)

// Validate 校验计划。返回的 Report 里 error 表示硬拒绝，warning 表示警告放行。
//
// 关键设计：**按 task.kind 分支校验**。
// cve_repro 与 project_run 的必备字段完全不同，混在一起校验会让两类任务
// 都收到对方的「不适用」错误。
func Validate(p *Plan) Report {
	var r Report
	if p == nil {
		r.errf("error", "plan", "计划为空")
		return r
	}

	g := &p.Guide

	if g.Version != SchemaVersion {
		r.errf("error", "guide.version", "应为 %s，实际 %q", SchemaVersion, g.Version)
	}
	switch p.Decision {
	case "proceed", "need_info", "need_confirmation":
	default:
		r.errf("error", "decision", "取值非法: %q", p.Decision)
	}

	// ---- 物料名（任务类型分支要先知道物料名，才能校验 poc_source 指向） ----
	declaredMounts := map[string]bool{}
	for _, m := range g.Mounts {
		if strings.TrimSpace(m.Name) != "" {
			declaredMounts[m.Name] = true
		}
	}

	// ---- 任务类型分支 ----
	validateTask(&r, g, declaredMounts)

	// ---- 容器 ----
	containers := map[string]bool{}
	if len(g.Containers) == 0 {
		r.errf("error", "guide.containers", "至少要有一个容器")
	}
	for i, c := range g.Containers {
		f := fmt.Sprintf("guide.containers[%d]", i)
		if c.Name == "" {
			r.errf("error", f+".name", "容器名不能为空")
			continue
		}
		if containers[c.Name] {
			r.errf("error", f+".name", "容器名重复: %s", c.Name)
		}
		containers[c.Name] = true
		if c.Image == "" {
			r.errf("error", f+".image", "缺少基础镜像")
		} else if !reFixedTag.MatchString(c.Image) {
			r.warnf(f+".image", "镜像应固定 tag: %s", c.Image)
		}
	}

	// ---- 物料挂载 ----
	mountNames := map[string]bool{}
	for i, m := range g.Mounts {
		f := fmt.Sprintf("guide.mounts[%d]", i)
		if m.Name == "" {
			r.errf("error", f+".name", "物料名不能为空")
			continue
		}
		if mountNames[m.Name] {
			r.errf("error", f+".name", "物料名重复: %s", m.Name)
		}
		mountNames[m.Name] = true
		if !containers[m.Container] {
			r.errf("error", f+".container", "挂载目标容器不存在: %s", m.Container)
		}
		if strings.TrimSpace(m.LocalPath) == "" {
			r.errf("error", f+".local_path", "缺少宿主机路径（用户提供的源码目录，或规划期取得的制品路径）")
		}
		if !strings.HasPrefix(m.To, "/") {
			r.errf("error", f+".to", "容器内挂载路径必须是绝对路径，实际 %q", m.To)
		}
		switch m.Origin {
		case "user", "fetched":
		default:
			r.errf("error", f+".origin", "取值非法: %q（应为 user 或 fetched）", m.Origin)
		}
		if m.Origin == "fetched" && m.SHA256 == "" {
			r.warnf(f+".sha256", "外部取得的物料建议给出 sha256，可复现性会更好")
		}
		for j, ck := range m.Check {
			cf := fmt.Sprintf("%s.check[%d]", f, j)
			if strings.TrimSpace(ck.Cmd) == "" {
				r.errf("error", cf+".cmd", "挂载校验命令为空")
			}
			if ck.Expect.IsEmpty() {
				r.errf("error", cf+".expect", "挂载校验缺少期望值")
			}
		}
	}

	// ---- 网络 ----
	if strings.TrimSpace(g.Network.Name) == "" {
		r.errf("error", "guide.network.name", "缺少网络名")
	}
	for i, pub := range g.Network.Publish {
		f := fmt.Sprintf("guide.network.publish[%d]", i)
		if !containers[pub.Container] {
			r.errf("error", f+".container", "容器不存在: %s", pub.Container)
		}
		if pub.ContainerPort <= 0 {
			r.errf("error", f+".container_port", "容器端口必须为正数")
		}
	}
	for i, l := range g.Network.Links {
		f := fmt.Sprintf("guide.network.links[%d]", i)
		if !containers[l.From] {
			r.errf("error", f+".from", "发起方容器不存在: %s", l.From)
		}
		if !containers[l.To] {
			r.errf("error", f+".to", "接收方容器不存在: %s", l.To)
		}
		if l.Port <= 0 {
			r.errf("error", f+".port", "端口必须为正数")
		} else if !portDeclared(g, l.To, l.Port) {
			r.errf("error", f+".port",
				"链路端口 %d 未出现在容器 %s 的 ports 里（探针会访问不存在的端口）", l.Port, l.To)
		}
	}

	// ---- 部署模式 ----
	official := validateDeploy(&r, g, containers)

	// ---- 里程碑 ----
	if official {
		// official 模式不派发 worker：计划里允许（并且期望）没有 stage。
		validateOfficialStages(&r, g)
	} else {
		validateStages(&r, g, containers, mountNames)
	}

	// ---- 验收 ----
	validateAcceptance(&r, g, containers)
	validateUsage(&r, g, containers, declaredMounts)

	// ---- 预算 ----
	if g.Budget.MaxWallClockSec < 0 {
		r.errf("error", "guide.budget.max_wall_clock_sec", "不能为负")
	}
	if g.Budget.MaxCmdsPerStage < 0 {
		r.errf("error", "guide.budget.max_cmds_per_stage", "不能为负")
	}

	return r
}

// validateDeploy 校验部署块。返回是否走 official（官方 docker 资产）路径。
func validateDeploy(r *Report, g *Guide, containers map[string]bool) bool {
	d := &g.Deploy
	mode := strings.ToLower(strings.TrimSpace(d.Mode))
	if mode == "" {
		mode = DeploySynth
	}
	if mode != DeployOfficial && mode != DeploySynth {
		r.errf("error", "guide.deploy.mode", "取值非法: %q（应为 official / synthesized）", d.Mode)
		return false
	}
	if mode == DeploySynth {
		d.Mode = DeploySynth
		return false
	}
	d.Mode = DeployOfficial

	if strings.TrimSpace(d.ComposeFile) == "" {
		r.errf("error", "guide.deploy.compose_file",
			"official 模式必须给出官方 compose 文件在工作目录内的相对路径")
	}
	if len(d.Services) == 0 {
		r.errf("error", "guide.deploy.services",
			"official 模式必须列出 compose 服务到逻辑容器名的映射（acceptance.run_in 要用）")
	}
	seenSvc, seenAs := map[string]bool{}, map[string]bool{}
	for i, s := range d.Services {
		f := fmt.Sprintf("guide.deploy.services[%d]", i)
		if strings.TrimSpace(s.Service) == "" {
			r.errf("error", f+".service", "缺少 compose 服务名")
		}
		if strings.TrimSpace(s.As) == "" {
			r.errf("error", f+".as", "缺少逻辑容器名")
			continue
		}
		if seenSvc[s.Service] {
			r.errf("error", f+".service", "服务重复: %s", s.Service)
		}
		if seenAs[s.As] {
			r.errf("error", f+".as", "逻辑容器名重复: %s", s.As)
		}
		seenSvc[s.Service], seenAs[s.As] = true, true
		if !containers[s.As] {
			r.errf("error", f+".as",
				"逻辑容器名 %s 必须同时出现在 guide.containers 里（否则探针无法寻址）", s.As)
		}
	}
	if d.TestCmd != "" && d.TestRunIn == "" {
		r.errf("error", "guide.deploy.test_run_in", "给出了 test_cmd 就必须说明在哪个容器里跑")
	}
	if d.TestRunIn != "" && !containers[d.TestRunIn] {
		r.errf("error", "guide.deploy.test_run_in", "容器不存在: %s", d.TestRunIn)
	}
	return true
}

// validateOfficialStages 校验 official 模式下的 stage：只允许控制面做准备工作。
func validateOfficialStages(r *Report, g *Guide) {
	for i, s := range g.Stages {
		f := fmt.Sprintf("guide.stages[%d]", i)
		if s.Container != "@control" {
			r.errf("error", f+".container",
				"official 模式不派发 worker，stage 只能跑在 @control 上（当前 %s）", s.Container)
		}
		if len(s.Check) == 0 {
			r.errf("error", f+".check", "stage 至少要有一条探针")
		}
	}
}

// validateTask 按 kind 分别校验，并强制「互斥子块」只有一个。
func validateTask(r *Report, g *Guide, mountNames map[string]bool) {
	t := &g.Task
	if strings.TrimSpace(t.ID) == "" {
		r.errf("error", "guide.task.id", "缺少任务标识")
	}
	if strings.TrimSpace(t.Summary) == "" {
		r.warnf("guide.task.summary", "建议写一句任务摘要，报告里会显示")
	}
	for i, p := range t.FrozenPaths {
		if !strings.HasPrefix(p, "/") {
			r.errf("error", fmt.Sprintf("guide.task.frozen_paths[%d]", i), "冻结路径必须是绝对路径: %q", p)
		}
	}
	switch strings.ToLower(strings.TrimSpace(t.Submission)) {
	case "", "incremental_dockerfile", "dockerfile":
	default:
		r.warnf("guide.task.submission", "未知的交付形态: %q（按普通交付处理）", t.Submission)
	}

	switch t.Kind {
	case "cve_repro":
		if t.Project != nil {
			r.errf("error", "guide.task.project",
				"kind=cve_repro 时不应出现 project 块（两个互斥块只能有一个）")
		}
		if t.CVE == nil {
			r.errf("error", "guide.task.cve", "kind=cve_repro 时必须给出 cve 块")
			return
		}
		c := t.CVE
		if strings.TrimSpace(c.ID) == "" {
			r.errf("error", "guide.task.cve.id", "缺少 CVE 编号")
		} else if !strings.HasPrefix(strings.ToUpper(c.ID), "CVE-") {
			r.warnf("guide.task.cve.id", "看起来不像 CVE 编号: %s", c.ID)
		}
		if strings.TrimSpace(c.Component) == "" {
			r.errf("error", "guide.task.cve.component", "缺少受影响组件")
		}
		if strings.TrimSpace(c.VulnerableVersion) == "" {
			r.errf("error", "guide.task.cve.vulnerable_version",
				"必须钉死脆弱版本，否则环境不可复现")
		}
		if strings.TrimSpace(c.TriggerPrecondition) == "" {
			r.errf("error", "guide.task.cve.trigger_precondition",
				"必须写清触发该漏洞的环境前提（它决定 stage 要配什么）")
		}
		if strings.TrimSpace(c.POCSource) == "" {
			r.warnf("guide.task.cve.poc_source", "建议说明利用代码来源（inline 或物料名）")
		} else if !strings.EqualFold(c.POCSource, "inline") {
			// 非 inline 必须指向一份真实声明的物料，否则验收要用的 PoC 根本不在环境里。
			// 用户给了 PoC 就必须用它来验收——这是这类任务的唯一可信证据。
			name := strings.TrimPrefix(strings.TrimSpace(c.POCSource), "material:")
			if !mountNames[name] {
				r.errf("error", "guide.task.cve.poc_source",
					"poc_source=%q 不是已声明的物料名（需要一份 PoC 物料，或用 inline）", c.POCSource)
			}
		}

	case "project_run":
		if t.CVE != nil {
			r.errf("error", "guide.task.cve",
				"kind=project_run 时不应出现 cve 块（两个互斥块只能有一个）")
		}
		if t.Project == nil {
			r.errf("error", "guide.task.project", "kind=project_run 时必须给出 project 块")
			return
		}
		pr := t.Project
		if strings.TrimSpace(pr.Name) == "" {
			r.errf("error", "guide.task.project.name", "缺少项目名")
		}
		if strings.TrimSpace(pr.RunHint) == "" {
			r.errf("error", "guide.task.project.run_hint",
				"必须说明怎么启动它（worker 要靠这个判断前台/后台与端口）")
		}
		if strings.TrimSpace(pr.Language) == "" {
			r.warnf("guide.task.project.language", "建议填写语言，便于选基础镜像")
		}

	default:
		r.errf("error", "guide.task.kind",
			"取值非法: %q（应为 cve_repro 或 project_run）", t.Kind)
	}
}

func validateStages(r *Report, g *Guide, containers map[string]bool, mounts map[string]bool) {
	if len(g.Stages) == 0 {
		r.errf("error", "guide.stages", "至少要有一个 stage")
		return
	}

	ids := map[string]bool{}
	for _, s := range g.Stages {
		if s.ID == "" {
			r.errf("error", "guide.stages", "存在没有 id 的 stage")
			continue
		}
		if ids[s.ID] {
			r.errf("error", "guide.stages", "stage id 重复: %s", s.ID)
		}
		ids[s.ID] = true
	}

	perContainer := map[string]int{}
	for i, s := range g.Stages {
		f := fmt.Sprintf("guide.stages[%d](%s)", i, s.ID)
		if s.ID == "" {
			continue
		}
		if s.Container == "" {
			r.errf("error", f+".container", "缺少执行容器")
		} else if s.Container != "@control" {
			if !containers[s.Container] {
				r.errf("error", f+".container", "执行容器不存在: %s", s.Container)
			} else {
				perContainer[s.Container]++
			}
		}
		for _, a := range s.After {
			if !ids[a] {
				r.errf("error", f+".after", "前置 stage 不存在: %s", a)
			}
		}
		if strings.TrimSpace(s.Goal) == "" {
			r.errf("error", f+".goal", "缺少目标描述")
		}
		if strings.TrimSpace(s.Hint) == "" {
			r.errf("error", f+".hint", "缺少执行方向说明")
		}
		switch s.Phase {
		case "build", "runtime", "verify":
		default:
			r.errf("error", f+".phase", "取值非法: %q（应为 build / runtime / verify）", s.Phase)
		}
		if len(s.Check) == 0 {
			r.errf("error", f+".check", "必须有至少一条探针，否则无法判定该里程碑是否达成")
		}
		for j, ck := range s.Check {
			cf := fmt.Sprintf("%s.check[%d]", f, j)
			if strings.TrimSpace(ck.Cmd) == "" {
				r.errf("error", cf+".cmd", "探针命令为空")
			}
			if ck.Expect.IsEmpty() {
				r.errf("error", cf+".expect", "探针缺少期望值")
			}
		}
		if s.PreCheck == nil {
			r.errf("error", f+".pre_check",
				"缺少 pre_check 字段（可为空数组，但必须存在，否则重试不安全）")
		}
		for j, ck := range s.PreCheck {
			cf := fmt.Sprintf("%s.pre_check[%d]", f, j)
			if strings.TrimSpace(ck.Cmd) == "" {
				r.errf("error", cf+".cmd", "前置检查命令为空")
			}
			if ck.Expect.IsEmpty() {
				r.errf("error", cf+".expect", "前置检查缺少期望值")
			}
		}
		if s.Retries < 0 {
			r.errf("error", f+".retries", "不能为负")
		}
		if s.Pin != nil {
			if s.Pin.Package == "" || s.Pin.Version == "" || s.Pin.From == "" {
				r.errf("error", f+".pin", "pin 存在时 package/version/from 都必须给出")
			}
			if name := MaterialFrom(s.Pin.From); name != "" && !mounts[name] {
				r.errf("error", f+".pin.from", "引用了不存在的物料 %q", name)
			}
		}
	}

	for c, n := range perContainer {
		if n > 12 {
			r.warnf("guide.stages", "容器 %s 上有 %d 个 stage，粒度可能切太细", c, n)
		}
	}

	if cyc := findCycle(g.Stages); len(cyc) > 0 {
		r.errf("error", "guide.stages", "after 成环: %s", strings.Join(cyc, " -> "))
	}
}

// hasRuntimeStage 判断计划里是否有运行阶段（决定导出能不能拿到启动命令）。
func hasRuntimeStage(g *Guide) bool {
	if g == nil {
		return false
	}
	for _, st := range g.Stages {
		if st.Phase == "runtime" {
			return true
		}
	}
	return false
}

// validateUsage 校验「怎么用」块。
//
// 它是给用户看的操作手册，所以要求它描述的东西**真的存在**：
// 容器要存在、端口要声明过、物料要声明过、CVE 任务的修复版对照要有 patch 版本。
func validateUsage(r *Report, g *Guide, containers map[string]bool, mountNames map[string]bool) {
	u := &g.Usage
	if u.IsEmpty() {
		// 没写不报错：老计划、或规划器判断「没什么可说的」都允许。
		// 但 CVE 任务没写就等于用户不知道怎么触发，给一条警告。
		if g.Task.Kind == "cve_repro" {
			r.warnf("guide.usage", "CVE 任务建议写 usage（用户需要知道怎么触发、怎么对照修复版）")
		}
		return
	}

	checkContainer := func(field, name string) {
		if strings.TrimSpace(name) == "" {
			r.errf("error", field, "缺少容器名")
			return
		}
		if !containers[name] {
			r.errf("error", field, "容器不存在: %s", name)
		}
	}

	checkContainer("guide.usage.entry.container", u.Entry.Container)

	for i, a := range u.Access {
		f := fmt.Sprintf("guide.usage.access[%d]", i)
		checkContainer(f+".container", a.Container)
		if a.Port <= 0 {
			r.errf("error", f+".port", "容器内端口必须为正数")
		} else if containers[a.Container] && !portDeclared(g, a.Container, a.Port) {
			r.errf("error", f+".port",
				"端口 %d 没有出现在容器 %s 的 ports 里（用户会访问一个没发布的端口）", a.Port, a.Container)
		}
	}

	if u.POC != nil {
		if g.Task.Kind != "cve_repro" {
			r.errf("error", "guide.usage.poc", "只有 cve_repro 任务可以有 poc 块")
		}
		if g.Acceptance.Kind != "poc" {
			r.errf("error", "guide.usage.poc", "写了 poc 块时 acceptance.kind 必须是 poc")
		}
		if u.POC.TriggerHTTP == "" && u.POC.TriggerCLI == "" {
			r.errf("error", "guide.usage.poc", "至少要给出 trigger_http 或 trigger_cli 之一")
		}
		if h := strings.TrimSpace(u.POC.Harness); h != "" && !strings.EqualFold(h, "inline") {
			name := strings.TrimPrefix(h, "material:")
			if !mountNames[name] {
				r.errf("error", "guide.usage.poc.harness",
					"harness=%q 不是已声明的物料名（或用 inline）", u.POC.Harness)
			}
		}
		if u.POC.Negative != nil {
			if g.Task.CVE == nil || strings.TrimSpace(g.Task.CVE.PatchVersion) == "" {
				r.errf("error", "guide.usage.poc.negative",
					"要给修复版对照，必须先写明 task.cve.patch_version")
			}
			if strings.TrimSpace(u.POC.Negative.Cmd) == "" {
				r.errf("error", "guide.usage.poc.negative.cmd", "缺少对照命令")
			}
		}
	}

	if g.Task.Kind == "project_run" && len(u.Access) == 0 {
		r.errf("error", "guide.usage.access", "项目部署任务至少要给一个可访问入口")
	}

	// 导出要产出能常驻的镜像：CVE 任务必须有一个「启动靶场」的来源，
	// 否则镜像起来就退出，用户没法复现。
	if g.Task.Kind == "cve_repro" && !hasRuntimeStage(g) && strings.TrimSpace(u.Entry.Cmd) == "" {
		r.warnf("guide.usage.entry.cmd",
			"既没有 phase=runtime 的阶段、也没有 usage.entry.cmd："+
				"导出的镜像将没有能启动服务的命令（会退化成 sleep 常驻）")
	}
}

func validateAcceptance(r *Report, g *Guide, containers map[string]bool) {
	a := &g.Acceptance
	switch a.Kind {
	case "poc", "script", "health":
	case "":
		r.errf("error", "guide.acceptance.kind", "缺少验收类型")
		return
	default:
		r.errf("error", "guide.acceptance.kind", "取值非法: %q（应为 poc / script / health）", a.Kind)
	}
	if a.RunIn == "" {
		r.errf("error", "guide.acceptance.run_in", "缺少执行验收的容器")
	} else if !containers[a.RunIn] {
		r.errf("error", "guide.acceptance.run_in", "容器不存在: %s", a.RunIn)
	}
	if strings.TrimSpace(a.Cmd) == "" {
		r.errf("error", "guide.acceptance.cmd", "缺少验收执行命令")
	}
	if a.Expect.IsEmpty() {
		r.errf("error", "guide.acceptance.expect",
			"验收必须给出具体期望值，不能只写「返回 200」这类模糊条件")
	} else if a.Expect.ExitCode != nil && *a.Expect.ExitCode == 0 &&
		a.Expect.StdoutMatches == "" && a.Expect.StdoutEquals == "" {
		r.warnf("guide.acceptance.expect",
			"验收只检查退出码 0，可能产生假阳性；建议再加一条 stdout_matches")
	}

	// 两类任务的验收方式不通用：CVE 用 poc，项目用 script/health。
	if g.Task.Kind == "cve_repro" && a.Kind != "" && a.Kind != "poc" {
		r.warnf("guide.acceptance.kind",
			"漏洞复现任务通常应当用 kind=poc（当前是 %s）", a.Kind)
	}
	if g.Task.Kind == "project_run" && a.Kind == "poc" {
		r.warnf("guide.acceptance.kind",
			"项目运行任务通常应当用 kind=script 或 health（当前是 poc）")
	}
}

func portDeclared(g *Guide, container string, port int) bool {
	for _, c := range g.Containers {
		if c.Name != container {
			continue
		}
		for _, p := range c.Ports {
			if p == port {
				return true
			}
		}
		// 也允许通过 publish 声明（单容器场景常见）。
		for _, pub := range g.Network.Publish {
			if pub.Container == container && pub.ContainerPort == port {
				return true
			}
		}
	}
	return false
}

// findCycle 用深度优先找出 after 环，返回环上的节点（无环返回 nil）。
func findCycle(stages []Stage) []string {
	graph := map[string][]string{}
	for _, s := range stages {
		graph[s.ID] = s.After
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
		if state[id] == white && dfs(id) {
			return cycle
		}
	}
	return nil
}
