package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"envgear/internal/config"
	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/exec"
	"envgear/internal/prompts"
	"gopkg.in/yaml.v3"
)

// 导出的产物结构：
//
//	export/
//	  compose.yaml           用 build: 指向下面每个容器的 Dockerfile
//	  <container>/Dockerfile
//	  <container>/materials/ 物料副本（COPY 进镜像，导出物自包含）
//	  README.md              怎么起、每层是怎么来的、哪些命令被删掉了

// imagePlan 是一个容器的镜像构建计划（翻译的中间结果）。
type imagePlan struct {
	Container string
	Base      string
	Workdir   string

	EnvLines  []string // ENV 指令
	CopyLines []string // COPY 指令
	RunLines  []string // RUN 指令（不含 "RUN " 前缀）
	CmdLine   string   // 已格式化的 CMD
	// CmdWorkdir 是启动命令要求的工作目录（从命令里的 cd <dir> 推出）。
	// 少了它，服务进程会在错误的目录里启动然后立刻退出（实测 medusa 就是这个问题）。
	CmdWorkdir string
	// CmdFromImage 表示「不要覆盖镜像自带的 CMD」。
	// 数据库/缓存这类基础镜像自带正确的启动命令；worker 的启动命令往往是
	// 后台化的一次性指令（edis-server --daemonize yes、pg_ctlcluster start、... &），
	// 拿它当 PID 1 只会让容器起来就退。
	CmdFromImage bool

	// LaunchStage 是被翻译成 CMD 的那个 stage，用来推导容器启动顺序。
	LaunchStage string

	// InitLines 是「构建期必须连别的容器」的命令。
	// docker build 阶段没有 compose 网络，这类命令必然失败（psql 连不上 db），
	// 所以它们被挪到容器启动时先跑一遍（见 init.sh）。
	InitLines []string

	// DependencyDirs 是「依赖/产物目录」清单：只用于提示翻译器不要 COPY 它们，
	// 不参与任何捕获。
	DependencyDirs []string

	// BuildKept / ProbeSkipped 是翻译期的统计，写进日志便于判断配方质量。
	BuildKept    int
	ProbeSkipped int
	HealthLine   string // 已格式化的 HEALTHCHECK

	// DerivedDirs 是「从运行中的容器捕获进来的派生目录」（见 detectDerivedDirs）。
	DerivedDirs []string

	// CopiedMounts 记录真正被 COPY 进镜像的物料名。
	// 复制构建上下文时按它取，而不是去 COPY 行里做字符串匹配（同名前缀会误判）。
	CopiedMounts []string

	// Notes 记录翻译过程中做的判断，写进 README 供人复核。
	Notes []string
	// Dropped 记录因为「构建时复现失败」被剔除的命令（由验证环节回填）。
	Dropped []string
}

// ExportResult 是一次导出的结果。
type ExportResult struct {
	Dir         string
	ComposeFile string
	Plans       []*imagePlan

	// BuildLog 是最后一次 `docker compose up --build` 的输出。
	BuildLog string
	// Started 表示导出产物是否成功启动。
	Started bool
	// Checks 是在导出产物上跑验收的结果。
	Checks []contracts.ProbeResult
	// Official 表示这是官方 docker 资产原样交付（没有做 Dockerfile 翻译）。
	Official bool
	// Copied 是交付的文件名清单。
	Copied []string

	// Verified 表示导出产物通过了「能启动 + 能达成验收」。
	Verified bool
	// Tolerant 表示最终是用「容错模式」构建成功的：单条构建命令失败不会中断
	// 镜像构建，因此镜像内容可能与该容器当时的真实状态有偏差。
	Tolerant bool
	// Failure 是导出验证失败时的原因。
	Failure string
}

// ExportPhase 把构建配方翻译成 Dockerfile + compose。
//
// 翻译只做机械映射，不调用模型：
//   - 每个容器的成功命令按原顺序变成 RUN
//   - 独立的 export 语句变成 ENV
//   - 物料按「命令里真的引用过」决定是否 COPY
//   - 最后一条后台启动命令变成 CMD
//
// exportOfficial 把官方 docker 资产原样交付。
//
// 目录结构：
//
//	export/official/  ← 项目自带的 compose / Dockerfile / env
//	export/README.md  ← 怎么用、怎么验证、验证结论
func (p *ExportPhase) exportOfficial(st *RunState) error {
	g := &st.Plan.Guide
	d := g.Deploy
	dir := filepath.Join(st.OutDir, "export")
	dst := filepath.Join(dir, "official")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("创建导出目录失败: %w", err)
	}

	composePath, err := resolveWorkspacePath(st, d.ComposeFile)
	if err != nil {
		return err
	}
	if _, err := os.Stat(composePath); err != nil {
		return fmt.Errorf("官方 compose 文件不存在: %s", composePath)
	}

	copied := []string{}
	copyOne := func(src, name string) {
		if src == "" {
			return
		}
		if _, err := os.Stat(src); err != nil {
			return
		}
		b, rerr := os.ReadFile(src)
		if rerr != nil {
			return
		}
		if werr := os.WriteFile(filepath.Join(dst, name), b, 0o644); werr != nil {
			return
		}
		copied = append(copied, name)
	}

	composeCopy := filepath.Base(composePath)
	copyOne(composePath, composeCopy)
	base := filepath.Dir(composePath)
	copyOne(filepath.Join(base, "Dockerfile"), "Dockerfile")

	// env 文件：EnvFile 可能是工作目录相对路径，也可能是 compose 同目录的文件名。
	envName := strings.TrimSpace(d.EnvFile)
	if envName == "" {
		envName = ".env"
	}
	envSrc := filepath.Join(base, envName)
	if strings.ContainsAny(envName, `/\`) {
		if p, perr := resolveWorkspacePath(st, envName); perr == nil {
			envSrc = p
		}
	}
	copyOne(envSrc, ".env.example")

	// override 文件：它固定了容器名，是复现的必要条件；即使本次进程没准备过
	// （例如只重跑导出），也按标准位置去找。
	for _, cand := range append(st.DeployFiles, filepath.Join(st.OutDir, "deploy", "compose.envgear.yml")) {
		if cand != "" && filepath.Base(cand) == "compose.envgear.yml" {
			copyOne(cand, "compose.envgear.yml")
		}
	}

	res := &ExportResult{
		Dir:         dir,
		Verified:    true,
		Official:    true,
		Copied:      copied,
		ComposeFile: filepath.Join(dst, composeCopy),
	}
	st.Export = res
	if err := writeOfficialReadme(dir, st); err != nil {
		st.Log.Warn("写导出说明失败", "err", err)
	}
	st.Log.Info("已交付官方 docker 资产", "dir", dst, "files", strings.Join(copied, ", "))
	return nil
}

// writeOfficialReadme 写官方模式下的导出说明。
func writeOfficialReadme(dir string, st *RunState) error {
	d := st.Plan.Guide.Deploy
	var b strings.Builder
	b.WriteString("# 交付说明（官方 docker 资产模式）\n\n")
	b.WriteString("本次环境的部署方式来自项目**自带**的 docker 资产；我们只把容器名钉成可预期的名字，\n")
	b.WriteString("以便验证器寻址。产物里没有任何翻译出来的 Dockerfile。\n\n")

	fmt.Fprintf(&b, "## 官方 compose\n\n`%s`\n\n", d.ComposeFile)
	if len(d.Services) > 0 {
		b.WriteString("## 服务映射\n\n| compose 服务 | 逻辑名 | 容器内端口 |\n|---|---|---|\n")
		for _, s := range d.Services {
			fmt.Fprintf(&b, "| `%s` | `%s` | %d |\n", s.Service, s.As, s.Port)
		}
		b.WriteString("\n")
	}
	if d.TestCmd != "" {
		fmt.Fprintf(&b, "## 仓库自带测试\n\n在 `%s` 里执行：\n\n```\n%s\n```\n\n", d.TestRunIn, d.TestCmd)
	}
	b.WriteString("## 怎么跑\n\n```bash\n")
	fmt.Fprintf(&b, "docker compose -p %s -f %s -f compose.envgear.yml up -d --build\n",
		projectName(st.Task.ID), filepath.Base(d.ComposeFile))
	b.WriteString("```\n\n")
	b.WriteString("## 验证结论\n\n")
	if st.Acceptance != nil {
		fmt.Fprintf(&b, "- L1 冒烟：**%s**（%s）\n", st.Acceptance.State, oneLine(st.Acceptance.Reason, 300))
	}
	b.WriteString("- 部署模式：official（官方资产，跳过 worker）\n")
	return writeText(filepath.Join(dir, "README.md"), b.String())
}

type ExportPhase struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
	logger   *slog.Logger
}

// Name 返回阶段名。
func (p *ExportPhase) Name() string { return "export" }

