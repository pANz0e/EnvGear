package scheduler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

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

// ExportResult 是一次导出的结果。
type ExportResult struct {
	Dir         string
	ComposeFile string
	Plans       []*exportSpec

	// Single 表示这是单容器交付：产物只有 Dockerfile + assets，没有 compose。
	Single bool
	// ImageTag 是单容器导出验证时构建出的镜像标签。
	ImageTag string
	// AnswerDir / AnswerZip 是比赛交付包的位置（未启用时为空）。
	AnswerDir string
	AnswerZip string

	// BuildLog 是最后一次构建（compose build 或 docker build）的输出。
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
		st.Log.Warn("构建配方为空：仍会产出最小镜像（环境完全由物料/计划声明构成）")
	}

	dir := filepath.Join(st.OutDir, "export")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建导出目录失败: %w", err)
	}

	g := &st.Plan.Guide
	single := len(g.Containers) == 1
	res := &ExportResult{Dir: dir, Single: single}
	byContainer := groupByContainer(entries)

	for _, c := range g.Containers {
		var containerMounts []contracts.Mount
		for _, m := range g.Mounts {
			if m.Container == c.Name {
				containerMounts = append(containerMounts, m)
			}
		}

		spec := buildExportSpec(c, containerMounts, byContainer[c.Name], peersOf(g, c.Name),
			entryCmdOf(g, c.Name))
		p.enrichSpec(st, spec)
		if competitionDelivery(st) {
			spec.Competition = true
			spec.applyMaterialPrefix("assets")
		}
		if spec.MaterialOnly {
			st.Log.Info("容器没有成功命令，将产出最小镜像（FROM + 物料 + 常驻 CMD）",
				"container", c.Name, "materials", len(spec.Materials))
		}
		if err := p.writeContainerContext(ctx, st, dir, spec, c, containerMounts, byContainer[c.Name], single); err != nil {
			return err
		}
		res.Plans = append(res.Plans, spec)
		st.Log.Info("已生成 Dockerfile",
			"container", c.Name,
			"all_cmds", len(spec.All),
			"build_cmds", len(spec.Build),
			"runtime_cmds", len(spec.Runtime),
			"probes", len(spec.Probes),
			"unbuildable", len(spec.Unbuildable),
			"materials", len(spec.Materials))
	}

	if len(res.Plans) == 0 {
		st.Log.Warn("没有任何容器生成了 Dockerfile，跳过导出")
		return nil
	}

	if single {
		// 单容器不需要编排：产物就是 export/Dockerfile + export/assets。
		res.ComposeFile = ""
	} else {
		composePath, err := writeExportCompose(dir, st.Task.ID, g, res.Plans, containerDeps(st.Graph, res.Plans))
		if err != nil {
			return err
		}
		res.ComposeFile = composePath
	}
	if err := writeExportReadme(dir, st, res); err != nil {
		st.Log.Warn("写导出说明失败", "err", err)
	}

	st.Export = res
	st.Log.Info("导出完成", "dir", dir, "single", single, "compose", res.ComposeFile)
	return nil
}

// enrichSpec 把任务级事实（冻结路径、验收、执行者结论）注入导出事实包。
//
// 这一步是「为什么这条命令重要」的来源：只看命令文本，翻译模型很容易把
// 关键修复当成自检删掉；把验收证据与执行者结论一起给它，判断才可靠。
func (p *ExportPhase) enrichSpec(st *RunState, spec *exportSpec) {
	if st == nil || st.Plan == nil || spec == nil {
		return
	}
	g := &st.Plan.Guide
	spec.TaskID = g.Task.ID
	spec.TaskKind = g.Task.Kind
	spec.TaskSummary = g.Task.Summary
	spec.CVE = g.Task.CVE
	spec.FrozenPaths = append([]string(nil), g.Task.FrozenPaths...)
	spec.Submission = g.Task.Submission
	spec.Diagnosis = st.Plan.DecisionReason
	for _, a := range st.Plan.Assumptions {
		if strings.TrimSpace(a.What) == "" {
			continue
		}
		line := strings.TrimSpace(a.What)
		if strings.TrimSpace(a.Why) != "" {
			line += "（依据：" + strings.TrimSpace(a.Why) + "）"
		}
		spec.Assumptions = append(spec.Assumptions, line)
	}
	if len(spec.Assumptions) > 6 {
		spec.Assumptions = spec.Assumptions[:6]
	}
	spec.Acceptance = exportAcceptance{
		Kind:   g.Acceptance.Kind,
		RunIn:  g.Acceptance.RunIn,
		Cmd:    g.Acceptance.Cmd,
		Expect: g.Acceptance.Expect,
	}
	if st.Acceptance != nil {
		spec.Acceptance.State = string(st.Acceptance.State)
		spec.Acceptance.Reason = st.Acceptance.Reason
		if len(st.Acceptance.Probes) > 0 {
			spec.Acceptance.Observed = st.Acceptance.Probes[0].Observed
		}
	}
	spec.StageNotes = readStageNotes(st, spec.Container)
}

