package scheduler

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	"envgear/internal/contracts"
)

// 「怎么用这个环境」的渲染。
//
// 设计要点：**不是推导，也不是让模型自由发挥**。做法是——
//   - planner 在计划里用 `guide.usage` 结构化地写清「入口 / 怎么访问 / PoC 怎么触发」，
//     全部用**容器内视角**（容器内端口、容器内路径）；
//   - 内核只做两件它才知道的事：把容器内端口换成宿主机端口、把容器名/镜像/证据路径填进去；
//   - 最后用两份模板（CVE / 项目部署）渲染成 USAGE.md。
//
// 这样分工的理由：路径与 PoC 语义只有 planner 知道（它自己实测过），
// 而宿主端口只有内核知道（端口在 compose 启动时才分配）。

//go:embed templates/usage.cve.md
var usageTemplateCVE string

//go:embed templates/usage.project.md
var usageTemplateProject string

// usageView 是模板的渲染上下文。
type usageView struct {
	TaskID   string
	TaskKind string
	Summary  string

	// 两类任务各自的重点信息
	CVEID             string
	Component         string
	VulnerableVersion string
	PatchVersion      string
	TriggerCondition  string
	ProjectName       string
	ProjectRunHint    string

	Entry      usageEntryView
	Access     []usageAccessView
	POC        *usagePOCView
	Notes      []string
	Containers []usageContainerView

	AcceptanceState  string
	AcceptanceReason string
	AcceptanceCmd    string
	AcceptanceExpect string
	EvidenceDir      string

	ExportDir      string
	ExportVerified bool
	ExportOfficial bool

	// 清理命令
	StopCommands []string
	CleanupNote  string
}

type usageEntryView struct {
	Container  string
	DockerName string
	Path       string
	Desc       string
	HostURL    string
}

type usageAccessView struct {
	Container  string
	DockerName string
	Port       int
	HostPort   int
	Path       string
	Desc       string
	URL        string
}

type usagePOCView struct {
	Harness     string
	HarnessPath string
	TriggerHTTP string
	HTTPURL     string
	TriggerCLI  string
	Expect      string
	NegativeCmd string
	NegativeExp string
}

type usageContainerView struct {
	Name       string
	DockerName string
	Image      string
	Ports      string
	Role       string
}

// WriteUsage 生成 <out>/USAGE.md。
//
// 失败只记警告：说明文件是「锦上添花」，不该让已经成功验证的环境因此失败。
func WriteUsage(st *RunState) {
	if st == nil || st.Plan == nil || st.OutDir == "" {
		return
	}
	u := st.Plan.Guide.Usage
	if u.IsEmpty() {
		if st.Log != nil {
			st.Log.Info("计划里没有 usage 块，跳过使用说明生成")
		}
		return
	}

	view := buildUsageView(st)
	tmpl := usageTemplateProject
	if st.Plan.Guide.Task.Kind == "cve_repro" {
		tmpl = usageTemplateCVE
	}
	out, err := renderTemplate("usage", tmpl, view)
	if err != nil {
		if st.Log != nil {
			st.Log.Warn("渲染使用说明失败", "err", err)
		}
		return
	}
	path := filepath.Join(st.OutDir, "USAGE.md")
	if err := writeText(path, out); err != nil {
		if st.Log != nil {
			st.Log.Warn("写使用说明失败", "path", path, "err", err)
		}
		return
	}
	if st.Log != nil {
		st.Log.Info("已生成使用说明", "path", path)
	}
}

