package scheduler

import (
	"fmt"
	"sort"
	"strings"

	"envgear/internal/contracts"
)

// exportSpec 是「导出一个容器」所需的全部**结构化事实**。
//
// 它刻意不含任何 Dockerfile 文本：把命令翻译成 Dockerfile（合并 RUN、抽 WORKDIR、
// 挑 CMD、处理后台化、去重定向……）全部交给模型。
//
// 与旧版最大的区别：**不再替模型筛掉 probe**。worker 执行过的每条成功命令都会
// 出现在 All 里，并带上 kind / 阶段 / 目的。哪些是「看一眼」、哪些是「真正改变
// 最终状态」，由模型结合检查点结论与验收证据自己判断。
//
// 这个改动来自一次真实失败：修复动作是 `rm -rf /tmp/task-0101-poc`，worker 标了
// build，但因为它带着 `ls`/`echo` 自检，旧提示词让模型把它当成「自检」删掉了，
// 导出的镜像因此完全没有修复。
type exportSpec struct {
	Container string
	Base      string
	Ports     []int
	Env       map[string]string

	// Workdirs 是执行阶段实际出现过的工作目录（仅作为线索给模型，不是强制）。
	Workdirs []string

	// Materials 是允许 COPY 进镜像的源码物料。
	Materials []exportMaterial
	// MaterialPrefix 是构建上下文里的物料目录前缀（materials/ 或 assets/）。
	MaterialPrefix string

	// All 是 worker 成功执行过的**全部**命令，按执行顺序。
	All []exportCommand
	// Build 是「改变环境」的构建命令（提示性分类，不是唯一依据）。
	Build []exportCommand
	// Runtime 是运行阶段命令（原样）。
	Runtime []exportCommand
	// Probes 是只读观测/验证命令（提示性分类）。它们也可能包含关键状态变更，
	// 所以仍然交给模型判断，不在这里丢弃。
	Probes []exportCommand
	// Unbuildable 是构建期办不到的构建命令（依赖同网络的其他容器）。
	Unbuildable []exportCommand

	// ExcludedChanges 是 worker 标了 exclude、但看起来会改变状态（非纯观测）的命令。
	// 不直接丢弃，而是单独列给翻译模型复核，避免误标导致修复丢失。
	ExcludedChanges []exportCommand

	// DependencyDirs 是依赖/产物目录，禁止 COPY（必须由 RUN 安装或生成）。
	DependencyDirs []string

	// Notes 是给模型的边界提示：只描述事实与约束，不描述怎么改命令。
	Notes []string

	// EntryCmd 是计划里声明的「容器起来后默认执行什么」（容器内视角）。
	EntryCmd string

	// MaterialOnly 表示该容器没有任何成功命令——环境完全由物料构成。
	MaterialOnly bool
	// OnlyObservations 表示有命令，但都被标成 probe/verify，没有明显 build。
	OnlyObservations bool

	// HasHealthcheck 在翻译完成后回填：Dockerfile 里是否真的写了 HEALTHCHECK。
	HasHealthcheck bool

	// LaunchStage 是「启动命令所在的 stage」——只用来推导 compose 的启动顺序。
	LaunchStage string

	// ---- 任务级事实（决定「为什么需要这些命令」） ----

	TaskID      string
	TaskKind    string
	TaskSummary string
	CVE         *contracts.CVETask
	FrozenPaths []string
	Submission  string
	Competition bool
	// Diagnosis 是规划器给出的根因结论；Assumptions 是它依赖的关键前提。
	// 这两项能解释「某条看起来像自检的命令为什么其实是修复」。
	Diagnosis   string
	Assumptions []string
	Acceptance  exportAcceptance
	StageNotes  []exportStageNote
}

// exportAcceptance 是任务级验收的事实，给翻译模型判断「哪些状态必须保留」。
type exportAcceptance struct {
	Kind     string
	RunIn    string
	Cmd      string
	Expect   contracts.Expect
	State    string
	Reason   string
	Observed string
}