// readStageNotes 读取某个容器在各检查点结束时留下的结论。
func readStageNotes(st *RunState, container string) []exportStageNote {
	if st == nil || st.Plan == nil {
		return nil
	}
	dir := filepath.Join(st.OutDir, "workers", safeName(container))
	var out []exportStageNote
	for _, s := range st.Plan.Guide.Stages {
		if s.Container != container {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "stage-"+safeName(s.ID)+".md"))
		if err != nil {
			continue
		}
		out = append(out, exportStageNote{
			Stage:     s.ID,
			Container: s.Container,
			Phase:     s.Phase,
			Goal:      s.Goal,
			Answer:    string(raw),
		})
	}
	return out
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

// shellSeparators 是 CMD 提取时用来切段的 shell 分隔符。
var shellSeparators = []string{"&&", "||", ";", "\n"}

// reBackground 匹配单独的后台符号 `&`（排除 &&）。
var reBackground = regexp.MustCompile(`(^|[^&])&([^&]|$)`)

// reDaemonizer 匹配「把服务丢到后台然后自己退出」的启动方式。
var reDaemonizer = regexp.MustCompile(`(?i)(--daemonize|pg_ctlcluster|pg_ctl\s+start|service\s+\S+\s+start|systemctl\s+start|apachectl\s+start|mysqld_safe)`)

// reInfraImage 匹配「自带正确启动命令」的基础设施镜像。
var reInfraImage = regexp.MustCompile(`(?i)(redis|postgres|mysql|mariadb|mongo|memcached|rabbitmq|kafka|elasticsearch|zookeeper)`)

// reInfraService 匹配基础镜像自带的常驻服务（数据库/缓存/消息队列）。
var reInfraService = regexp.MustCompile(`(?i)\b(redis-server|redis-stack-server|postgres|mysqld|mariadbd|mongod|memcached)\b`)

// reCdPath 匹配 `cd <dir>` 里的目录。
var reCdPath = regexp.MustCompile("(?:^|[\\s;&|])cd\\s+([^\\s;&|]+)")