// buildUsageView 把计划 + 运行期事实拼成模板上下文。
func buildUsageView(st *RunState) usageView {
	g := &st.Plan.Guide
	u := g.Usage
	v := usageView{
		TaskID:   g.Task.ID,
		TaskKind: g.Task.Kind,
		Summary:  g.Task.Summary,
		Notes:    u.Notes,
	}

	if g.Task.CVE != nil {
		v.CVEID = g.Task.CVE.ID
		v.Component = g.Task.CVE.Component
		v.VulnerableVersion = g.Task.CVE.VulnerableVersion
		v.PatchVersion = g.Task.CVE.PatchVersion
		v.TriggerCondition = g.Task.CVE.TriggerPrecondition
	}
	if g.Task.Project != nil {
		v.ProjectName = g.Task.Project.Name
		v.ProjectRunHint = g.Task.Project.RunHint
	}

	for _, c := range g.Containers {
		ports := make([]string, 0, len(c.Ports))
		for _, p := range c.Ports {
			ports = append(ports, strconv.Itoa(p))
		}
		v.Containers = append(v.Containers, usageContainerView{
			Name:       c.Name,
			DockerName: st.ResolveTarget(c.Name),
			Image:      c.Image,
			Role:       c.Role,
			Ports:      strings.Join(ports, ", "),
		})
	}

	// 入口
	if u.Entry.Container != "" {
		v.Entry = usageEntryView{
			Container:  u.Entry.Container,
			DockerName: st.ResolveTarget(u.Entry.Container),
			Path:       orSlash(u.Entry.Path),
			Desc:       u.Entry.Desc,
			HostURL:    hostURL(st, u.Entry.Container, entryPort(g, u.Entry.Container), u.Entry.Path),
		}
	}

	// 访问入口
	for _, a := range u.Access {
		hostPort := hostPortOf(st, a.Container, a.Port)
		v.Access = append(v.Access, usageAccessView{
			Container:  a.Container,
			DockerName: st.ResolveTarget(a.Container),
			Port:       a.Port,
			HostPort:   hostPort,
			Path:       orSlash(a.Path),
			Desc:       a.Desc,
			URL:        hostURL(st, a.Container, a.Port, a.Path),
		})
	}

	// PoC
	if u.POC != nil {
		poc := &usagePOCView{
			Harness:     u.POC.Harness,
			TriggerHTTP: u.POC.TriggerHTTP,
			TriggerCLI:  u.POC.TriggerCLI,
			Expect:      u.POC.Expect,
		}
		if h := strings.TrimPrefix(strings.TrimSpace(u.POC.Harness), "material:"); h != "" && !strings.EqualFold(h, "material:") {
			for _, m := range g.Mounts {
				if m.Name == h {
					poc.HarnessPath = m.To
					break
				}
			}
		}
		if u.POC.Negative != nil {
			poc.NegativeCmd = u.POC.Negative.Cmd
			poc.NegativeExp = u.POC.Negative.Expect
		}
		// HTTP 触发里的容器端口换成宿主端口
		poc.HTTPURL = rewriteHostURL(st, g, u.POC.TriggerHTTP)
		v.POC = poc
	}

	// 验收与产物
	if st.Acceptance != nil {
		v.AcceptanceState = string(st.Acceptance.State)
		v.AcceptanceReason = st.Acceptance.Reason
		v.AcceptanceCmd = st.Plan.Guide.Acceptance.Cmd
		v.AcceptanceExpect = expectText(st.Plan.Guide.Acceptance.Expect)
		v.EvidenceDir = filepath.Join(st.OutDir, "evidence")
	}
	if st.Export != nil {
		v.ExportDir = st.Export.Dir
		v.ExportVerified = st.Export.Verified
		v.ExportOfficial = st.Export.Official
	}

	// 清理命令
	for _, c := range g.Containers {
		// 官方模式的容器是 compose 管的，用 compose down 更稳妥
		if g.Deploy.IsOfficial() {
			break
		}
		v.StopCommands = append(v.StopCommands, "docker stop "+st.ResolveTarget(c.Name))
	}
	if g.Deploy.IsOfficial() {
		v.CleanupNote = fmt.Sprintf(
			"本次交付的是官方 compose，用 compose 回收：docker compose -p %s -f <官方 compose> -f compose.envgear.yml down",
			projectName(st.Task.ID))
	} else {
		v.CleanupNote = "快照镜像可以用 `envgear run … --cleanup` 一并回收"
	}
	return v
}

// hostPortOf 取容器内端口对应的宿主机端口（没有映射时返回 0）。
func hostPortOf(st *RunState, container string, cPort int) int {
	if st == nil || st.HostPorts == nil {
		return 0
	}
	if pm, ok := st.HostPorts[container]; ok {
		return pm[cPort]
	}
	return 0
}

// entryPort 给入口找一个合适的端口：优先 plan 里 publish 过的、其次容器第一个端口。
func entryPort(g *contracts.Guide, container string) int {
	for _, p := range g.Network.Publish {
		if p.Container == container {
			return p.ContainerPort
		}
	}
	for _, c := range g.Containers {
		if c.Name == container && len(c.Ports) > 0 {
			return c.Ports[0]
		}
	}
	return 0
}

// hostURL 拼用户实际能点的地址；端口没发布时返回空串（模板会说明用 docker exec）。
func hostURL(st *RunState, container string, cPort int, path string) string {
	if cPort <= 0 {
		return ""
	}
	hp := hostPortOf(st, container, cPort)
	if hp <= 0 {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d%s", hp, orSlash(path))
}

// rewriteHostURL 把 `GET /path?x=1` 或 `http://127.0.0.1:<容器端口>/path` 转成宿主可访问的 URL。
func rewriteHostURL(st *RunState, g *contracts.Guide, trigger string) string {
	t := strings.TrimSpace(trigger)
	if t == "" {
		return ""
	}
	// 抽出路径部分
	path := t
	lower := strings.ToLower(path)
	switch {
	case strings.HasPrefix(lower, "get "), strings.HasPrefix(lower, "post "), strings.HasPrefix(lower, "put "):
		if i := strings.Index(path, " "); i >= 0 {
			path = path[i+1:]
		}
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		if i := strings.Index(path[8:], "/"); i >= 0 {
			path = path[8+i:]
		} else {
			path = "/"
		}
	}
	if i := strings.IndexAny(path, "\n"); i >= 0 {
		path = path[:i]
	}

	// 找能承载这个路径的容器端口
	for _, a := range g.Usage.Access {
		if url := hostURL(st, a.Container, a.Port, path); url != "" {
			return url
		}
	}
	for _, p := range g.Network.Publish {
		if url := hostURL(st, p.Container, p.ContainerPort, path); url != "" {
			return url
		}
	}
	return ""
}

// renderTemplate 用 text/template 渲染一份说明模板。
func renderTemplate(name, tmpl string, data any) (string, error) {
	t, err := template.New(name).Option("missingkey=zero").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("解析模板 %s 失败: %w", name, err)
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("渲染模板 %s 失败: %w", name, err)
	}
	return strings.TrimRight(b.String(), "\n") + "\n", nil
}

// orSlash 空路径按根路径处理。
func orSlash(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}