// exportStageNote 是执行者在某个检查点结束时留下的结论。
//
// 这是「为什么这条命令重要」的关键上下文：planner 诊断出根因、worker 验证成功，
// 但导出只看到命令文本时很容易把修复误判为自检。把结论一并交给翻译模型。
type exportStageNote struct {
	Stage     string
	Container string
	Phase     string
	Goal      string
	Answer    string
}

// infraImagePrefixes 是自带常驻入口的镜像前缀。
var infraImagePrefixes = []string{
	"postgres", "mysql", "mariadb", "percona", "redis", "valkey", "mongo",
	"memcached", "rabbitmq", "elasticsearch", "opensearch", "minio", "kafka",
	"nats", "clickhouse", "influxdb", "etcd", "zookeeper", "consul",
}

// inheritsInfraCmd 判断基础镜像是否自带常驻入口（允许不写 CMD）。
func inheritsInfraCmd(spec *exportSpec) bool {
	if spec == nil {
		return false
	}
	base := strings.ToLower(spec.Base)
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.Index(base, ":"); i >= 0 {
		base = base[:i]
	}
	if !spec.MaterialOnly {
		return false
	}
	for _, pre := range infraImagePrefixes {
		if strings.HasPrefix(base, pre) {
			return true
		}
	}
	return false
}

// entryCmdOf 取计划里为某个容器声明的「容器默认执行什么」。
func entryCmdOf(g *contracts.Guide, container string) string {
	if g == nil || container == "" {
		return ""
	}
	if g.Usage.Entry.Container != container {
		return ""
	}
	return g.Usage.Entry.Cmd
}

// exportMaterial 是一份可以 COPY 进镜像的源码物料。
type exportMaterial struct {
	Name string
	To   string
	// CtxPath 是它在构建上下文里的相对路径，Dockerfile 的 COPY 用它。
	CtxPath string
	// Referenced 表示有命令真的引用过它。
	Referenced bool
	// External 表示运行时由外部提供（例如官方 PoC 挂载），不要 COPY。
	External bool
}

// exportCommand 是一条原始命令及其出处。
type exportCommand struct {
	Seq   int
	Stage string
	Phase string
	Kind  string
	// DockerfileHint 是 worker 对「这条命令是否进 Dockerfile」的提示：
	// include | exclude | unsure。它只是提示，模型仍会看到全部命令。
	DockerfileHint string
	Purpose        string
	Command        string
}