// Run 生成导出产物。
func (p *ExportPhase) Run(ctx context.Context, st *RunState) error {
	if st.Plan == nil {
		return fmt.Errorf("没有计划，无法导出")
	}
	if st.Graph == nil || !st.Graph.AllPassed() {
		return fmt.Errorf("环境未建成，不导出（导出物必须先被验证可用）")
	}

	// 官方部署模式：产物就是项目自带的 docker 文件本身。
	//
	// 我们不做任何翻译——翻译只会引入不确定性；把官方文件连同最小 override
	// 一起交付，用户拿到的就是官方认可的做法。
	if st.Plan.Guide.Deploy.IsOfficial() {
		return p.exportOfficial(st)
	}

	entries := st.Recipe.Entries()
	if len(entries) == 0 {
		st.Log.Warn("构建配方为空，跳过导出（没有可翻译的命令）")
		return nil
	}

	dir := filepath.Join(st.OutDir, "export")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建导出目录失败: %w", err)
	}

	res := &ExportResult{Dir: dir}
	g := &st.Plan.Guide
	byContainer := groupByContainer(entries)

	for _, c := range g.Containers {
		var containerMounts []contracts.Mount
		for _, m := range g.Mounts {
			if m.Container == c.Name {
				containerMounts = append(containerMounts, m)
			}
		}
		// 依赖/产物目录：**只用于提示，不再从容器捕获**。
		//
		// 这些目录（node_modules、vendor、编译产物、数据库数据目录）必须在 Dockerfile 里
		// 由 RUN 重新生成。从运行现场整个 CTAN 过来虽然能跑，但那等于交付一份快照，
		// 不是可复现的镜像——用户明确禁止这么做。
		dependencyDirs := detectDerivedDirs(byContainer[c.Name], containerMounts)
		dependencyDirs = append(dependencyDirs, stateDirsFromEntries(byContainer[c.Name])...)
		if referencesVar(byContainer[c.Name], "PGDATA") {
			if v := st.Control.EnvValue(ctx, st.ResolveTarget(c.Name), "PGDATA"); v != "" {
				dependencyDirs = append(dependencyDirs, strings.TrimSuffix(v, "/"))
			}
		}
		dependencyDirs = dedupePaths(dependencyDirs)

		plan := planImage(c, g.Mounts, byContainer[c.Name], nil, peersOf(g, c.Name))
		if plan == nil {
			st.Log.Warn("容器没有可翻译的命令，跳过", "container", c.Name)
			continue
		}
		plan.DependencyDirs = dependencyDirs
		if err := p.writeContainerContext(ctx, st, dir, plan, c, g.Mounts, byContainer[c.Name]); err != nil {
			return err
		}
		res.Plans = append(res.Plans, plan)
		st.Log.Info("已生成 Dockerfile",
			"container", c.Name, "run", len(plan.RunLines),
			"build_kept", plan.BuildKept, "probe_skipped", plan.ProbeSkipped,
			"env", len(plan.EnvLines), "copy", len(plan.CopyLines),
			"cmd", orDash(plan.CmdLine))
	}

	if len(res.Plans) == 0 {
		st.Log.Warn("没有任何容器生成了 Dockerfile，跳过 compose 生成")
		return nil
	}

	composePath, err := writeExportCompose(dir, st.Task.ID, g, res.Plans, containerDeps(st.Graph, res.Plans))
	if err != nil {
		return err
	}
	res.ComposeFile = composePath
	if err := writeExportReadme(dir, st, res); err != nil {
		st.Log.Warn("写导出说明失败", "err", err)
	}

	st.Export = res
	st.Log.Info("导出完成", "dir", dir, "compose", composePath)
	return nil
}

// -----------------------------------------------------------------------------
// 翻译
// -----------------------------------------------------------------------------

func groupByContainer(entries []RecipeEntry) map[string][]RecipeEntry {
	out := map[string][]RecipeEntry{}
	for _, e := range entries {
		out[e.Container] = append(out[e.Container], e)
	}
	for k := range out {
		list := out[k]
		sort.SliceStable(list, func(i, j int) bool { return list[i].Seq < list[j].Seq })
		out[k] = list
	}
	return out
}

// planImage 把某个容器的命令序列翻译成镜像构建计划。
//
// 翻译规则（每一条都是为了「忠实复现」，不是为了好看）：
//
//  1. **一条命令一个 RUN，不合并成 &&**。
//     原始环境里 worker 每条命令都是独立的 `sh -lc`，shell 状态（cd/export/变量）
//     在命令之间**不保留**。把多条命令用 && 串进一个 RUN 会让状态意外延续，
//     反而与当时的真实执行环境不符。
//  2. 独立的 `export NAME=VALUE` 提升为 ENV。
//     这类语句在原始环境里其实只影响它自己（下一条命令是新 shell），
//     但如果 worker 写过它，说明它**意图**让这个变量长期生效；
//     翻译成 ENV 正好表达这个意图，而且不会破坏其他命令。
//  3. phase=verify 的命令直接丢弃：那些是检查，不是环境构建。
//  4. 物料只在「命令里真的引用过它的容器内路径」时才 COPY。
//  5. 最后一条后台启动命令变成 CMD，其余 runtime 命令仍然是 RUN。
func planImage(c contracts.Container, mounts []contracts.Mount, entries []RecipeEntry, derived, peers []string) *imagePlan {
	if len(entries) == 0 {
		return nil
	}

	plan := &imagePlan{
		Container:   c.Name,
		Base:        c.Image,
		Workdir:     c.Workdir,
		DerivedDirs: derived,
	}
	if plan.Workdir == "" {
		plan.Workdir = "/root"
	}

	// 只保留属于这个容器的挂载。
	var mine []contracts.Mount
	for _, m := range mounts {
		if m.Container == c.Name {
			mine = append(mine, m)
		}
	}

	// 找到「后台启动」那条 runtime 命令（最后一条），它将成为 CMD。
	cmdIdx := -1
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Phase != "runtime" {
			continue
		}
		if looksLikeServerStart(entries[i].Command) {
			cmdIdx = i
			break
		}
	}

	copied := map[string]bool{}
	addCopy := func(m contracts.Mount) {
		if copied[m.To] {
			return
		}
		copied[m.To] = true
		plan.CopiedMounts = append(plan.CopiedMounts, m.Name)
		plan.CopyLines = append(plan.CopyLines,
			fmt.Sprintf("COPY materials/%s %s", safeName(m.Name), m.To))
	}

	// 先把「被引用到的物料」全部 COPY 进来。
	//
	// 注意：这一步必须独立于后面的跳过逻辑，按**全部命令**判断。否则会出现
	// 「物料只被 runtime 阶段的命令引用 → 那些命令被跳过 → 物料没 COPY 进镜像」
	// 的情况（实测：CVE 的 ldap_listener.py 就是这样丢的）。
	for _, e := range entries {
		for _, m := range mine {
			// 已经被「运行现场捕获」覆盖的物料不再从宿主机 COPY：
			// 否则后面的 COPY 会把捕获到的真实状态覆盖回原始物料
			// （medusa 那轮 /src 里的 LF 文件被宿主机 CRLF 副本盖掉，容器直接起不来）。
			if coveredByDerived(m.To, plan.DerivedDirs) {
				continue
			}
			if usesMount(e, m) {
				addCopy(m)
			}
		}
	}
	for i, e := range entries {
		// ① 启动命令 → CMD。必须**最先**判定：启动命令通常就在派生目录或
		// runtime 阶段里，先被别的规则跳过就会导致镜像没有 CMD，容器起来就退。
		if i == cmdIdx {
			if looksLikeDaemonizer(e.Command) && isInfraImage(plan.Base) {
				plan.CmdFromImage = true
				plan.LaunchStage = e.Stage
				plan.Notes = append(plan.Notes,
					fmt.Sprintf("启动命令是后台化指令，保留镜像自带 CMD：`%s`", oneLine(e.Command, 120)))
				continue
			}
			plan.CmdLine = cmdFromCommand(e.Command)
			plan.CmdWorkdir = launchWorkdir(e.Command)
			plan.LaunchStage = e.Stage
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("把启动命令翻译为 CMD：`%s`", oneLine(e.Command, 160)))
			continue
		}

		// ② verify 阶段的命令是检查，不是环境构建。
		if e.Phase == "verify" {
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("丢弃 verify 阶段命令：`%s`", oneLine(e.Command, 120)))
			continue
		}

		// ③ runtime 阶段的命令操作的是**已经在跑的服务**（改 pg_hba、psql 查询、
		// 健康探活……），构建期服务根本没起来，重放它们必然失败。
		if e.Phase == "runtime" {
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("丢弃 runtime 阶段命令（服务未运行时无法重放）：`%s`", oneLine(e.Command, 120)))
			continue
		}

		// ④ 独立的 export 语句 → ENV。
		if envLine, ok := asEnvLine(e.Command); ok {
			plan.EnvLines = append(plan.EnvLines, envLine)
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("把独立 export 提升为 ENV：`%s`", oneLine(e.Command, 120)))
			continue
		}

		// ⑥ 命中派生目录的命令一律跳过：那部分状态已从运行现场整份捕获，
		// 重放只会重复劳动或失败。
		if hit := matchDerived(e.Command, plan.DerivedDirs); hit != "" {
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("丢弃「%s」相关命令（状态已从运行现场捕获）：`%s`", hit, oneLine(e.Command, 110)))
			continue
		}

		// ⑦ 按「命令意图」决定去留。
		//
		// 优先用 worker 自己标的 kind —— 执行者才知道一条命令是在搭环境还是只看一眼。
		// 只有老配方（没有 kind）才退回字面启发式；那种情况只能保守收敛。
		switch strings.ToLower(strings.TrimSpace(e.Kind)) {
		case "probe":
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("丢弃 probe 命令（worker 标注为只观测）：`%s`", oneLine(e.Command, 120)))
			plan.ProbeSkipped++
			continue
		case "build":
			plan.BuildKept++
		default:
			// 没有标注 → 启发式兜底。
			if isDiagnosticOnly(e.Command) {
				plan.Notes = append(plan.Notes,
					fmt.Sprintf("丢弃纯观测命令（未标注 kind，按字面判定）：`%s`", oneLine(e.Command, 120)))
				plan.ProbeSkipped++
				continue
			}
		}

		// ⑧ 需要连别的容器的命令（例如 psql 连 db、curl 连 peer）→ 挪到启动时执行。
		if refsPeer(e.Command, peers) {
			plan.InitLines = append(plan.InitLines, e.Command)
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("挪到启动时执行（构建期连不上其他容器）：`%s`", oneLine(e.Command, 110)))
			continue
		}

		// ⑨ 后台长任务改写成前台：docker RUN 天生同步，去掉 `&` 才能真的等它做完。
		cmd := e.Command
		if isBackgrounded(cmd) {
			if fg := foregroundBuild(cmd); fg != "" {
				cmd = fg
				plan.Notes = append(plan.Notes,
					fmt.Sprintf("把后台长任务改写为前台：`%s`", oneLine(cmd, 160)))
			}
		}

		plan.RunLines = append(plan.RunLines, cmd)
	}

	// 声明了却全程没被引用的物料，说明是规划期的冗余声明。
	for _, m := range mine {
		if !copied[m.To] {
			plan.Notes = append(plan.Notes,
				fmt.Sprintf("物料 `%s`（%s）在命令里未被引用，未 COPY 进镜像", m.Name, m.To))
		}
	}

	if c.ReadyCheck != nil && strings.TrimSpace(c.ReadyCheck.Cmd) != "" {
		plan.HealthLine = "HEALTHCHECK --interval=30s --timeout=10s --start-period=20s --retries=3 CMD " +
			shellOrExec(c.ReadyCheck.Cmd)
	}
	return plan
}

