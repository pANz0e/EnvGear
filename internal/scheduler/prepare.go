package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/exec"

	"gopkg.in/yaml.v3"
)

// PreparePhase 是拓扑准备阶段：把计划里的容器与网络真正跑起来。
//
// 顺序严格：拉镜像 → 建网络并起空壳容器 → 校验容器就绪 → 校验物料挂载。
// 全部成功之后才允许进入执行阶段。
type PreparePhase struct{}

// Name 返回阶段名。
func (p *PreparePhase) Name() string { return "prepare" }

// Run 执行拓扑准备。
func (p *PreparePhase) Run(ctx context.Context, st *RunState) error {
	if st.Plan == nil {
		return fmt.Errorf("没有计划，无法准备拓扑")
	}
	if st.Plan.Decision == "need_info" {
		st.Log.Warn("计划要求补充信息，跳过拓扑准备")
		return nil
	}

	g := &st.Plan.Guide
	if g.Deploy.IsOfficial() {
		return p.prepareOfficial(ctx, st, g)
	}
	topo, err := BuildTopology(st.Plan, st.Task.ID)
	if err != nil {
		return err
	}
	if len(topo.Services) == 0 {
		return fmt.Errorf("计划里没有需要启动的容器")
	}
	st.Topology = &topo

	cp := newControlPlane(st)
	if err := cp.Available(ctx); err != nil {
		return err
	}
	st.Control = cp

	// 资源预算：按宿主（Docker VM）可用量的一定比例封顶。
	//
	// 计划里的 cpus/memory 是**规划器按经验写的**，它并不知道这台机器有多大。
	// 实测 medusa 那轮要了 6 CPU / 10Gi，而 Docker VM 只有 12 CPU / 7.4Gi——
	// 内存直接超配，容器被 OOM 杀掉，后面所有探针都以「No such container」失败。
	// 所以这里在启动前按比例压缩，并把「要了多少 / 给了多少」写进日志。
	if capa, err := cp.Capacity(ctx); err != nil {
		st.Log.Warn("读不到宿主资源，按计划原样分配", "err", err)
	} else {
		ratio := 0.4
		if st.cfg != nil {
			ratio = st.cfg.Tools.Runtime.ResourceBudgetRatioValue()
		}
		budget := capa.Budget(ratio)
		st.Log.Info("资源预算",
			"host", capa.String(),
			"ratio", ratio,
			"budget", budget.String())
		clampResources(&topo, budget, st)
	}

	st.Log.Info("启动拓扑", "project", topo.Project, "network", container.NetworkName(topo),
		"services", len(topo.Services))

	// 镜像：本地 → 官方 → 加速器。
	mirror := ""
	if st.cfg != nil {
		mirror = st.cfg.Tools.Runtime.ImageMirror
	}
	seenImage := map[string]bool{}
	for _, svc := range topo.Services {
		if seenImage[svc.Image] {
			continue
		}
		seenImage[svc.Image] = true
		if err := cp.EnsureImageWithTimeout(ctx, svc.Image, mirror, st.cfg.Tools.Runtime.ImagePullTimeout()); err != nil {
			return err
		}
	}

	if err := cp.Prepare(ctx, topo); err != nil {
		return err
	}

	// 建立逻辑名 → 实际容器名 的映射。
	st.ContainerNames = make(map[string]string, len(g.Containers))
	for _, c := range g.Containers {
		st.ContainerNames[c.Name] = container.ContainerName(topo.Project, c.Name)
	}

	// 物料：复制进容器（不再是卷挂载）。放在就绪检查之前——
	// 复制不依赖服务状态，先做完可以少等一轮。
	if err := installMaterials(ctx, st, cp); err != nil {
		return err
	}

	// 容器就绪检查。
	for _, c := range g.Containers {
		running, err := cp.Running(ctx, st.ResolveTarget(c.Name))
		if err != nil {
			return err
		}
		if !running {
			// 常驻命令失效（镜像里没有 sleep、或镜像入口立即返回）时容器会马上退出，
			// 只报「未处于运行状态」无法定位；把退出码与最近日志一起带上。
			detail := cp.ExitDetail(ctx, st.ResolveTarget(c.Name))
			return fmt.Errorf("容器 %s 未处于运行状态%s", c.Name, detail)
		}
		if err := checkContainerReady(ctx, st, c); err != nil {
			return err
		}
	}

	// 实际端口映射：用户访问入口时要用，规划期不可能知道（随机分配）。
	collectHostPorts(ctx, st, cp)

	// 物料可用性校验：读不到物料的话，后面所有 stage 都会白跑。
	for _, m := range g.Mounts {
		if m.Container == exec.ControlTarget || m.Container == "" || len(m.Check) == 0 {
			continue
		}
		ok, results := runProbeSet(ctx, st, m.Container, m.Check,
			filepath.Join(st.OutDir, "evidence", "_prepare", m.Name), probeTimeout(st))
		if !ok {
			return fmt.Errorf("物料 %s 在容器 %s 的挂载校验未通过:\n%s",
				m.Name, m.Container, probeSummary(results))
		}
		st.Log.Info("物料挂载校验通过", "material", m.Name, "container", m.Container, "to", m.To)
	}

	st.Log.Info("拓扑准备完成")
	return nil
}