// buildExportSpec 从配方里抽出某个容器的结构化事实。
//
// 这里只做「分类」不做「改写」：命令文本一个字都不动，也不丢弃任何一条。
func buildExportSpec(c contracts.Container, mounts []contracts.Mount, entries []RecipeEntry,
	peers []string, entryCmd string) *exportSpec {

	spec := &exportSpec{
		Container:      c.Name,
		Base:           c.Image,
		Ports:          append([]int(nil), c.Ports...),
		Env:            c.Env,
		EntryCmd:       strings.TrimSpace(entryCmd),
		MaterialPrefix: "materials",
	}

	for _, m := range mounts {
		if m.Container != c.Name {
			continue
		}
		ref := false
		for _, e := range entries {
			if strings.Contains(e.Command, m.To) {
				ref = true
				break
			}
		}
		spec.Materials = append(spec.Materials, exportMaterial{
			Name:       m.Name,
			To:         m.To,
			CtxPath:    "materials/" + safeName(m.Name),
			Referenced: ref,
			External:   m.External,
		})
	}

	spec.DependencyDirs = dedupePaths(append(
		detectDerivedDirs(entries, mounts),
		stateDirsFromEntries(entries)...,
	))

	workdirs := map[string]bool{}
	for _, e := range entries {
		cmd := strings.TrimSpace(e.Command)
		if cmd == "" {
			continue
		}
		for _, d := range reCdPath.FindAllStringSubmatch(joinContinuations(cmd), -1) {
			if p := strings.TrimSpace(d[1]); strings.HasPrefix(p, "/") {
				workdirs[strings.TrimSuffix(p, "/")] = true
			}
		}

		kind := strings.ToLower(strings.TrimSpace(e.Kind))
		hint := strings.ToLower(strings.TrimSpace(e.Dockerfile))
		if hint == "" {
			hint = "unsure"
		}
		item := exportCommand{
			Seq:            e.Seq,
			Stage:          e.Stage,
			Phase:          e.Phase,
			Kind:           kind,
			DockerfileHint: hint,
			Purpose:        strings.TrimSpace(e.Purpose),
			Command:        cmd,
		}
		spec.All = append(spec.All, item)

		// worker 明确说「不进 Dockerfile」，但命令看起来会改状态：不要按标注丢弃，
		// 单独列出来让翻译模型复核（真实事故：`rm -rf /tmp/...` 被误标成 probe）。
		if hint == "exclude" && !isDiagnosticOnly(cmd) {
			spec.ExcludedChanges = append(spec.ExcludedChanges, item)
		}

		switch {
		case refsPeer(cmd, peers):
			spec.Unbuildable = append(spec.Unbuildable, item)
		case e.Phase == "verify":
			// verify 阶段默认是验证动作（跑 PoC、比对输出）；即使 worker 标了 build，
			// 命令本身仍然在 All 里，翻译模型会自己判断它是否改变了最终状态。
			spec.Probes = append(spec.Probes, item)
		case kind == "probe":
			spec.Probes = append(spec.Probes, item)
		case kind == "build":
			if e.Phase == "runtime" {
				spec.Runtime = append(spec.Runtime, item)
			} else {
				spec.Build = append(spec.Build, item)
			}
		default:
			// 旧配方没有 kind：退回字面启发式，但仍然保留在 All 里。
			if isDiagnosticOnly(cmd) {
				spec.Probes = append(spec.Probes, item)
			} else if e.Phase == "runtime" {
				spec.Runtime = append(spec.Runtime, item)
			} else {
				spec.Build = append(spec.Build, item)
			}
		}
	}

	if n := len(spec.Runtime); n > 0 {
		spec.LaunchStage = spec.Runtime[n-1].Stage
	}

	spec.MaterialOnly = len(spec.All) == 0
	spec.OnlyObservations = len(spec.All) > 0 && len(spec.Build) == 0 && len(spec.Runtime) == 0
	if spec.MaterialOnly || spec.OnlyObservations {
		// 没有明显构建命令时无法从命令反推物料引用关系；漏掉任何一份都可能
		// 得到一个缺东西的镜像，所以全部保留。
		for i := range spec.Materials {
			spec.Materials[i].Referenced = true
		}
	}
	spec.Workdirs = sortedKeys(workdirs)
	spec.Notes = boundaryNotes(spec)
	return spec
}

// applyMaterialPrefix 把物料路径改到别的上下文目录（比赛交付用 assets/）。
func (s *exportSpec) applyMaterialPrefix(prefix string) {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return
	}
	s.MaterialPrefix = prefix
	for i := range s.Materials {
		s.Materials[i].CtxPath = prefix + "/" + safeName(s.Materials[i].Name)
	}
}