// joinContinuations 把「反斜杠 + 换行」的续行接到同一行。
func joinContinuations(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	for strings.Contains(s, "\\\n") {
		s = strings.ReplaceAll(s, "\\\n", " ")
	}
	return s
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

// reCdSegment 匹配 `cd <path>`（段首）。
var reCdSegment = regexp.MustCompile(`(?m)(?:^|[\n;]|&&|\|\|)\s*cd\s+([^\s;&|]+)`)

// reRedirectTarget 匹配重定向目标文件。
var reRedirectTarget = regexp.MustCompile(`(?:^|\s)\d*>>?\s*([^\s;&|]+)`)

// init.sh 的固定位置：构建上下文里的文件名与镜像内的路径。
const (
	initScriptName = "init.sh"
	initScriptPath = "/opt/envgear-init.sh"
)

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

// -----------------------------------------------------------------------------
// 落盘
// -----------------------------------------------------------------------------

// writeContainerContext 写出一个容器的构建上下文。
//
// 只准备两样东西：物料副本（构建上下文里唯一允许 COPY 的来源）与 Dockerfile 文本。
// 没有任何"从运行现场捕获依赖"的动作——依赖必须由 Dockerfile 自己装。
func (p *ExportPhase) writeContainerContext(ctx context.Context, st *RunState, root string,
	spec *exportSpec, c contracts.Container, mounts []contracts.Mount,
	entries []RecipeEntry, single bool) error {

	return p.writeContainerFiles(ctx, st, root, spec, c, mounts, entries, single)
}

// writeContainerFiles 写 Dockerfile 与物料副本。
func (p *ExportPhase) writeContainerFiles(ctx context.Context, st *RunState, root string,
	spec *exportSpec, c contracts.Container, mounts []contracts.Mount,
	entries []RecipeEntry, single bool) error {

	dir := root
	if !single {
		dir = filepath.Join(root, safeName(c.Name))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	// Dockerfile 全部由模型产出；模型不可用就让导出失败，
	// 不再回退到"调度器自己拼文本"——那等于绕过唯一的翻译器。
	dockerfile, terr := newTranslator(p.cfg, p.resolved, p.prompts).translate(ctx, st, spec, nil)
	if terr != nil {
		return fmt.Errorf("生成 %s 的 Dockerfile 失败: %w", c.Name, terr)
	}
	st.Log.Info("Dockerfile 由模型翻译生成",
		"container", c.Name, "lines", strings.Count(dockerfile, "\n")+1)
	spec.HasHealthcheck = strings.Contains(strings.ToUpper(dockerfile), "HEALTHCHECK")
	if err := writeText(filepath.Join(dir, "Dockerfile"), dockerfile); err != nil {
		return err
	}

	// 把被 COPY 的物料真的复制进构建上下文，导出物才自包含。
	for _, m := range mounts {
		if m.Container != c.Name || m.External {
			continue
		}
		if !materialNeeded(spec, m.Name) {
			continue
		}
		if err := copyIntoContext(dir, m, spec.MaterialPrefix); err != nil {
			return fmt.Errorf("复制物料 %s 到构建上下文失败: %w", m.Name, err)
		}
	}
	return nil
}

// copyIntoContext 把物料复制到 <ctx>/<prefix>/<name>。
func copyIntoContext(ctxDir string, m contracts.Mount, prefix string) error {
	src := m.LocalPath
	if src == "" {
		return nil
	}
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if strings.TrimSpace(prefix) == "" {
		prefix = "materials"
	}
	dst := filepath.Join(ctxDir, filepath.FromSlash(prefix), safeName(m.Name))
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
func containerDeps(graph *contracts.StageGraph, plans []*exportSpec) map[string][]string {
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
func writeExportCompose(dir, taskID string, g *contracts.Guide, plans []*exportSpec, deps map[string][]string) (string, error) {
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

	// 哪些服务在镜像里**真的**带了 HEALTHCHECK——决定依赖条件能否用 service_healthy。
	//
	// 这里不能看计划的 ready_check：HEALTHCHECK 是模型按需写进 Dockerfile 的，
	// 计划里有 ready_check 但模型没写时，service_healthy 会让 compose 直接起不来
	// （"dependency failed to start: container has no healthcheck configured"）。
	healthChecked := map[string]bool{}
	for _, p := range plans {
		if p.HasHealthcheck {
			healthChecked[p.Container] = true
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
	b.WriteString("- 生成方式：把 worker 成功执行过的命令连同检查点结论一起交给模型翻译成 Dockerfile\n")
	b.WriteString("- 物料：只 COPY 命令里真正引用过、且不是外部提供的那些，因此产物是自包含的\n")
	b.WriteString("- 纯物料容器（没有任何成功命令）会产出最小镜像：`FROM` + 复制物料 + 常驻 `CMD`\n\n")

	if res.Single {
		b.WriteString("## 怎么起（单容器，不需要 compose）\n\n```\n")
		b.WriteString("docker build -t <tag> .\n")
		b.WriteString("docker run -d --name <name> <tag>\n")
		b.WriteString("```\n\n")
	} else {
		b.WriteString("## 怎么起\n\n```\ndocker compose -f compose.yaml up -d --build\n```\n\n")
	}

	b.WriteString("## 每个容器的翻译说明\n\n")
	for _, p := range res.Plans {
		fmt.Fprintf(&b, "### %s\n\n", p.Container)
		fmt.Fprintf(&b, "- 基础镜像：`%s`\n", p.Base)
		if p.MaterialOnly {
			b.WriteString("- **没有构建/运行命令**：环境完全由物料构成，镜像只做 COPY 与常驻启动\n")
		} else {
			fmt.Fprintf(&b, "- 构建命令 %d 条、运行阶段命令 %d 条\n",
				len(p.Build), len(p.Runtime))
		}
		for _, n := range p.Notes {
			fmt.Fprintf(&b, "  - %s\n", n)
		}
		if len(p.Notes) > 0 {
			b.WriteString("- 翻译过程中的判断：\n")
			for _, n := range p.Notes {
				fmt.Fprintf(&b, "  - %s\n", n)
			}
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