// BuildTopology 把计划转成容器拓扑。
//
// taskID 用来生成项目名：项目名必须跟着**运行**走，而不是跟着计划走——
// 同一份计划可能被多次运行（例如反复调执行阶段），用计划里的 task.id 会撞名。
func BuildTopology(plan *contracts.Plan, taskID string) (container.Topology, error) {
	if plan == nil {
		return container.Topology{}, fmt.Errorf("计划为空")
	}
	g := &plan.Guide
	topo := container.Topology{
		Project: projectName(taskID),
		Network: g.Network.Name,
	}

	for _, c := range g.Containers {
		svc := container.Service{
			Name:      c.Name,
			Image:     c.Image,
			WorkDir:   c.Workdir,
			Env:       c.Env,
			CPUs:      float64(c.Resources.CPUs),
			Memory:    c.Resources.Memory,
			DependsOn: append([]string(nil), c.StartAfter...),
		}
		if svc.WorkDir == "" {
			svc.WorkDir = "/root"
		}
		// 物料不再以卷的方式挂载：容器起来之后由 copyMaterialsTo 复制进去。
		// 这样物料是容器文件系统的一部分，回滚/快照/导出三者看到的状态才一致。
		// 对外发布端口。
		for _, pub := range g.Network.Publish {
			if pub.Container != c.Name {
				continue
			}
			svc.Ports = append(svc.Ports, container.PublishedPort{
				HostPort:      pub.HostPort,
				ContainerPort: pub.ContainerPort,
			})
		}
		topo.Services = append(topo.Services, svc)
	}
	return topo, nil
}

// projectName 把任务标识清洗成 docker compose 认的项目名（小写、字母数字与连字符）。
func projectName(taskID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(taskID) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-_")
	if name == "" {
		name = "envgear-task"
	}
	if len(name) > 40 {
		name = name[:40]
	}
	return name
}

// clampResources 把整轮任务的资源请求压到预算内。
//
// 策略是**按比例压缩**而不是逐个截断：保证各容器之间的相对大小不变，
// 也让「谁更吃资源」这个计划里的意图得以保留。
func clampResources(topo *container.Topology, budget container.Capacity, st *RunState) {
	if topo == nil || len(topo.Services) == 0 {
		return
	}

	var sumCPU float64
	var sumMem int64
	for _, s := range topo.Services {
		sumCPU += s.CPUs
		if n, err := container.ParseMemory(s.Memory); err == nil {
			sumMem += n
		}
	}

	cpuFactor, memFactor := 1.0, 1.0
	if budget.CPUs > 0 && sumCPU > budget.CPUs {
		cpuFactor = budget.CPUs / sumCPU
	}
	if budget.MemBytes > 0 && sumMem > budget.MemBytes {
		memFactor = float64(budget.MemBytes) / float64(sumMem)
	}
	if cpuFactor == 1 && memFactor == 1 {
		st.Log.Info("资源在预算内，按计划分配",
			"cpus", fmt.Sprintf("%.1f", sumCPU), "memory", container.HumanBytes(sumMem))
		return
	}

	for i := range topo.Services {
		s := &topo.Services[i]
		if cpuFactor < 1 {
			s.CPUs = roundCPU(s.CPUs * cpuFactor)
		}
		if memFactor < 1 {
			if n, err := container.ParseMemory(s.Memory); err == nil {
				s.Memory = container.FormatMemory(roundMem(int64(float64(n) * memFactor)))
			}
		}
		st.Log.Warn("压缩容器资源到预算内",
			"container", s.Name,
			"cpus", fmt.Sprintf("%.2f", s.CPUs), "memory", s.Memory)
	}
}