// boundaryNotes 汇总「模型的输出必须满足的边界」。
func boundaryNotes(s *exportSpec) []string {
	notes := []string{
		"依赖（node_modules / vendor / .venv / site-packages / dist / target / 包缓存等）绝不能 COPY，" +
			"必须由 RUN 安装或生成。只允许 COPY 源码物料。",
		"容器启动命令必须让服务常驻；如果启动方式本身是后台化/一次性的，需要自己处理成前台常驻。",
		"你拿到的是 worker 执行过的**全部**成功命令，包括 probe。不要因为一条命令看起来像" +
			"自检/清理就删掉它；判断标准是：缺少它，最终镜像还能不能通过任务级验收。",
		"尤其注意 rm / mv / ln / chmod / sed -i / 写文件 这类状态变更，即使它们夹在 echo/ls 之间，" +
			"也可能是修复本身（实测：删掉一个被污染的目录才让 PoC 触发成功）。",
	}
	if len(s.DependencyDirs) > 0 {
		notes = append(notes, "下列目录在运行时是依赖或产物，构建期应由 RUN 重新生成，不要 COPY："+
			strings.Join(s.DependencyDirs, "、"))
	}
	if len(s.Unbuildable) > 0 {
		notes = append(notes, "有些构建命令在 docker build 阶段办不到（要连同一网络里的其他容器），"+
			"已在下面单列；请自行决定注释掉还是推迟到启动时执行。")
	}
	if len(s.Runtime) > 0 {
		notes = append(notes, "运行阶段的命令默认依赖服务已经起来，构建期无法执行；"+
			"其中「启动服务」的那条应当成为 CMD，其余请自行判断是否需要保留。")
	}
	if len(s.FrozenPaths) > 0 {
		notes = append(notes, "冻结路径禁止写入："+strings.Join(s.FrozenPaths, "、")+
			"（Dockerfile 里不要出现改动这些路径的 RUN/COPY）")
	}
	if s.Competition {
		notes = append(notes, "这是比赛交付：只产出单容器镜像；第一条 FROM 必须是上面给出的基础镜像；"+
			"不要生成 docker-compose；构建期不能联网。")
	}
	notes = append(notes, "如果基础镜像是数据库/缓存这类自带启动入口的镜像，可以完全不写 CMD（继承镜像即可）。")
	return notes
}

