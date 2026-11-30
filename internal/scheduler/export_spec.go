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
// 挑 CMD、处理后台化、去重定向……）全部交给模型。调度器只回答三个问题：
//
//  1. 哪些指令属于这个容器、且真的在构建环境（kind=build）？
//  2. 关键目录长什么样（源码从哪来、依赖落在哪、哪些目录绝不能 COPY）？
//  3. 有哪几条是构建期办不到的（依赖别的容器、依赖自身服务已启动）？
//
// 任何超出这三类的判断都属于过度干预，会把模型的输出带偏——实测过一次：
// 调度器用 `nohup/setsid/&` 识别启动命令没命中，模型连 CMD 都没得写，
// 导出的容器起来就退。
type exportSpec struct {
	Container string
	Base      string
	Ports     []int
	Env       map[string]string

	// Workdirs 是执行阶段实际出现过的工作目录（仅作为线索给模型，不是强制）。
	Workdirs []string

	// Materials 是允许 COPY 进镜像的源码物料。
	Materials []exportMaterial

	// Build 是 kind=build、且构建期可以重放的命令（原样、按执行顺序）。
	Build []exportCommand
	// Runtime 是运行阶段的命令（原样）。服务由其中某一条启动。
	Runtime []exportCommand
	// Unbuildable 是构建期办不到的构建命令（依赖同网络的其他容器）。
	Unbuildable []exportCommand

	// DependencyDirs 是依赖/产物目录，禁止 COPY（必须由 RUN 安装或生成）。
	DependencyDirs []string

	// Notes 是给模型的边界提示：只描述事实与约束，不描述怎么改命令。
	Notes []string

	// EntryCmd 是计划里声明的「容器起来后默认执行什么」（容器内视角）。
	// 没有 runtime 阶段命令时，模型只能靠它产出能常驻的 CMD。
	EntryCmd string

	// MaterialOnly 表示该容器没有任何 build/runtime 命令——环境完全由物料构成。
	// 这种情况下仍然要产出 Dockerfile（FROM + COPY 物料 + 常驻 CMD），
	// 否则用户拿到的是一个没有镜像的环境。
	MaterialOnly bool

	// HasHealthcheck 在翻译完成后回填：Dockerfile 里是否真的写了 HEALTHCHECK。
	// 导出 compose 的 depends_on 条件以它为准，而不是以计划里的 ready_check 为准——
	// 计划有 ready_check 但模型没写 HEALTHCHECK 时，service_healthy 会让 compose 起不来。
	HasHealthcheck bool

	// LaunchStage 是「启动命令所在的 stage」——只用来推导 compose 的启动顺序，
	// 不参与 Dockerfile 的任何判断。
	LaunchStage string
}

// infraImagePrefixes 是自带常驻入口的镜像前缀。
//
// 对这类镜像，Dockerfile 不写 CMD 也能把容器跑起来（继承镜像的），所以导出时允许
// 「什么都写、直接继承」。其余镜像必须显式给出 CMD——否则镜像起来就退出，
// 用户拿到的环境等于没有。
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
	// 去掉 registry 前缀与 tag：docker.m.daocloud.io/library/postgres:16 → postgres
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.Index(base, ":"); i >= 0 {
		base = base[:i]
	}
	// 只对「纯物料环境」放宽：有运行命令就必须自己写 CMD，不许赖镜像默认值。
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
//
// 只有主入口容器才有 entry.cmd（`usage.entry.container`）。它和运行阶段命令是
// 互相独立的两个来源：有 runtime 阶段命令时以命令为准（更真实），没有时靠它兜底。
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
	// To 是容器内目标路径（物料在运行时被复制到这里）。
	To string
	// CtxPath 是它在构建上下文里的相对路径，Dockerfile 的 COPY 用它。
	CtxPath string
	// Referenced 表示有命令真的引用过它（false 时可能不需要 COPY）。
	Referenced bool
}

// exportCommand 是一条原始命令及其出处。
type exportCommand struct {
	Stage   string
	Phase   string
	Command string
}