// roundCPU 保留一位小数，且不低于 0.1 核。
func roundCPU(v float64) float64 {
	if v < 0.1 {
		return 0.1
	}
	return float64(int(v*10+0.5)) / 10
}

// roundMem 取整到 MiB，且不低于 128MiB。
func roundMem(v int64) int64 {
	const minMem = 128 << 20
	if v < minMem {
		return minMem
	}
	return v / (1 << 20) * (1 << 20)
}

// collectHostPorts 记录每个容器的「容器端口 → 宿主机端口」映射。
//
// 失败只记警告：端口映射是「给人看」的信息，不该因为它让准备阶段失败。
func collectHostPorts(ctx context.Context, st *RunState, cp *container.ControlPlane) {
	if st == nil || cp == nil {
		return
	}
	st.HostPorts = map[string]map[int]int{}
	for logical := range st.ContainerNames {
		pm, err := cp.PortMap(ctx, st.ResolveTarget(logical))
		if err != nil {
			continue
		}
		if len(pm) > 0 {
			st.HostPorts[logical] = pm
			st.Log.Info("记录端口映射", "container", logical, "ports", fmtPortMap(pm))
		}
	}
}

// fmtPortMap 把端口映射排成可读文本。
func fmtPortMap(pm map[int]int) string {
	keys := make([]int, 0, len(pm))
	for k := range pm {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d→%d", k, pm[k]))
	}
	return strings.Join(parts, " ")
}

// intPtr 便于构造 Expect.ExitCode。
func intPtr(v int) *int { return &v }

// newControlPlane 创建控制面。
//
// 统一入口：所有创建 ControlPlane 的地方都走它，避免某条路径漏配代理
// 导致「这条路上镜像拉不下来」这种难查的问题。
func newControlPlane(st *RunState) *container.ControlPlane {
	cp := container.NewControlPlane(st.OutDir)
	if st != nil && st.Log != nil {
		cp.Logf = func(format string, args ...any) {
			st.Log.Info(fmt.Sprintf(format, args...))
		}
	}
	return cp
}