// prompt 把结构化事实渲染成给模型的用户消息。
func (s *exportSpec) prompt() string {
	var b strings.Builder

	b.WriteString("## 任务\n")
	fmt.Fprintf(&b, "- 任务标识：%s\n", s.TaskID)
	fmt.Fprintf(&b, "- 类型：%s\n", s.TaskKind)
	if s.TaskSummary != "" {
		fmt.Fprintf(&b, "- 目标：%s\n", s.TaskSummary)
	}
	if s.CVE != nil {
		fmt.Fprintf(&b, "- 漏洞：%s（%s %s）\n", s.CVE.ID, s.CVE.Component, s.CVE.VulnerableVersion)
		if s.CVE.TriggerPrecondition != "" {
			fmt.Fprintf(&b, "- 触发前提：%s\n", s.CVE.TriggerPrecondition)
		}
	}
	if len(s.FrozenPaths) > 0 {
		fmt.Fprintf(&b, "- 冻结路径（禁止修改）：%s\n", strings.Join(s.FrozenPaths, "、"))
	}
	if s.Submission != "" {
		fmt.Fprintf(&b, "- 交付形态：%s\n", s.Submission)
	}
	if s.Diagnosis != "" {
		fmt.Fprintf(&b, "- 规划器诊断：%s\n", clipText(s.Diagnosis, 2000))
	}
	if len(s.Assumptions) > 0 {
		b.WriteString("- 关键前提：\n")
		for _, a := range s.Assumptions {
			fmt.Fprintf(&b, "  - %s\n", clipText(a, 500))
		}
	}
	b.WriteString("\n")

	b.WriteString("## 容器\n")
	fmt.Fprintf(&b, "- 逻辑名：%s\n", s.Container)
	fmt.Fprintf(&b, "- 基础镜像：%s\n", s.Base)
	if len(s.Ports) > 0 {
		fmt.Fprintf(&b, "- 端口：%v（容器内）\n", s.Ports)
	}
	if len(s.Env) > 0 {
		keys := sortedKeys(s.Env)
		b.WriteString("- 环境变量（来自计划，可能需要写成 ENV）：\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "  - %s=%s\n", k, s.Env[k])
		}
	}
	if len(s.Workdirs) > 0 {
		fmt.Fprintf(&b, "- 执行阶段用过的工作目录（仅供参考）：%s\n", strings.Join(s.Workdirs, "、"))
	}
	b.WriteString("\n")

	b.WriteString("## 源码物料（构建上下文里唯一允许 COPY 的东西）\n")
	if len(s.Materials) == 0 {
		b.WriteString("（无）\n")
	}
	for _, m := range s.Materials {
		state := "被命令引用过"
		if m.External {
			state = "**外部提供，不要 COPY 进镜像**（判分/运行时由外部挂载）"
		} else if !m.Referenced {
			state = "没有任何命令引用，可以不 COPY"
		}
		fmt.Fprintf(&b, "- `%s` → 容器内 `%s`（%s）\n", m.CtxPath, m.To, state)
	}
	b.WriteString("\n")

	// 这是最重要的一段：全部命令，按实际执行顺序，带意图与目的。
	b.WriteString("## worker 执行过的全部成功命令（按顺序；kind 只是 worker 的自述）\n")
	all := s.All
	if len(all) == 0 {
		// 直接构造的测试/旧数据可能只填了分类列表；把它们合起来，避免漏掉命令。
		all = append(all, s.Build...)
		all = append(all, s.Runtime...)
		all = append(all, s.Probes...)
	}
	if len(all) == 0 {
		b.WriteString("（无）\n")
	}
	for _, c := range all {
		kind := c.Kind
		if kind == "" {
			kind = "未标注"
		}
		hint := c.DockerfileHint
		if hint == "" {
			hint = "unsure"
		}
		fmt.Fprintf(&b, "%d. [%s/%s] kind=%s dockerfile=%s\n", c.Seq, c.Stage, c.Phase, kind, hint)
		if c.Purpose != "" {
			fmt.Fprintf(&b, "   purpose: %s\n", c.Purpose)
		}
		fmt.Fprintf(&b, "%s\n\n", c.Command)
	}

	if len(s.ExcludedChanges) > 0 {
		b.WriteString("## worker 标了 exclude、但看起来会改变状态的命令（必须复核）\n")
		b.WriteString("下面的命令被 worker 标注为「不需要进 Dockerfile」，但按内容看不是纯观测。\n")
		b.WriteString("不要因为标注就丢弃：如果它改变了最终镜像状态，必须翻译进 Dockerfile；\n")
		b.WriteString("如果确认只是运行期诊断，请在最终 Dockerfile 的注释里说明为什么排除。\n")
		for _, c := range s.ExcludedChanges {
			fmt.Fprintf(&b, "- [%s/%s] %s\n", c.Stage, c.Phase, c.Command)
		}
		b.WriteString("\n")
	}

	if len(s.Unbuildable) > 0 {
		b.WriteString("## 构建期办不到的命令（需要同网络的其他容器）\n")
		for _, c := range s.Unbuildable {
			fmt.Fprintf(&b, "- [%s/%s] %s\n", c.Stage, c.Phase, c.Command)
		}
		b.WriteString("\n")
	}

	if len(s.Runtime) > 0 {
		b.WriteString("## 运行阶段命令（服务由其中某一条启动）\n")
		for _, c := range s.Runtime {
			fmt.Fprintf(&b, "- [%s] %s\n", c.Stage, c.Command)
		}
		b.WriteString("\n")
	}

	if len(s.StageNotes) > 0 {
		b.WriteString("## 执行者在各检查点结束时的结论\n")
		for _, n := range s.StageNotes {
			fmt.Fprintf(&b, "### %s（%s/%s）\n", n.Stage, n.Container, n.Phase)
			if n.Goal != "" {
				fmt.Fprintf(&b, "- 目标：%s\n", n.Goal)
			}
			if n.Answer != "" {
				fmt.Fprintf(&b, "- 结论：\n%s\n", clipText(n.Answer, 4000))
			}
			b.WriteString("\n")
		}
	}

	if s.Acceptance.Cmd != "" || s.Acceptance.State != "" {
		b.WriteString("## 任务级验收（导出物必须仍然满足）\n")
		if s.Acceptance.State != "" {
			fmt.Fprintf(&b, "- 运行期结果：%s（%s）\n", s.Acceptance.State, s.Acceptance.Reason)
		}
		fmt.Fprintf(&b, "- 在容器 %s 执行：`%s`\n", s.Acceptance.RunIn, s.Acceptance.Cmd)
		fmt.Fprintf(&b, "- 期望：%s\n", expectText(s.Acceptance.Expect))
		if s.Acceptance.Observed != "" {
			fmt.Fprintf(&b, "- 实测输出：%s\n", clipText(s.Acceptance.Observed, 4000))
		}
		b.WriteString("\n")
	}

	if s.OnlyObservations {
		b.WriteString("## 有命令，但看起来都是只读观测\n")
		b.WriteString("worker 把全部命令都标成了 probe/verify，没有明确的构建动作。这有两种可能：\n")
		b.WriteString("1. 环境确实由物料和一个常驻入口构成 —— 产出最小镜像；\n")
		b.WriteString("2. 关键状态变更被误标成 probe —— 请按命令内容自己判断，**不要按 kind 一概丢弃**。\n")
		b.WriteString("- `CMD` **必须让容器常驻**：用户要 `docker exec` 进去触发/排查。\n")
		if s.EntryCmd != "" {
			fmt.Fprintf(&b, "- 计划声明的入口命令是 `%s`，请以它作为 `CMD`（需要包装就包一层 sh，\n"+
				"  但必须保持在前台常驻）。\n", s.EntryCmd)
		} else {
			b.WriteString("- 计划没有声明入口命令。若基础镜像自带长期运行的入口（数据库/缓存类），\n")
			b.WriteString("  可以继承并在注释里说明；否则用 `[\"sleep\",\"infinity\"]` 之类保持存活。\n")
		}
		b.WriteString("\n")
	}

	if s.MaterialOnly {
		b.WriteString("## 这个容器没有任何成功命令\n")
		b.WriteString("环境内容全部来自上面的物料。请产出**最小镜像**：\n")
		b.WriteString("- 只需要 `FROM` + 复制物料，不要重放任何检查命令（那些是验证动作，不是构建步骤）。\n")
		b.WriteString("- `CMD` **必须让容器常驻**：用户要 `docker exec` 进去触发/排查。\n")
		if s.EntryCmd != "" {
			fmt.Fprintf(&b, "- 计划声明的入口命令是 `%s`，请以它作为 `CMD`（需要包装就包一层 sh，\n"+
				"  但必须保持在前台常驻）。\n", s.EntryCmd)
		} else {
			b.WriteString("- 计划没有声明入口命令。若基础镜像自带长期运行的入口（数据库/缓存类），\n")
			b.WriteString("  可以继承并在注释里说明；否则用 `[\"sleep\",\"infinity\"]` 之类保持存活。\n")
		}
		b.WriteString("\n")
	}

	if s.EntryCmd != "" && len(s.Runtime) == 0 {
		b.WriteString("## 启动方式\n")
		fmt.Fprintf(&b, "计划声明该容器的入口命令是：`%s`\n", s.EntryCmd)
		b.WriteString("请把它作为 `CMD`（或包装成前台常驻的形式），让镜像起来就能对外服务。\n\n")
	}

	b.WriteString("## 边界\n")
	for _, n := range s.Notes {
		fmt.Fprintf(&b, "- %s\n", n)
	}
	b.WriteString("\n请输出一个 ```dockerfile 代码块。\n")
	return b.String()
}

// sortedKeys 返回排序后的 map 键，保证提示词稳定。
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// materialNeeded 判断某份物料是否需要复制进构建上下文。
func materialNeeded(spec *exportSpec, name string) bool {
	for _, m := range spec.Materials {
		if m.Name == name {
			return m.Referenced && !m.External
		}
	}
	return false
}