// buildExportSpec 从配方里抽出某个容器的结构化事实。
//
// 这里只做「分类」不做「改写」：kind/phase 决定去留，命令文本一个字都不动。
func buildExportSpec(c contracts.Container, mounts []contracts.Mount, entries []RecipeEntry,
	peers []string, entryCmd string) *exportSpec {

	spec := &exportSpec{
		Container: c.Name,
		Base:      c.Image,
		Ports:     append([]int(nil), c.Ports...),
		Env:       c.Env,
		EntryCmd:  strings.TrimSpace(entryCmd),
	}

	// 物料：声明给本容器的都列出来；真正被命令引用过的标记出来。
	var mine []contracts.Mount
	for _, m := range mounts {
		if m.Container == c.Name {
			mine = append(mine, m)
		}
	}
	for _, m := range mine {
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
		})
	}

	// 依赖/产物目录：只作为「禁止 COPY」的事实告诉模型。
	spec.DependencyDirs = dedupePaths(append(
		detectDerivedDirs(entries, mine),
		stateDirsFromEntries(entries)...,
	))

	// 命令分类。
	workdirs := map[string]bool{}
	for _, e := range entries {
		switch e.Phase {
		case "build", "runtime":
		default:
			continue // verify 阶段是检查，不是环境构建
		}
		cmd := strings.TrimSpace(e.Command)
		if cmd == "" {
			continue
		}
		// 意图判定：worker 标的 kind 优先；旧配方没有 kind 时退回字面启发式。
		switch strings.ToLower(strings.TrimSpace(e.Kind)) {
		case "probe":
			continue
		default:
			if e.Kind == "" && isDiagnosticOnly(cmd) {
				continue
			}
		}

		for _, d := range reCdPath.FindAllStringSubmatch(joinContinuations(cmd), -1) {
			if p := strings.TrimSpace(d[1]); strings.HasPrefix(p, "/") {
				workdirs[strings.TrimSuffix(p, "/")] = true
			}
		}

		item := exportCommand{Stage: e.Stage, Phase: e.Phase, Command: cmd}
		switch {
		case refsPeer(cmd, peers):
			// 构建期没有 compose 网络，这类命令必然失败——如实告诉模型。
			spec.Unbuildable = append(spec.Unbuildable, item)
		case e.Phase == "build":
			spec.Build = append(spec.Build, item)
		default:
			spec.Runtime = append(spec.Runtime, item)
		}
	}

	if n := len(spec.Runtime); n > 0 {
		spec.LaunchStage = spec.Runtime[n-1].Stage
	}

	// 没有任何 build/runtime 命令：环境 100% 由物料构成。
	// 这时仍然要产出镜像，所以把所有物料都当成「必须 COPY」——
	// 没有命令可用来判定引用关系，漏掉任何一份都会得到一个空镜像。
	spec.MaterialOnly = len(spec.Build) == 0 && len(spec.Runtime) == 0
	if spec.MaterialOnly {
		for i := range spec.Materials {
			spec.Materials[i].Referenced = true
		}
	}
	spec.Workdirs = sortedKeys(workdirs)
	spec.Notes = boundaryNotes(spec)
	return spec
}

// boundaryNotes 汇总「模型的输出必须满足的边界」。
//
// 只写事实与约束，不写"该怎么改这条命令"——那是模型的判断。
func boundaryNotes(s *exportSpec) []string {
	notes := []string{
		"依赖（node_modules / vendor / .venv / site-packages / dist / target / 包缓存等）绝不能 COPY，" +
			"必须由 RUN 安装或生成。只允许 COPY 源码物料。",
		"容器启动命令必须让服务常驻；如果启动方式本身是后台化/一次性的，需要自己处理成前台常驻。",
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
	notes = append(notes, "如果基础镜像是数据库/缓存这类自带启动入口的镜像，可以完全不写 CMD（继承镜像即可）。")
	return notes
}

// prompt 把结构化事实渲染成给模型的用户消息。
//
// 这里只描述「有什么」，不描述「该怎么翻译成 Dockerfile」——翻译规则在系统提示词里。
func (s *exportSpec) prompt() string {
	var b strings.Builder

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
		if !m.Referenced {
			state = "没有任何命令引用，可以不 COPY"
		}
		fmt.Fprintf(&b, "- `%s` → 容器内 `%s`（%s）\n", m.CtxPath, m.To, state)
	}
	b.WriteString("\n")

	b.WriteString("## 构建命令（kind=build，按执行顺序，原样）\n")
	if len(s.Build) == 0 {
		b.WriteString("（无）\n")
	}
	for i, c := range s.Build {
		fmt.Fprintf(&b, "%d. [%s/%s]\n%s\n\n", i+1, c.Stage, c.Phase, c.Command)
	}

	if len(s.Unbuildable) > 0 {
		b.WriteString("## 构建期办不到的命令（需要同网络的其他容器）\n")
		for i, c := range s.Unbuildable {
			fmt.Fprintf(&b, "%d. [%s/%s]\n%s\n\n", i+1, c.Stage, c.Phase, c.Command)
		}
	}

	if len(s.Runtime) > 0 {
		b.WriteString("## 运行阶段命令（服务由其中某一条启动）\n")
		for i, c := range s.Runtime {
			fmt.Fprintf(&b, "%d. [%s/%s]\n%s\n\n", i+1, c.Stage, c.Phase, c.Command)
		}
	}

	if s.MaterialOnly {
		b.WriteString("## 这个容器没有任何构建/运行命令\n")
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

// sortedKeys 返回排序后的 map 键，保证提示词稳定（同样的输入给模型同样的文本）。
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// materialNeeded 判断某份物料是否需要复制进构建上下文。
//
// 只有被命令引用过的物料才复制：没被引用的物料进了上下文也只是白占体积。
func materialNeeded(spec *exportSpec, name string) bool {
	for _, m := range spec.Materials {
		if m.Name == name {
			return m.Referenced
		}
	}
	return false
}