// prepareOfficial 用项目自带的 docker 资产把环境拉起来。
//
// 这条路径**不派发 worker**：官方 compose/Dockerfile 就是部署方案本身，
// 我们要做的只有三件事——把文件就位、把容器名钉死、等它就绪。
//
// 为什么必须钉 container_name：官方 compose 默认把容器命名成
// `<project>-<service>-1`，而我们的探针/验收按逻辑名寻址；生成一份 override
// 把 container_name 改成我们的命名，是唯一稳定可靠的做法。
func (p *PreparePhase) prepareOfficial(ctx context.Context, st *RunState, g *contracts.Guide) error {
	d := &g.Deploy

	cp := newControlPlane(st)
	if err := cp.Available(ctx); err != nil {
		return err
	}
	st.Control = cp

	composePath, err := resolveWorkspacePath(st, d.ComposeFile)
	if err != nil {
		return fmt.Errorf("官方 compose 文件定位失败: %w", err)
	}
	if _, err := os.Stat(composePath); err != nil {
		return fmt.Errorf("官方 compose 文件不存在: %s（%w）", composePath, err)
	}

	// .env：官方 compose 常常依赖 .env，而仓库里通常只提供 .env.example。
	if err := ensureEnvFile(st, d, composePath); err != nil {
		st.Log.Warn("准备 env 文件失败（继续尝试启动）", "err", err)
	}

	project := projectName(st.Task.ID)
	overridePath, names, err := writeDeployOverride(st, project, d)
	if err != nil {
		return err
	}
	st.DeployFiles = []string{composePath, overridePath}
	st.ContainerNames = names

	// 只用于日志与回收；官方模式下容器由 compose 文件定义，不复用 BuildTopology。
	st.Topology = &container.Topology{Project: project, Network: g.Network.Name}

	st.Log.Info("使用官方 docker 资产启动",
		"compose", composePath, "override", overridePath, "services", len(d.Services))

	// 官方 compose 里写的是 Docker Hub 上的标准镜像名，直接 up 会走直连拉取，
	// 在受限网络下必然失败（实测：registry-1.docker.io/v1/ 返回 EOF）。
	// 所以先把镜像按「本地 → 官方 → 加速器」的顺序备好，再让 compose 用本地镜像。
	if err := ensureComposeImages(ctx, st, cp, composePath); err != nil {
		return err
	}

	if err := cp.UpFiles(ctx, project, st.DeployFiles); err != nil {
		return err
	}

	// 就绪检查。
	//
	// 两个关键点：
	//  1. **所有服务一起轮询**，共用一个截止时间。按服务顺序串行等待会让第一个服务
	//     吃掉全部预算——实测 paopao-ce 的 app 排在前面、而真正慢的是 db（MySQL 首次
	//     启动要 initdb + 导入初始化 SQL，6 分钟），结果 app 把 5 分钟预算耗光。
	//  2. 容器自带 HEALTHCHECK 时优先用它的健康状态判定：官方镜像自己的健康检查
	//     比我们猜的探针更可信。
	deadline := time.Now().Add(officialReadyTimeout(st))
	pending := make([]contracts.DeployService, len(d.Services))
	copy(pending, d.Services)

	for len(pending) > 0 {
		var still []contracts.DeployService
		for _, s := range pending {
			name := names[s.As]
			if officialServiceReady(ctx, st, cp, s, name) {
				st.Log.Info("官方容器已就绪", "service", s.Service, "container", name)
				continue
			}
			still = append(still, s)
		}
		pending = still
		if len(pending) == 0 {
			break
		}
		if time.Now().After(deadline) {
			var namesLeft []string
			for _, s := range pending {
				namesLeft = append(namesLeft, s.As)
			}
			return fmt.Errorf("官方容器未在 %s 内就绪: %s",
				officialReadyTimeout(st), strings.Join(namesLeft, ", "))
		}
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	collectHostPorts(ctx, st, cp)
	return nil
}

// officialServiceReady 判断一个官方服务是否已经就绪。
func officialServiceReady(ctx context.Context, st *RunState, cp *container.ControlPlane,
	s contracts.DeployService, name string) bool {

	running, err := cp.Running(ctx, name)
	if err != nil || !running {
		return false
	}
	// 镜像自带健康检查时以它为准（-1 表示没有健康检查）。
	if status := cp.HealthStatus(ctx, name); status != "" {
		return status == "healthy"
	}
	if strings.TrimSpace(s.Ready) == "" {
		return true
	}
	// 第一个参数是**实际容器名**：runProbeSetOn 不做逻辑名解析。
	ok, _ := runProbeSetOn(ctx, st, name, "official:"+s.As,
		[]contracts.Probe{{Cmd: s.Ready, Expect: contracts.Expect{ExitCode: intPtr(0)}}},
		filepath.Join(st.OutDir, "evidence", "_prepare", "official@"+s.As),
		probeTimeout(st))
	return ok
}

// loadDotEnv 读取 .env 文件里的 KEY=VALUE（忽略注释与空行）。
func loadDotEnv(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

// reComposeVar 匹配 compose 的变量写法：${VAR:-default} / ${VAR} / $VAR。
var reComposeVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// expandComposeVars 展开 compose 文件里的变量引用。
//
// 只做最基本的 KEY 查表与 `:-默认值`，并且**查不到又没有默认值时保留原样**——
// 宁可让后续拉取报明确的镜像名错误，也不要把变量悄悄替换成空串。
func expandComposeVars(s string, vars map[string]string) string {
	return reComposeVar.ReplaceAllStringFunc(s, func(m string) string {
		sub := reComposeVar.FindStringSubmatch(m)
		key := sub[1]
		if key == "" {
			key = sub[3]
		}
		if v, ok := vars[key]; ok && v != "" {
			return v
		}
		if sub[2] != "" {
			return sub[2]
		}
		return m
	})
}

// ensureComposeImages 把官方 compose 里声明的镜像按「本地 → 官方 → 加速器」备好。
//
// 只处理带 `image:` 的服务：带 `build:` 的服务由 compose 自己构建，
// 构建时的基础镜像拉取有它自己的失败路径，这里不越权干预。
func ensureComposeImages(ctx context.Context, st *RunState, cp *container.ControlPlane, composePath string) error {
	raw, err := os.ReadFile(composePath)
	if err != nil {
		return fmt.Errorf("读取官方 compose 失败: %w", err)
	}
	var doc struct {
		Services map[string]struct {
			Image string `yaml:"image"`
			Build any    `yaml:"build"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("解析官方 compose 失败: %w", err)
	}

	mirror := ""
	if st.cfg != nil {
		mirror = st.cfg.Tools.Runtime.ImageMirror
	}

	// 官方 compose 里常见 `${MYSQL_TAG:-8.0}` 这类变量，必须按 .env 展开后才是真实镜像名。
	vars := loadDotEnv(filepath.Join(filepath.Dir(composePath), ".env"))

	seen := map[string]bool{}
	for name, svc := range doc.Services {
		img := expandComposeVars(strings.TrimSpace(svc.Image), vars)
		if img == "" || seen[img] {
			continue
		}
		// 带 build 的服务用的是本地构建出的镜像名，不需要（也不应该）去远端拉。
		if svc.Build != nil {
			continue
		}
		seen[img] = true
		if err := cp.EnsureImageWithTimeout(ctx, img, mirror, st.cfg.Tools.Runtime.ImagePullTimeout()); err != nil {
			return fmt.Errorf("服务 %s 的镜像 %s 准备失败: %w", name, img, err)
		}
	}
	if len(seen) > 0 {
		st.Log.Info("官方镜像已就绪", "count", len(seen))
	}
	return nil
}

// resolveWorkspacePath 把「工作目录内的相对路径」解析成绝对路径。
func resolveWorkspacePath(st *RunState, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("路径为空")
	}
	if filepath.IsAbs(rel) {
		return rel, nil
	}
	base := st.WorkspaceDir
	if base == "" {
		base = st.OutDir
	}
	return filepath.Join(base, filepath.FromSlash(rel)), nil
}

// ensureEnvFile 保证 compose 需要的 env 文件存在：缺失时从 .env.example 复制。
func ensureEnvFile(st *RunState, d *contracts.Deploy, composePath string) error {
	name := strings.TrimSpace(d.EnvFile)
	if name == "" {
		name = ".env"
	}
	dir := filepath.Dir(composePath)
	// EnvFile 可能是「工作目录内的相对路径」（带目录分隔符），也可能只是文件名。
	// 前者按工作目录解析，后者按 compose 所在目录解析——两种写法都要支持。
	target := filepath.Join(dir, name)
	if strings.ContainsAny(name, `/\`) {
		if p, err := resolveWorkspacePath(st, name); err == nil {
			target = p
			dir = filepath.Dir(target)
			name = filepath.Base(target)
		}
	}
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	for _, cand := range []string{name + ".example", ".env.example", ".env.sample"} {
		src := filepath.Join(dir, cand)
		if _, err := os.Stat(src); err == nil {
			b, rerr := os.ReadFile(src)
			if rerr != nil {
				return rerr
			}
			if werr := os.WriteFile(target, b, 0o644); werr != nil {
				return werr
			}
			st.Log.Info("已从示例生成 env 文件", "from", cand, "to", name)
			return nil
		}
	}
	return fmt.Errorf("没有找到 %s 或它的示例文件", name)
}

// writeDeployOverride 生成 override 文件，把容器名钉成我们的命名。
//
// 返回 (override 路径, 逻辑名 → 实际容器名)。
func writeDeployOverride(st *RunState, project string, d *contracts.Deploy) (string, map[string]string, error) {
	type svcOverride struct {
		ContainerName string `yaml:"container_name"`
	}
	doc := struct {
		Services map[string]svcOverride `yaml:"services"`
	}{Services: map[string]svcOverride{}}

	names := make(map[string]string, len(d.Services))
	for _, s := range d.Services {
		name := project + "-" + s.As
		doc.Services[s.Service] = svcOverride{ContainerName: name}
		names[s.As] = name
	}

	raw, err := yaml.Marshal(doc)
	if err != nil {
		return "", nil, fmt.Errorf("序列化 override 失败: %w", err)
	}
	dir := filepath.Join(st.OutDir, "deploy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "compose.envgear.yml")
	body := "# 由 EnvGear 生成：把官方 compose 的容器名钉死，方便探针与验收寻址。\n" + string(raw)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return "", nil, err
	}
	return path, names, nil
}

// officialReadyTimeout 是官方容器就绪等待上限。
func officialReadyTimeout(st *RunState) time.Duration {
	if st != nil && st.cfg != nil {
		return st.cfg.Tools.Runtime.ReadyTimeout()
	}
	return 120 * time.Second
}

// installMaterials 把计划里声明的物料复制进对应容器。
//
// 为什么不用卷挂载：卷是宿主机目录，**不在容器层里**——回滚到快照时卷里的改动
// 不会跟着回滚，快照也拍不到，导出时又得单独把宿主目录塞进构建上下文。
// 三者口径不一致，环境状态就会「看起来回滚了、实际没有」。
//
// 复制进去之后：物料是容器文件系统的一部分，快照/回滚/导出看到的是同一份东西。
//
// 这个函数也会被「回滚后容器重建」的路径调用，所以必须**可重复执行**（幂等）。
func installMaterials(ctx context.Context, st *RunState, cp *container.ControlPlane) error {
	if st == nil || st.Plan == nil || cp == nil {
		return nil
	}
	for _, m := range st.Plan.Guide.Mounts {
		if m.Container == exec.ControlTarget || m.Container == "" {
			continue
		}
		if strings.TrimSpace(m.LocalPath) == "" {
			continue
		}
		target := st.ResolveTarget(m.Container)
		st.Log.Info("复制物料进容器",
			"material", m.Name, "container", m.Container,
			"to", m.To, "readonly", m.IsReadonly())

		if err := cp.CopyTo(ctx, target, m.LocalPath, m.To); err != nil {
			return fmt.Errorf("物料 %s 复制进容器失败: %w", m.Name, err)
		}
		// 注意：这里**不**把物料设成只读。
		//
		// 「只读」原本是为了保护宿主目录不被 worker 写坏（那时物料是卷挂载，
		// 容器里写的每个字节都落在宿主机上）。现在物料是容器内的**副本**，
		// 宿主机那份天然安全，再 chmod 掉写权限只会挡住真正需要的事：
		// 在物料目录里跑 npm/yarn install、make、改写配置……
		// 副本被改坏也不怕：重试会回滚到快照，容器重建会重新复制一份。
	}
	return nil
}

// checkContainerReady 跑容器就绪检查：用计划里的 ready_check，缺省只看容器在跑。
func checkContainerReady(ctx context.Context, st *RunState, c contracts.Container) error {
	if c.ReadyCheck == nil || strings.TrimSpace(c.ReadyCheck.Cmd) == "" {
		return nil
	}
	dir := filepath.Join(st.OutDir, "evidence", "_prepare", "ready@"+c.Name)

	// 就绪是「等出来的」，不是「查一次就知道」的。
	//
	// postgres 首次启动要跑 initdb、JVM 应用要预热，容器 `Up` 的瞬间服务根本还没监听；
	// 只探一次会把「还没起来」误判成「起不来」（medusa 那轮 db 就是这么被判死的）。
	wait := 120 * time.Second
	if st.cfg != nil {
		wait = st.cfg.Tools.Runtime.ReadyTimeout()
	}
	deadline := time.Now().Add(wait)
	attempt := 0
	for {
		attempt++
		ok, results := runProbeSet(ctx, st, c.Name, []contracts.Probe{*c.ReadyCheck},
			dir, probeTimeout(st))
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("容器 %s 在 %s 内仍未就绪（探测 %d 次）:\n%s",
				c.Name, wait, attempt, probeSummary(results))
		}
		st.Log.Info("容器尚未就绪，等待后重试",
			"container", c.Name, "attempt", attempt,
			"reason", oneLine(probeSummary(results), 160))
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