// peersOf 返回某个容器之外的其它容器名（@control 不算）。
func peersOf(g *contracts.Guide, self string) []string {
	var out []string
	for _, c := range g.Containers {
		if c.Name == self || c.Name == exec.ControlTarget {
			continue
		}
		out = append(out, c.Name)
	}
	sort.Strings(out)
	return out
}

// refsPeer 判断命令是否引用了同网络里的其他容器。
//
// 判据很窄：出现 `<peer>:`（host:port）或 `<peer>/`（URL 路径）这种用法。
// 之所以要单独识别，是因为这类命令**在 docker build 阶段一定失败**：
// build 不接入 compose 网络，`db` 这个名字根本解析不了。
func refsPeer(cmd string, peers []string) bool {
	if len(peers) == 0 {
		return false
	}
	joined := joinContinuations(cmd)
	for _, p := range peers {
		if strings.Contains(joined, p+":") || strings.Contains(joined, p+"/") {
			return true
		}
	}
	return false
}

// usesMount 判断命令是否引用了某个挂载点。
func usesMount(e RecipeEntry, m contracts.Mount) bool {
	if m.To == "" {
		return false
	}
	for _, u := range e.UsesMounts {
		if u == m.To {
			return true
		}
	}
	return strings.Contains(e.Command, m.To)
}

// asEnvLine 判断一条命令是否就是「独立的 export 语句」。
//
// 只接受单一语句：`export A=1` 或 `export A=1 B=2`。
// 含 &&、;、| 的命令说明它还干了别的事，必须整条保留为 RUN。
func asEnvLine(cmd string) (string, bool) {
	s := strings.TrimSpace(cmd)
	if strings.ContainsAny(s, ";&|\n") {
		return "", false
	}
	if !strings.HasPrefix(s, "export ") {
		return "", false
	}
	body := strings.TrimSpace(strings.TrimPrefix(s, "export "))
	if body == "" {
		return "", false
	}
	// 每个 token 必须是 NAME=VALUE。
	for _, tok := range strings.Fields(body) {
		eq := strings.IndexByte(tok, '=')
		if eq <= 0 {
			return "", false
		}
		name := tok[:eq]
		for i, r := range name {
			ok := r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') ||
				(i > 0 && r >= '0' && r <= '9')
			if !ok {
				return "", false
			}
		}
	}
	return "ENV " + body, true
}

// looksLikeServerStart 判断一条 runtime 命令是不是「起一个常驻服务」。
//
// 只用**强特征**：nohup / setsid / 尾部 &。
// 之前还用了 `server`、`serve` 之类的关键词，结果 `tail server.log` 被误判成启动命令，
// CMD 直接变成「打印日志」——启发式必须只用不会误伤的特征。
func looksLikeServerStart(cmd string) bool {
	s := strings.ToLower(strings.TrimSpace(cmd))
	if strings.Contains(s, "nohup") || strings.Contains(s, "setsid") {
		return true
	}
	return strings.HasSuffix(s, "&")
}

// shellSeparators 是 CMD 提取时用来切段的 shell 分隔符。
var shellSeparators = []string{"&&", "||", ";", "\n"}

// cmdFromCommand 把「后台启动命令」翻译成 Dockerfile 的 CMD。
//
// 目标：让容器的主进程就是服务本身，且**绝不能带后台化**——
// CMD 里若留着 `&`，shell 会立刻退出，容器跟着退出。
//
// 例如：
//
//	cd /src/public && setsid nohup php -S 0.0.0.0:8000 -t /src/public router.php > log 2>&1 &
//
// → 按分隔符切段，取最后一段含启动器的；剥掉 setsid/nohup 与重定向；
// → CMD ["php","-S","0.0.0.0:8000","-t","/src/public","router.php"]
func cmdFromCommand(cmd string) string {
	seg := pickLaunchSegment(cmd)
	if seg == "" {
		seg = joinContinuations(cmd)
	}

	// 去掉后台符号与尾部重定向，让容器主进程就是服务本身。
	for strings.HasSuffix(strings.TrimSpace(seg), "&") {
		seg = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(seg), "&"))
	}
	seg = stripTrailingRedirects(seg)
	if seg == "" {
		return `CMD ["sh","-lc","true"]`
	}

	// 必须用**引号感知**的分词：`bash -c 'node /tmp/run-start.js'` 里的脚本
	// 是一个整体参数，用 strings.Fields 会把它拆碎，最终 CMD 变成一个
	// 语法坏掉的数组（实测就是这样把导出容器启动搞挂的）。
	fields := splitWords(seg)
	for len(fields) > 0 && isLauncherPrefix(fields[0]) {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return `CMD ["sh","-lc","true"]`
	}
	seg = strings.Join(fields, " ")

	// 只要命令里有任何需要 shell 解释的东西，就必须用 sh -lc，不能转 exec 数组。
	//
	// exec 形式不经过 shell：`postgres -D "$PGDATA"` 里的 $PGDATA 会原样传进去，
	// 变成字面上的 "/$PGDATA"（medusa 那轮 db 容器就是这么起不来的）。
	if needsShell(seg) {
		// 启动命令里如果本身就是「后台起服务」，那么 shell 会立刻退出、
		// 容器跟着退出（medusa 的导出容器起来 1 秒就 Exited(0)）。
		// 补一句 exec sleep infinity 让 1 号进程常驻；服务是否真的活着，
		// 由 HEALTHCHECK / 验收探针判定，而不是靠容器状态。
		if hasBackgroundMarker(seg) {
			seg = seg + "; exec sleep infinity"
		}
		return fmt.Sprintf("CMD [\"sh\",\"-lc\",\"%s\"]", escapeJSON(seg))
	}
	quoted := make([]string, 0, len(fields))
	for _, p := range fields {
		quoted = append(quoted, `"`+escapeJSON(unquoteToken(p))+`"`)
	}
	return "CMD [" + strings.Join(quoted, ",") + "]"
}

// reBackground 匹配单独的后台符号 `&`（排除 &&）。
var reBackground = regexp.MustCompile(`(^|[^&])&([^&]|$)`)

// hasBackgroundMarker 判断命令里是否有「后台运行」的写法。
func hasBackgroundMarker(cmd string) bool {
	return reBackground.MatchString(cmd)
}

// reDaemonizer 匹配「把服务丢到后台然后自己退出」的启动方式。
var reDaemonizer = regexp.MustCompile(`(?i)(--daemonize|pg_ctlcluster|pg_ctl\s+start|service\s+\S+\s+start|systemctl\s+start|apachectl\s+start|mysqld_safe)`)

// looksLikeDaemonizer 判断启动命令是否只是「把服务丢到后台」。
//
// 这类命令不能当容器主进程：它启动完就退出，容器跟着退出（redis/postgres 都踩过）。
// 正确的做法是不覆盖 CMD，让基础镜像用自己的入口脚本。
func looksLikeDaemonizer(cmd string) bool {
	joined := joinContinuations(cmd)
	if reDaemonizer.MatchString(joined) {
		return true
	}
	// `nohup X &` / `setsid X &` 这种只有在**服务本身是基础镜像的默认入口**时才该保留镜像 CMD；
	// 这里只看「后台符号 + 已知服务名」的组合，避免误伤普通应用。
	if hasBackgroundMarker(joined) && reInfraService.MatchString(joined) {
		return true
	}
	return false
}

// reInfraImage 匹配「自带正确启动命令」的基础设施镜像。
var reInfraImage = regexp.MustCompile(`(?i)(redis|postgres|mysql|mariadb|mongo|memcached|rabbitmq|kafka|elasticsearch|zookeeper)`)

// isInfraImage 判断基础镜像是不是数据库/缓存这类基础设施镜像。
//
// 只有这类镜像才「保留自己的 CMD」：它们的入口脚本是服务本体。
// 应用镜像（node/python/自定义）不能这么做——它的 CMD 往往只是个 REPL，
// 容器会立刻退出（实测：把 nginx 的启动命令当后台化指令处理，web 容器起来就 Exited(0)）。
func isInfraImage(base string) bool {
	return reInfraImage.MatchString(base)
}

// reInfraService 匹配基础镜像自带的常驻服务（数据库/缓存/消息队列）。
var reInfraService = regexp.MustCompile(`(?i)\b(redis-server|redis-stack-server|postgres|mysqld|mariadbd|mongod|memcached)\b`)

// needsShell 判断一条命令是否必须交给 shell 解释。
//
// exec 形式（CMD ["prog","arg"]）不经过 shell，所以任何变量展开、通配、
// 重定向、管道、命令替换都会失效。宁可退回 sh -lc，也不要让容器悄悄跑错。
func needsShell(cmd string) bool {
	return strings.ContainsAny(cmd, "$`|;&<>()*~") ||
		strings.Contains(cmd, "&&") ||
		strings.Contains(cmd, "'") ||
		strings.Contains(cmd, `"`)
}

// reCdPath 匹配 `cd <dir>` 里的目录。
var reCdPath = regexp.MustCompile("(?:^|[\\s;&|])cd\\s+([^\\s;&|]+)")

// launchWorkdir 从启动命令里抽取工作目录（最后一个 cd 的目标）。
//
// 服务常常必须在「它自己的目录」里启动（node 的 CLI 会在当前目录找配置）。
// 原来的实现只写了容器默认 WORKDIR，结果导出的容器起来就退。
func launchWorkdir(cmd string) string {
	joined := joinContinuations(cmd)
	all := reCdPath.FindAllStringSubmatch(joined, -1)
	for i := len(all) - 1; i >= 0; i-- {
		p := strings.TrimSpace(all[i][1])
		if strings.HasPrefix(p, "/") && !strings.Contains(p, "$") {
			return p
		}
	}
	return ""
}

// unquoteToken 去掉单词两端的引号（shell 里 'x' 与 x 等价）。
func unquoteToken(t string) string {
	if len(t) >= 2 {
		if (t[0] == '\'' && t[len(t)-1] == '\'') || (t[0] == '"' && t[len(t)-1] == '"') {
			return t[1 : len(t)-1]
		}
	}
	return t
}

// pickLaunchSegment 在复合命令里找出真正启动服务的那一段。
//
// 先做两件事再切段：
//  1. 把行尾反斜杠的续行接起来——否则一个逻辑命令会被换行切成两半，
//     实测出现过「启动命令」被切成只剩 `> /work/x.out 2>&1` 的惨状；
//  2. 优先选**含 setsid/nohup** 的段，其次才退化为「以 & 结尾」的段。
//     只看 & 结尾会把纯重定向行误当成启动命令。
func pickLaunchSegment(cmd string) string {
	joined := joinContinuations(cmd)
	segs := splitShellSegments(joined)

	for i := len(segs) - 1; i >= 0; i-- {
		s := strings.TrimSpace(segs[i])
		low := strings.ToLower(s)
		if strings.Contains(low, "nohup") || strings.Contains(low, "setsid") {
			return s
		}
	}
	for i := len(segs) - 1; i >= 0; i-- {
		s := strings.TrimSpace(segs[i])
		if strings.HasSuffix(s, "&") && !strings.HasPrefix(s, ">") {
			return s
		}
	}
	return ""
}

// joinContinuations 把「反斜杠 + 换行」的续行接到同一行。
func joinContinuations(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	for strings.Contains(s, "\\\n") {
		s = strings.ReplaceAll(s, "\\\n", " ")
	}
	return s
}

// stripTrailingRedirects 去掉命令尾部的重定向（> f / 2>&1 / < f / >> f）。
//
// 必须从**尾部**剥，而不是找到第一个 `>` 就截断：
// 命令中间的重定向（例如 `: > /work/out` 或 `2>&1 | tee`）不是尾部，
// 截断会把真正的启动命令一起吃掉。
func stripTrailingRedirects(s string) string {
	s = strings.TrimSpace(s)
	for {
		loc := reTrailingRedirect.FindStringIndex(s)
		if loc == nil || loc[1] != len(s) {
			return strings.TrimSpace(s)
		}
		s = strings.TrimSpace(s[:loc[0]])
	}
}

var reTrailingRedirect = regexp.MustCompile(`(?:\s*\d*(?:>>?|<)\s*\S+)+$`)

// splitShellSegments 按 shell 分隔符粗切（不处理引号内的分隔符，够用）。
func splitShellSegments(cmd string) []string {
	segs := []string{cmd}
	for _, sep := range shellSeparators {
		var next []string
		for _, s := range segs {
			next = append(next, strings.Split(s, sep)...)
		}
		segs = next
	}
	return segs
}

// isLauncherPrefix 判断某个词是不是「启动包装器」，应当剥掉。
func isLauncherPrefix(w string) bool {
	switch w {
	case "setsid", "nohup", "exec", "sudo":
		return true
	}
	return false
}

// indexUnquotedRedirect 找到第一个未被引号包裹的重定向符号位置。
func indexUnquotedRedirect(s string) int {
	inS, inD := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inD {
				inS = !inS
			}
		case '"':
			if !inS {
				inD = !inD
			}
		case '>':
			if !inS && !inD {
				return i
			}
		}
	}
	return -1
}

// shellOrExec 把一条检查命令转成 HEALTHCHECK 的形式。
func shellOrExec(cmd string) string {
	return fmt.Sprintf(`["sh","-lc","%s"]`, escapeJSON(cmd))
}

func escapeJSON(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// dockerfileContinuation 把多行命令转成 Dockerfile 能吃的形式。
//
// 这里有两条硬约束：
//
//  1. Dockerfile 的 `RUN` 只能靠反斜杠续行，真换行会被当成指令结束；
//  2. 但反斜杠续行会把所有行**拼成一行**交给 shell，原先的换行分隔符就丢了。
//     例如 `set +e` 换行 `run() {...}` 拼起来会变成 `set +e run() {...}`，
//     dash 直接报 `Syntax error: "(" unexpected`。
//
// 所以：在需要的地方补一个 `;` 分隔符，再用反斜杠续行。
// 以 `&`、`|`、`&&`、`||`、`;`、`{`、`then`、`do` 结尾的行本来就有分隔语义，不补。
func dockerfileContinuation(cmd string) string {
	cmd = strings.ReplaceAll(cmd, "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(cmd, "\n"), "\n")
	if len(lines) == 1 {
		return lines[0]
	}
	for i := 0; i < len(lines)-1; i++ {
		if needsShellSeparator(lines[i]) {
			lines[i] = strings.TrimRight(lines[i], " \t") + ";"
		}
	}
	return strings.Join(lines, " \\\n    ")
}

// needsShellSeparator 判断这一行末尾是否需要补 `;` 才能与下一行安全拼接。
func needsShellSeparator(line string) bool {
	t := strings.TrimRight(line, " \t")
	if t == "" {
		return false
	}
	switch t[len(t)-1] {
	case '&', '|', ';', '\\', '{':
		return false
	}
	fields := strings.Fields(t)
	if len(fields) > 0 {
		switch fields[len(fields)-1] {
		case "then", "do", "else", "in", "elif":
			return false
		}
	}
	return true
}

// reCdSegment 匹配 `cd <path>`（段首）。
var reCdSegment = regexp.MustCompile(`(?m)(?:^|[\n;]|&&|\|\|)\s*cd\s+([^\s;&|]+)`)

// reRedirectTarget 匹配重定向目标文件。
var reRedirectTarget = regexp.MustCompile(`(?:^|\s)\d*>>?\s*([^\s;&|]+)`)

// impliedDirs 从命令里反推「必须存在」的目录。
//
// 只取两类高置信信号：`cd <dir>` 与重定向目标所在目录。
// 跳过根目录、设备文件与变量展开（含 $ 的路径无法静态确定）。
func impliedDirs(runLines []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" || strings.HasPrefix(p, "$") || strings.Contains(p, "$") {
			return
		}
		if !strings.HasPrefix(p, "/") {
			return // 相对路径的基准不确定，不猜
		}
		if strings.HasPrefix(p, "/dev/") || strings.HasPrefix(p, "/proc/") ||
			strings.HasPrefix(p, "/sys/") {
			return
		}
		p = strings.TrimSuffix(p, "/")
		if p == "" || p == "/" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}

	for _, cmd := range runLines {
		joined := joinContinuations(cmd)
		for _, m := range reCdSegment.FindAllStringSubmatch(joined, -1) {
			add(m[1])
		}
		for _, m := range reRedirectTarget.FindAllStringSubmatch(joined, -1) {
			add(path.Dir(m[1]))
		}
	}
	sort.Strings(out)
	return out
}

// renderRun 把一条命令渲染成 Dockerfile 的 RUN 指令。
//
// 两种形式，各有明确用途：
//
//   - 单行命令 → `RUN <cmd>`，可读，语义与原始执行一致；
//   - 多行命令或含 heredoc（`<<EOF`）的命令 → `RUN ["sh","-lc","<脚本>"]`。
//
// 为什么多行必须走 JSON exec 形式：Dockerfile 只能靠反斜杠续行，而续行会把
// 所有行拼成一行交给 shell，heredoc 与「换行分隔」的语义都会丢
// （实测踩过两次：`set +e` 换行 `run() {...}` 直接语法错误；`cat <<'EOF'` 被
// BuildKit 判成 unterminated heredoc）。JSON 字符串里用 \n 保留真实换行，
// 整段脚本原样交给 sh -lc——这正是原环境里的执行方式，1:1 对应。
// renderRun 把一条命令渲染成 RUN 行。
//
// tolerant 为 true 时无论命令怎么失败都不中断构建——用于「逐条剔除太贵」时
// 先把镜像做出来的兜底路径。注意 tolerat 必须真的落到两条分支上：
// 曾经只在简单命令分支加了 || true，多行/heredoc 走的是 exec 形式而被漏掉，
// 结果容错重建照样失败（medusa 那轮踩过）。
func renderRun(cmd string, tolerant bool) string {
	script := strings.ReplaceAll(cmd, "\r\n", "\n")
	if !strings.Contains(script, "\n") && !strings.Contains(script, "<<") {
		if tolerant {
			return "RUN ( " + script + " ) || true"
		}
		return "RUN " + script
	}
	if tolerant {
		// exec 形式（sh -lc 脚本）没有 || true 可用，改成在脚本末尾补 exit 0。
		script += "\nexit 0"
	}
	raw, err := json.Marshal([]string{"sh", "-lc", script})
	if err != nil {
		return "RUN " + strings.ReplaceAll(script, "\n", " ")
	}
	return "RUN " + string(raw)
}

// init.sh 的固定位置：构建上下文里的文件名与镜像内的路径。
const (
	initScriptName = "init.sh"
	initScriptPath = "/opt/envgear-init.sh"
)

// wrapCmdWithInit 把 CMD 包一层：先跑 init 脚本，再把原命令 exec 成 1 号进程。
//
// 用 `;` 而不是 `&&`：init 失败不应该连累服务启动（它多半只是补一些
// 幂等的初始化），失败信息会留在容器日志里。
func wrapCmdWithInit(cmdLine, script string) string {
	const prefix = "CMD "
	if !strings.HasPrefix(cmdLine, prefix) {
		// 没有 CMD（例如纯一次性容器）：直接以 init 脚本作为命令。
		raw, _ := json.Marshal([]string{"sh", "-lc", script})
		return "CMD " + string(raw)
	}
	var args []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(cmdLine, prefix)), &args); err != nil || len(args) == 0 {
		return cmdLine
	}
	wrapped := append([]string{"sh", "-lc", script + `; exec "$@"`, "--"}, args...)
	raw, err := json.Marshal(wrapped)
	if err != nil {
		return cmdLine
	}
	return "CMD " + string(raw)
}

// mergeDeps 合并显式依赖与从 DAG 推导出的依赖（去重、排序）。
func mergeDeps(explicit, derived []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range [][]string{explicit, derived} {
		for _, d := range list {
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// readOnlyBinaries 是「只读观测」类命令的白名单。
//
// 为什么需要它：worker 在探索阶段会跑大量诊断命令（ls/cat/grep/ss/curl…），
// 这些命令在**当时的容器**里能成功，但在构建镜像时要么没意义、要么因为依赖
// 的文件还不存在而失败（实测：medusa 的 app 容器有 143 条命令，绝大多数是诊断，
// 导出验证的修复循环一轮轮剔除它们，效率极低）。
//
// 白名单是保守的：只收明确不改环境状态的命令；含写重定向的一律不算诊断。
var readOnlyBinaries = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "grep": true, "egrep": true,
	"fgrep": true, "echo": true, "printf": true, "which": true, "whereis": true,
	"type": true, "test": true, "[": true, "[[:": true, "wc": true, "sort": true,
	"uniq": true, "cut": true, "tr": true, "file": true, "stat": true, "readlink": true, "sed": true,
	"realpath": true, "md5sum": true, "sha256sum": true, "ss": true, "netstat": true,
	"ps": true, "id": true, "whoami": true, "uname": true, "hostname": true,
	"df": true, "du": true, "free": true, "uptime": true, "date": true, "env": true,
	"printenv": true, "pwd": true, "curl": true, "wget": true, "dig": true,
	"nslookup": true, "getent": true, "pg_isready": true, "sleep": true, "true": true,
	":": true, "rpm": true, "dpkg": true, "apt-cache": true, "node": true,
	"java": true, "php": true, "python": true, "python3": true, "go": true,
}

// isDiagnosticOnly 判断一条命令是不是「纯观测」，可以从镜像构建里剔除。
//
// 判定规则（保守，宁可保留也不误删）：
//  1. 含写重定向（`> 文件` / `>> 文件`，但排除 `2>&1`、`> /dev/null`）→ 不是诊断；
//  2. 含破坏性/构建性关键词（rm/cp/mv/mkdir/tar/git/make/apt-get/pip install…）→ 不是诊断；
//  3. 按 ; && || 换行 切成多段，每段首个词都必须在只读白名单里，任一不满足 → 不是诊断。
//
// 换句话说：只有「整条命令从头到尾都只是在看」才判定为诊断。
func isDiagnosticOnly(cmd string) bool {
	return segmentTreeIsReadOnly(joinContinuations(cmd), 0)
}

// segmentTreeIsReadOnly 递归判定一段 shell 脚本是否只读。
//
// 需要递归是因为 worker 常写 `sh -c "..."` 包一层；只看外层会把 sh 当成
// 未知命令而保守保留，白白增加导出后的构建失败概率。
func segmentTreeIsReadOnly(script string, depth int) bool {
	if depth > 3 {
		return false // 太深的嵌套不猜，保守保留
	}

	// 规则 1：写重定向。`2>&1`、`> /dev/null` 不算写。
	for _, m := range reWriteRedirect.FindAllStringSubmatch(script, -1) {
		target := strings.TrimSpace(m[1])
		if target == "" || strings.HasPrefix(target, "&") || target == "/dev/null" {
			continue
		}
		return false
	}

	// 规则 2：逐段检查首个「真正的命令词」。
	for _, seg := range splitShellSegments(script) {
		fields := splitWords(seg)
		i := 0
		harmless := false
		for i < len(fields) {
			tok := fields[i]
			if isEnvAssign(tok) {
				i++
				continue
			}
			bin := filepath.Base(tok)
			switch bin {
			case "sudo", "time", "exec", "command", "nohup", "setsid", "env", "stdbuf":
				i++
				continue
			case "timeout":
				i++
				if i < len(fields) && looksLikeDuration(fields[i]) {
					i++
				}
				continue
			// `cd`/`export`/`set` 只是改当前 shell 状态，对镜像没有副作用。
			case "cd", "pushd", "popd", "export", "set", "unset", "source", ".":
				harmless = true
				i = len(fields)
				continue
			case "sh", "bash", "ash", "dash":
				// `sh -c "脚本"`：取脚本再判一次。
				if idx := indexOfDashC(fields[i:]); idx >= 0 && i+idx+1 < len(fields) {
					if !segmentTreeIsReadOnly(fields[i+idx+1], depth+1) {
						return false
					}
					harmless = true
				} else {
					return false
				}
				i = len(fields)
				continue
			}
			break
		}
		if harmless || i >= len(fields) {
			continue
		}

		bin := filepath.Base(fields[i])
		rest := strings.Join(fields[i+1:], " ")

		switch bin {
		case "sed":
			if strings.Contains(rest, "-i") {
				return false
			}
		case "curl", "wget":
			// `-o /dev/null` 是探活标准写法，不算写；写真实文件才算。
			r := strings.ReplaceAll(rest, "-o /dev/null", "")
			r = strings.ReplaceAll(r, "-o=/dev/null", "")
			if strings.Contains(r, " -o") || strings.Contains(r, " -O") ||
				strings.Contains(r, "--output") {
				return false
			}
		case "tee":
			return false
		}
		if !readOnlyBinaries[bin] {
			return false
		}
	}
	return true
}

// splitWords 按 shell 规则粗略分词：引号内的内容保持为一个词（引号被剥掉）。
//
// 用 strings.Fields 会把 `sh -c "a && b"` 的脚本拆散，导致我们根本没法判断
// 脚本内部是不是只读——medusa 的导出验证就是卡在这种包装命令上。
func splitWords(s string) []string {
	var out []string
	var cur strings.Builder
	inS, inD := false, false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '\'' && !inD:
			inS = !inS
		case ch == '"' && !inS:
			inD = !inD
		case (ch == ' ' || ch == '\t' || ch == '\n') && !inS && !inD:
			flush()
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return out
}

// isEnvAssign 判断 token 是否是 `VAR=value` 形式的赋值前缀。
func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i, r := range tok[:eq] {
		ok := r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') ||
			(i > 0 && r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// looksLikeDuration 判断 token 是否是 `timeout` 的时长参数（10 / 10s / 1m）。
func looksLikeDuration(tok string) bool {
	t := strings.TrimSuffix(strings.TrimSuffix(tok, "s"), "m")
	if t == "" {
		return false
	}
	for _, r := range t {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// indexOfDashC 在参数里找 `-c` 的位置。
func indexOfDashC(fields []string) int {
	for i, f := range fields {
		if f == "-c" {
			return i
		}
	}
	return -1
}

// isBackgrounded 判断命令是否把长任务丢到后台（nohup/setsid/尾部 &）。
func isBackgrounded(cmd string) bool {
	low := strings.ToLower(joinContinuations(cmd))
	if strings.Contains(low, "nohup") || strings.Contains(low, "setsid") {
		return true
	}
	return strings.HasSuffix(strings.TrimSpace(low), "&")
}

// foregroundBuild 把「后台运行 + 稍后轮询」的构建命令改写成前台命令。
//
// worker 跑长任务（yarn install、编译）时常写成：
//
//	cd /work && nohup node yarn.js install > yarn.log 2>&1 &   # 然后 sleep 再看日志
//
// 这类命令在 Dockerfile 里**必须改成前台**：docker RUN 天生同步，去掉 `&`
// 才能真的等到它做完；否则 RUN 立刻返回，后续步骤在依赖还没装好时就执行了。
// 这正是 medusa 导出反复失败的核心原因。
func foregroundBuild(cmd string) string {
	s := joinContinuations(cmd)
	s = strings.ReplaceAll(s, "nohup ", "")
	s = strings.ReplaceAll(s, "setsid ", "")
	for {
		t := strings.TrimSpace(s)
		if strings.HasSuffix(t, "&") && !strings.HasSuffix(t, "&&") {
			s = strings.TrimSpace(strings.TrimSuffix(t, "&"))
			continue
		}
		if n := stripTrailingRedirects(t); n != t {
			s = n
			continue
		}
		return t
	}
}

// reWriteRedirect 匹配写重定向的目标。
var reWriteRedirect = regexp.MustCompile("\\d*>>?\\s*([^\\s;&|]+)")

// -----------------------------------------------------------------------------
// 派生目录捕获
//
// 有些环境是在容器里「探索着」建起来的：worker 把挂载的源码复制到别的目录
// （例如 tar 到 /work/medusa）再在那里装依赖、编译。这类目录**不在挂载里**，
// 导出时不会被捕获，而重放构建命令又依赖大量未被记录下来的中间状态
// （实测 medusa 就卡在这里：12 轮修复仍未收敛）。
//
// 所以导出时做两件事：
//  1. 从**仍在运行的容器**里把这些「派生目录」整份 docker cp 出来；
//  2. 把它们 COPY 进镜像，并**跳过**所有引用这些目录的命令（状态已捕获，
//     重放只会重复劳动或失败）。
//
// 导出的仍是自包含的 Dockerfile（不依赖快照镜像），只是把「不可重放的部分」
// 从「重放」换成了「捕获」。
// -----------------------------------------------------------------------------

// reTarExtractTarget 匹配 tar 的解包目标 `-C <dir>`。
var reTarExtractTarget = regexp.MustCompile("(?:^|\\s)-C\\s+([^\\s;&|]+)")

// reCopyTarget 匹配 `cp -a/-r <src> <dst>` 的目标。
var reCopyTarget = regexp.MustCompile("(?:^|\\s)cp\\s+(?:-[a-zA-Z]+\\s+)*[^\\s;&|]+\\s+([^\\s;&|]+)")

// detectDerivedDirs 找出「从挂载目录派生出来、且位于挂载之外」的目录根。
//
// 只认两类高置信信号：tar 的解包目标 `-C <dir>` 与 cp 的目标 `<dst>`。
// 落点在挂载目录之内的一律忽略（那本来就会被捕获）。
func detectDerivedDirs(entries []RecipeEntry, mounts []contracts.Mount) []string {
	insideMount := func(p string) bool {
		for _, m := range mounts {
			if m.To == "" {
				continue
			}
			if p == m.To || strings.HasPrefix(p, strings.TrimSuffix(m.To, "/")+"/") {
				return true
			}
		}
		return false
	}

	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(strings.TrimSuffix(p, "/"))
		if p == "" || !strings.HasPrefix(p, "/") || strings.Contains(p, "$") {
			return
		}
		if insideMount(p) || seen[p] {
			return
		}
		// 系统目录与临时目录不整份捕获（太大且不该被固化进产物）。
		for _, pfx := range []string{"/tmp/", "/var/", "/usr/", "/etc/", "/bin/", "/sbin/",
			"/lib/", "/proc/", "/sys/", "/dev/", "/run/"} {
			if strings.HasPrefix(p, pfx) {
				return
			}
		}
		switch p {
		case "/", "/tmp", "/var", "/usr", "/etc", "/bin", "/lib", "/opt", "/root", "/work", "/home", "/srv":
			return // 太宽泛的根目录不整份捕获
		}
		seen[p] = true
		out = append(out, p)
	}

	for _, e := range entries {
		joined := joinContinuations(e.Command)
		for _, m := range reTarExtractTarget.FindAllStringSubmatch(joined, -1) {
			add(m[1])
		}
		for _, m := range reCopyTarget.FindAllStringSubmatch(joined, -1) {
			add(m[1])
		}
	}
	sort.Strings(out)

	var roots []string
	for _, d := range out {
		covered := false
		for _, r := range roots {
			if strings.HasPrefix(d, r+"/") {
				covered = true
				break
			}
		}
		if !covered {
			roots = append(roots, d)
		}
	}
	return roots
}

// coveredByDerived 判断某个路径是否已被派生捕获覆盖。
func coveredByDerived(p string, derived []string) bool {
	p = strings.TrimSuffix(strings.TrimSpace(p), "/")
	if p == "" {
		return false
	}
	for _, d := range derived {
		if p == d || strings.HasPrefix(p, strings.TrimSuffix(d, "/")+"/") {
			return true
		}
	}
	return false
}

// matchDerived 判断命令是否引用了某个派生目录，返回命中的那个根。
func matchDerived(cmd string, derived []string) string {
	joined := joinContinuations(cmd)
	for _, d := range derived {
		if strings.Contains(joined, d) {
			return d
		}
	}
	return ""
}

// referencesVar 判断命令里是否引用了某个环境变量。
func referencesVar(entries []RecipeEntry, name string) bool {
	needle := "$" + name
	for _, e := range entries {
		if strings.Contains(e.Command, needle) {
			return true
		}
	}
	return false
}

// reDataDir 匹配常见的「数据目录」写法。
var reDataDir = regexp.MustCompile(`(?:\s-D\s+|\s--datadir[= ]|\s-dataDir\s+)(/[^\s;&|"']+)`)

// rePgDataEnv 匹配 PGDATA=/path 形式。
var rePgDataEnv = regexp.MustCompile(`PGDATA=(/[^\s;&|"']+)`)

// stateDirsFromEntries 从命令里找出「服务状态所在的目录」。
//
// 只认启动类命令里显式写出的数据目录（postgres -D、mysql --datadir、PGDATA=）。
// 这些目录在原始环境里是 worker 初始化出来的，导出时必须整份捕获，
// 否则镜像里的服务会面对一个空目录直接拒绝启动。
func stateDirsFromEntries(entries []RecipeEntry) []string {
	var out []string
	for _, e := range entries {
		if e.Phase != "runtime" && e.Phase != "build" {
			continue
		}
		joined := joinContinuations(e.Command)
		for _, m := range reDataDir.FindAllStringSubmatch(joined, -1) {
			out = append(out, strings.TrimSuffix(m[1], "/"))
		}
		for _, m := range rePgDataEnv.FindAllStringSubmatch(joined, -1) {
			out = append(out, strings.TrimSuffix(m[1], "/"))
		}
	}
	return out
}

// dedupePaths 去重并去掉被父路径覆盖的子路径。
func dedupePaths(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range in {
		if p == "" || p == "/" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	var roots []string
	for _, d := range out {
		covered := false
		for _, r := range roots {
			if strings.HasPrefix(d, r+"/") {
				covered = true
				break
			}
		}
		if !covered {
			roots = append(roots, d)
		}
	}
	return roots
}

// derivedCopyName 是派生目录在构建上下文里的物化名字。
func derivedCopyName(p string) string {
	return "derived-" + safeName(strings.TrimPrefix(p, "/"))
}

// renderInitScript 生成启动时执行的脚本。
//
// 每条命令独立执行、失败不影响后续（`set +e` 的默认行为），
// 这样一条初始化命令失败不会让服务起不来，问题会体现在服务自己的日志里。
func renderInitScript(cmds []string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# 由 EnvGear 生成：这些命令在构建期连不上其他容器，挪到启动时执行。\n")
	for _, cmd := range cmds {
		b.WriteString(cmd)
		if !strings.HasSuffix(strings.TrimSpace(cmd), ";") {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// renderDockerfile 生成 Dockerfile 文本。drop 里的命令行会被剔除（构建复现失败时用）。
func renderDockerfile(p *imagePlan, drop map[string]bool, tolerant bool) string {
	var b strings.Builder

	fmt.Fprintf(&b, "# 由 EnvGear 从构建配方自动生成——容器 %s\n", p.Container)
	b.WriteString("# 生成方式：把 worker 成功执行过的命令按原顺序逐条重放。\n")
	b.WriteString("# 注意：原环境中每条命令都在独立的 `sh -lc` 里执行，命令之间**不共享**\n")
	b.WriteString("# shell 状态（cd/export/变量）。因此这里也保持「一条命令一个 RUN」，\n")
	b.WriteString("# 不做 && 合并——合并会让状态意外延续，反而不是忠实复现。\n")
	b.WriteString("\n")
	fmt.Fprintf(&b, "FROM %s\n", p.Base)
	b.WriteString("\n")

	if len(p.EnvLines) > 0 {
		b.WriteString("# 环境变量（来自 worker 的独立 export 语句）\n")
		for _, e := range p.EnvLines {
			b.WriteString(e)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	if len(p.DerivedDirs) > 0 {
		b.WriteString("# 派生目录（从运行现场捕获，重放无法再现）\n")
		for _, d := range p.DerivedDirs {
			// 用 ADD + tar 而不是 COPY 目录：node_modules 里大量是符号链接，
			// Windows 宿主机上 docker cp 出来的副本会把链接变成普通文件而失效。
			parent := path.Dir(d)
			if parent != "/" {
				parent += "/"
			}
			fmt.Fprintf(&b, "ADD materials/%s.tar %s\n", derivedCopyName(d), parent)
		}
		b.WriteString("\n")
	}

	if len(p.CopyLines) > 0 {
		b.WriteString("# 物料（只包含命令里真正引用过的）\n")
		for _, c := range p.CopyLines {
			b.WriteString(c)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	// 补建命令里隐含的目录。
	//
	// 为什么需要：配方只记录**成功**的命令，而一条失败的命令可能已经产生了
	// 有用的副作用——实测遇到过 `mkdir -p /work && javac ...` 第一次失败
	// （整条命令未记录），随后单独重跑 javac 成功（被记录），于是 /work 的
	// 创建动作丢了，导出的镜像里 javac 因 `cd /work` 失败而无法复现。
	// 这里从 `cd X` 与重定向目标反推目录，统一补一条 mkdir -p。
	if dirs := impliedDirs(p.RunLines); len(dirs) > 0 {
		b.WriteString("# 补建命令里隐含的目录（原始环境里由已淘汰的命令顺带创建）\n")
		fmt.Fprintf(&b, "RUN mkdir -p %s\n\n", strings.Join(dirs, " "))
	}

	if len(p.RunLines) > 0 {
		b.WriteString("# 构建步骤\n")
	}

	dropped := 0
	for _, cmd := range p.RunLines {
		if drop[cmd] {
			dropped++
			continue
		}
		b.WriteString(renderRun(cmd, tolerant) + "\n")
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "\n# 注意：有 %d 条命令因为无法在构建期复现而被剔除，详见 README.md\n", dropped)
	}

	wd := p.Workdir
	if p.CmdWorkdir != "" {
		wd = p.CmdWorkdir
	}
	// 只有在「确实要换目录」时才写 WORKDIR。
	//
	// 写 `WORKDIR /` 会把基础镜像自带的 WORKDIR 覆盖掉——redis 这类镜像的入口脚本
	// 用相对路径操作数据目录，一旦 cwd 变成 / 就会去 chown 整个文件系统并失败退出
	// （实测：`chown: ./proc/8/ns/... : Operation not permitted`）。
	if wd != "" && wd != "/" {
		fmt.Fprintf(&b, "\nWORKDIR %s\n", wd)
	}
	if p.HealthLine != "" {
		b.WriteString(p.HealthLine)
		b.WriteString("\n")
	}
	if p.CmdFromImage {
		b.WriteString("# 保留基础镜像自带的 CMD（后台化启动命令不能当容器主进程）\n")
	} else if len(p.InitLines) > 0 {
		// 启动前先跑一遍「构建期连不上其他容器」的命令。
		fmt.Fprintf(&b, "COPY %s %s\n", initScriptName, initScriptPath)
		fmt.Fprintf(&b, "%s\n", wrapCmdWithInit(p.CmdLine, initScriptPath))
	} else if p.CmdLine != "" {
		b.WriteString(p.CmdLine)
		b.WriteString("\n")
	}
	return b.String()
}

// -----------------------------------------------------------------------------
// 落盘
// -----------------------------------------------------------------------------

// writeContainerContext 写出一个容器的构建上下文（Dockerfile + materials）。
func (p *ExportPhase) writeContainerContext(ctx context.Context, st *RunState, root string,
	plan *imagePlan, c contracts.Container, mounts []contracts.Mount,
	entries []RecipeEntry) error {

	// 派生目录：从仍在运行的容器里整份抓出来，放进构建上下文。
	// 这是「重放不可行」时的兜底：状态已存在，直接捕获比让它重新演化可靠得多。
	if len(plan.DerivedDirs) > 0 {
		if st.Control == nil {
			return fmt.Errorf("控制面未初始化，无法捕获派生目录")
		}
		for _, d := range plan.DerivedDirs {
			dst := filepath.Join(root, safeName(c.Name), "materials", derivedCopyName(d))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			// 已经捕获过就跳过：大目录的 docker cp 很贵（数 GB / 十几分钟），
			// 迭代导出时重复拷贝纯属浪费。要强制重新捕获就手动删掉该目录。
			if fi, err := os.Stat(dst + ".tar"); err == nil && fi.Size() > 0 {
				st.Log.Info("派生目录已打包，跳过重复捕获", "container", c.Name, "path", d,
					"tar_mb", fi.Size()/(1<<20))
				continue
			}
			st.Log.Info("捕获派生目录", "container", c.Name, "path", d)
			if err := p.captureTree(ctx, st, c.Name, d, dst+".tar"); err != nil {
				// 捕获失败不该让整次导出失败：退回「重放命令 + 有界修复」那条老路，
				// 让导出验证自己去发现能不能用，并把原因记进报告。
				st.Log.Warn("捕获派生目录失败，退回命令重放", "path", d, "err", err)
				_ = os.RemoveAll(dst + ".tar")
				plan.DerivedDirs = withoutDir(plan.DerivedDirs, d)
				continue
			}
		}
	}

	return p.writeContainerFiles(ctx, st, root, plan, c, mounts, entries)
}

// captureTree 把容器里的一个目录打成 tar 落到宿主机。
//
// 为什么不用 docker cp：目标树里有大量符号链接（node_modules/.bin 之类），
// 而 Windows 宿主机的文件系统无法直接承载它们，拷贝后就变成普通文件/断开链接，
// 导出的镜像自然跑不起来。用容器内的 tar 打包、再由 Dockerfile 的 ADD 解包，
// 链接能被完整保留。
func (p *ExportPhase) captureTree(ctx context.Context, st *RunState, container, src, dstTar string) error {
	if st.Runner == nil {
		return fmt.Errorf("没有可用的执行器")
	}
	tmp := dstTar + ".tmp"
	_ = os.RemoveAll(tmp)
	res, err := st.Runner.Run(ctx, exec.Spec{
		Target: st.ResolveTarget(container),
		Cmd:    fmt.Sprintf("tar -cf - -C %s %s", path.Dir(src), path.Base(src)),
		// 给个大超时：几 GB 的打包可能要十几分钟。
		Timeout: 60 * time.Minute,
		OutDir:  tmp,
	})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("容器内打包失败（退出码 %d）: %s", res.ExitCode, oneLine(res.Stderr, 300))
	}
	out := filepath.Join(tmp, "stdout.log")
	if err := os.Rename(out, dstTar); err != nil {
		return err
	}
	_ = os.RemoveAll(tmp)
	if fi, err := os.Stat(dstTar); err == nil {
		st.Log.Info("派生目录已打包", "path", src, "tar_mb", fi.Size()/(1<<20))
	}
	return nil
}

// withoutDir 返回去掉某个元素后的切片。
func withoutDir(list []string, drop string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s != drop {
			out = append(out, s)
		}
	}
	return out
}

// writeContainerFiles 写 Dockerfile 与物料副本。
func (p *ExportPhase) writeContainerFiles(ctx context.Context, st *RunState, root string,
	plan *imagePlan, c contracts.Container, mounts []contracts.Mount,
	entries []RecipeEntry) error {

	dir := filepath.Join(root, safeName(c.Name))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if len(plan.InitLines) > 0 {
		body := renderInitScript(plan.InitLines)
		if err := writeText(filepath.Join(dir, initScriptName), body); err != nil {
			return err
		}
	}
	dockerfile := ""
	if translated, terr := p.translateDockerfile(ctx, st, plan, entries); terr == nil {
		dockerfile = translated
		st.Log.Info("Dockerfile 由模型翻译生成", "container", c.Name)
	} else {
		st.Log.Warn("模型翻译不可用，回退到确定性渲染", "container", c.Name, "err", terr)
		dockerfile = renderDockerfile(plan, nil, false)
	}
	if err := writeText(filepath.Join(dir, "Dockerfile"), dockerfile); err != nil {
		return err
	}

	// 把被 COPY 的物料真的复制进构建上下文，导出物才自包含。
	for _, m := range mounts {
		if m.Container != c.Name {
			continue
		}
		if !containsString(plan.CopiedMounts, m.Name) {
			continue
		}
		if err := copyIntoContext(dir, m); err != nil {
			return fmt.Errorf("复制物料 %s 到构建上下文失败: %w", m.Name, err)
		}
	}
	return nil
}

// copyIntoContext 把物料复制到 <ctx>/materials/<name>。
func copyIntoContext(ctxDir string, m contracts.Mount) error {
	src := m.LocalPath
	if src == "" {
		return nil
	}
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	dst := filepath.Join(ctxDir, "materials", safeName(m.Name))
	if st.IsDir() {
		return copyTree(src, dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// copyTree 递归复制目录到构建上下文。
//
// 两个必须处理的细节：
//   - 跳过 .git / .venv 之类的无关大目录；
//   - **符号链接要解引用**。JS 项目的 node_modules 里大量是软链（workspace 链接、
//     .bin 里的可执行入口），原样跳过会让导出的镜像缺东西。这里按链接目标复制
//     真实内容，并用 visited 集合防止循环链接。
func copyTree(src, dst string) error {
	visited := map[string]bool{}
	var walk func(from, to string, depth int) error
	walk = func(from, to string, depth int) error {
		if depth > 24 {
			return nil
		}
		if abs, err := filepath.Abs(from); err == nil {
			if visited[abs] {
				return nil // 循环链接
			}
			visited[abs] = true
		}

		info, err := os.Stat(from) // Stat 会跟随符号链接
		if err != nil {
			return err
		}
		if !info.IsDir() {
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				return err
			}
			return copyFile(from, to)
		}
		if err := os.MkdirAll(to, 0o755); err != nil {
			return err
		}
		entries, err := os.ReadDir(from)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if skipContextEntry(name) {
				continue
			}
			if err := walk(filepath.Join(from, name), filepath.Join(to, name), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(src, dst, 0)
}

// skipContextEntry 判断构建上下文里应当跳过的条目。
func skipContextEntry(name string) bool {
	switch name {
	case ".git", ".svn", ".hg", ".venv", "__pycache__", ".mypy_cache", ".pytest_cache":
		return true
	}
	return false
}

// exportBuild 是 compose 的 build 段。
//
// 注意 compose 的 schema：`build` 必须是**映射**（context/dockerfile），
// 不能写成 `build: ./app` 再另起一个平级的 `dockerfile:`——那样会被 schema 校验拒绝。
type exportBuild struct {
	Context    string `yaml:"context"`
	Dockerfile string `yaml:"dockerfile,omitempty"`
}

// exportService 是导出 compose 里的一个服务（用 build 而不是 image）。
type exportService struct {
	Build         exportBuild       `yaml:"build"`
	ContainerName string            `yaml:"container_name"`
	WorkingDir    string            `yaml:"working_dir,omitempty"`
	Environment   map[string]string `yaml:"environment,omitempty"`
	Ports         []string          `yaml:"ports,omitempty"`
	Networks      []string          `yaml:"networks,omitempty"`
	// DependsOn 用长格式：只有这样才能表达「等到健康再启动」。
	// 列表形式只保证先启动，对 postgres 这种需要初始化完才能连的服务是不够的。
	DependsOn map[string]exportDepend `yaml:"depends_on,omitempty"`
}

// exportDepend 是 compose 的依赖条件。
type exportDepend struct {
	Condition string `yaml:"condition,omitempty"`
}

// exportDeps 把「依赖哪些服务」翻译成 compose 的长格式。
//
// 带健康检查的服务用 service_healthy：这样 app 启动时 db 已经初始化完，
// 不会出现「容器起来了但连不上」的竞态。没有健康检查的只能退化成 service_started。
func exportDeps(names []string, healthChecked map[string]bool, self string) map[string]exportDepend {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]exportDepend, len(names))
	for _, n := range names {
		if n == "" || n == self {
			continue
		}
		cond := "service_started"
		if healthChecked[n] {
			cond = "service_healthy"
		}
		out[n] = exportDepend{Condition: cond}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type exportCompose struct {
	Services map[string]exportService `yaml:"services"`
	Networks map[string]exportNetwork `yaml:"networks,omitempty"`
}

type exportNetwork struct {
	Name string `yaml:"name"`
}

// containerDeps 从 stage DAG 推导「容器启动依赖」。
//
// 规则：如果 A 的某个 stage 的前驱里（传递地）有 B 的 stage，那么 A 的容器
// 必须在 B 之后启动。一次性环境尤其需要这个——CVE 的受害容器一启动就发起
// JNDI 回调，攻击者监听必须已经在跑，否则回调必然丢（实测踩过）。
func containerDeps(graph *contracts.StageGraph, plans []*imagePlan) map[string][]string {
	if graph == nil {
		return nil
	}
	owner := map[string]string{}
	for _, p := range plans {
		for _, id := range graph.StageIDsIn(p.Container) {
			owner[id] = p.Container
		}
	}

	out := map[string][]string{}
	for _, p := range plans {
		if p.LaunchStage == "" {
			continue
		}
		// 只看**启动 stage** 的祖先链。
		//
		// 不能把容器的所有 stage 都算进来：一次性环境里，攻击者的验证 stage
		// 往往排在受害者的触发 stage 之后，把所有依赖都算上会得到
		// 「victim → attacker → victim」这种环（实测踩过）。
		seen := map[string]bool{}
		queue := append([]string(nil), nodeDeps(graph, p.LaunchStage)...)
		set := map[string]bool{}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if seen[cur] {
				continue
			}
			seen[cur] = true
			if o, ok := owner[cur]; ok && o != p.Container {
				set[o] = true
			}
			queue = append(queue, nodeDeps(graph, cur)...)
		}
		for name := range set {
			out[p.Container] = append(out[p.Container], name)
		}
		sort.Strings(out[p.Container])
	}
	return out
}

// nodeDeps 返回某个 stage 的直接前驱。
func nodeDeps(graph *contracts.StageGraph, id string) []string {
	n, ok := graph.Node(id)
	if !ok || n == nil {
		return nil
	}
	return n.Deps
}

// writeExportCompose 生成导出用的 compose：只把 image: 换成 build:，其余编排保持不变。
func writeExportCompose(dir, taskID string, g *contracts.Guide, plans []*imagePlan, deps map[string][]string) (string, error) {
	base := g.Network.Name
	if base == "" {
		base = "env"
	}
	// 导出用的网络名带任务前缀，避免与运行期网络或其他任务的产物撞名。
	netName := projectName(taskID) + "-export-" + base

	cf := &exportCompose{
		Services: map[string]exportService{},
		Networks: map[string]exportNetwork{"env": {Name: netName}},
	}

	// 哪些服务在镜像里带了 HEALTHCHECK（决定依赖条件能否用 service_healthy）。
	healthChecked := map[string]bool{}
	for _, p := range plans {
		for i := range g.Containers {
			if g.Containers[i].Name != p.Container {
				continue
			}
			if rc := g.Containers[i].ReadyCheck; rc != nil && strings.TrimSpace(rc.Cmd) != "" {
				healthChecked[p.Container] = true
			}
		}
	}

	for _, p := range plans {
		var c *contracts.Container
		for i := range g.Containers {
			if g.Containers[i].Name == p.Container {
				c = &g.Containers[i]
				break
			}
		}
		if c == nil {
			continue
		}
		// 注意：这里**不写** working_dir。
		//
		// WORKDIR 由 Dockerfile 决定（它是从启动命令里的 cd 推出来的）。
		// compose 的 working_dir 会覆盖镜像里的 WORKDIR，一旦两者不一致，
		// 服务就会在错误的目录里启动（medusa 报「必须在 Medusa 项目根目录运行」就是这么来的）。
		svc := exportService{
			Build:         exportBuild{Context: "./" + safeName(c.Name), Dockerfile: "Dockerfile"},
			ContainerName: projectName(taskID) + "-export-" + c.Name,
			Environment:   c.Env,
			Networks:      []string{"env"},
			DependsOn:     exportDeps(mergeDeps(c.StartAfter, deps[c.Name]), healthChecked, c.Name),
		}
		for _, pub := range g.Network.Publish {
			if pub.Container != c.Name {
				continue
			}
			// 导出产物一律用**随机宿主端口**。
			//
			// 两个原因：① 导出验证时运行期的容器还占着原端口（9000），固定端口会
			// 直接撞上 driver failed programming external connectivity；
			// ② 产物是给别人在自己机器上跑的，占死固定端口反而不友好。
			// 容器内端口保持不变，验收探针也是在容器内执行的，不受影响。
			svc.Ports = append(svc.Ports, container.PortSpec(0, pub.ContainerPort))
		}
		cf.Services[c.Name] = svc
	}

	raw, err := yaml.Marshal(cf)
	if err != nil {
		return "", err
	}
	out := filepath.Join(dir, "compose.yaml")
	return out, writeText(out, "# 由 EnvGear 生成：服务编排与执行时一致，只把 image: 换成 build:\n"+string(raw))
}

// writeExportReadme 写一份说明，记录每一层是怎么来的、有哪些判断。
func writeExportReadme(dir string, st *RunState, res *ExportResult) error {
	var b strings.Builder
	b.WriteString("# 导出产物说明\n\n")
	fmt.Fprintf(&b, "- 任务：%s\n", st.Task.ID)
	if st.Plan != nil {
		fmt.Fprintf(&b, "- 任务类型：%s\n", st.Plan.Guide.Task.Kind)
		if st.Plan.Guide.Task.CVE != nil {
			fmt.Fprintf(&b, "- 漏洞：%s\n", st.Plan.Guide.Task.CVE.ID)
		}
	}
	b.WriteString("- 生成方式：把 worker 成功执行过的命令按原顺序翻译成 Dockerfile\n")
	b.WriteString("- 物料：只 COPY 命令里真正引用过的那些，因此产物是自包含的\n\n")

	b.WriteString("## 怎么起\n\n```\ndocker compose -f compose.yaml up -d --build\n```\n\n")

	b.WriteString("## 每个容器的翻译说明\n\n")
	for _, p := range res.Plans {
		fmt.Fprintf(&b, "### %s\n\n", p.Container)
		fmt.Fprintf(&b, "- 基础镜像：`%s`\n", p.Base)
		fmt.Fprintf(&b, "- RUN：%d 条，ENV：%d 条，COPY：%d 条\n",
			len(p.RunLines), len(p.EnvLines), len(p.CopyLines))
		if p.CmdLine != "" {
			fmt.Fprintf(&b, "- 启动命令：`%s`\n", p.CmdLine)
		}
		if len(p.Notes) > 0 {
			b.WriteString("- 翻译过程中的判断：\n")
			for _, n := range p.Notes {
				fmt.Fprintf(&b, "  - %s\n", n)
			}
		}
		for _, d := range p.Dropped {
			fmt.Fprintf(&b, "- 已剔除：`%s`\n", oneLine(d, 200))
		}
		b.WriteString("\n")
	}

	if res.Failure != "" {
		b.WriteString("## 导出验证\n\n")
		fmt.Fprintf(&b, "- 结果：**失败**\n- 原因：%s\n", res.Failure)
	} else if res.Verified {
		b.WriteString("## 导出验证\n\n- 结果：**通过**（能构建、能启动、验收命令在导出环境里同样通过）\n")
	}
	if res.Tolerant {
		b.WriteString("\n> **注意：本次使用了容错构建。**\n")
		b.WriteString("> 单条构建命令失败不会中断镜像构建，因此镜像内容可能与该容器当时的真实状态有偏差。\n")
		b.WriteString("> 具体哪些命令失败，见 `verify/build.log`（里面保留了完整的构建输出）。\n")
	}
	return writeText(filepath.Join(dir, "README.md"), b.String())
}

// containsString 判断字符串切片里是否有该元素。
func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
