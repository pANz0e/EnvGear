package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"envgear/internal/exec"
	"envgear/internal/tools"
)

// ShellTool 在 worker 所属的容器内执行命令。
//
// 与规划期的 tools.ShellTool 是两回事：
//   - 那个跑在宿主机，用于侦察，带破坏性命令拦截；
//   - 这个跑在容器里，用于真正改环境。
//
// 容器内命令的输出可能非常长，所以：
//   - **完整输出落盘**到 OutDir/cmd-NNN/；
//   - 回给模型的是「退出码 + 头尾摘要 + 全文路径」；
//   - 模型需要细节时用 read_log / grep_log 按需取，而不是把几万行塞进上下文。
type ShellTool struct {
	runner    exec.Runner
	container string
	outDir    string
	// root 是任务产物根目录。回给模型的日志路径是**相对 root** 的，
	// 这样模型看到的是 workers/web/cmds/cmd-003/stdout.log 这种稳定路径，
	// 不会出现宿主机绝对路径（它在容器里也访问不到）。
	root    string
	timeout time.Duration
	summary int

	mu  sync.Mutex
	seq int

	// maxCmds/curCmds 是「单个 stage 允许的命令条数」预算，由内核在每个 stage 开始时重置。
	maxCmds int
	curCmds int

	// cmdLogs 控制命令完整输出的落盘策略：full | failures | off。
	// failures 只保留失败/超时命令的日志，能显著减少文件数量。
	cmdLogs string
	// maxCmdBytes 是单个 stdout/stderr 文件的截断上限（0 = 不限制）。
	maxCmdBytes int64
}

// NewShellTool 创建容器内 shell 工具。
//
// cmdsDir 是命令输出落盘目录；root 是任务产物根（用于把路径转成相对形式）。
func NewShellTool(runner exec.Runner, container, cmdsDir, root string, timeout time.Duration, summaryBytes int) *ShellTool {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if summaryBytes <= 0 {
		summaryBytes = 4000
	}
	return &ShellTool{
		runner:    runner,
		container: container,
		outDir:    cmdsDir,
		root:      root,
		timeout:   timeout,
		summary:   summaryBytes,
		seq:       maxExistingSeq(cmdsDir),
	}
}

// maxExistingSeq 扫描已有 cmd-NNN 目录，返回最大序号。
//
// 为什么要接续：L2 冷重启会换一个 worker 实例，但命令输出必须继续写进同一个
// 编号空间——否则新一轮会从 cmd-001 覆盖掉上一轮的日志，失败证据就丢了。
func maxExistingSeq(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	max := 0
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "cmd-") {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "cmd-")); err == nil && n > max {
			max = n
		}
	}
	return max
}

// BeginStage 在每次派发 stage 前重置命令条数预算。
//
// maxCmds <= 0 表示不限制。预算来自计划里的 budget.max_cmds_per_stage，
// 用于防止模型在一个里程碑里无休止地试命令。
func (t *ShellTool) BeginStage(maxCmds int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.maxCmds = maxCmds
	t.curCmds = 0
}

// SetLogPolicy 设置命令完整输出的落盘策略：
// full（全保留）| failures（只保留失败/超时）| off（不落盘）。
// maxBytes 是单文件截断上限，0 表示不限制。
func (t *ShellTool) SetLogPolicy(policy string, maxBytes int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "full":
		t.cmdLogs = "full"
	case "off", "none":
		t.cmdLogs = "off"
	default:
		t.cmdLogs = "failures"
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	t.maxCmdBytes = maxBytes
}

func (t *ShellTool) logPolicy() (string, int64, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	policy := t.cmdLogs
	if policy == "" {
		policy = "full"
	}
	return policy, t.maxCmdBytes, t.outDir
}

func (t *ShellTool) Name() string { return "shell" }

// Slow 标记为慢操作：构建/安装可能很久，允许被放到后台。
func (t *ShellTool) Slow() bool { return true }

func (t *ShellTool) Description() string {
	return fmt.Sprintf("在容器 %s 内执行一条 shell 命令（sh -lc），返回退出码与头尾摘要。"+
		"完整输出按日志策略落盘（失败命令一定保留）；摘要不够时用 read_log / grep_log 读全文。"+
		"命令之间不共享环境变量：需要的话用绝对路径或显式 source。"+
		"必须用 kind 标明这条命令是在**改变环境**（build）还是在**只看一眼**（probe）；"+
		"用 dockerfile 标明这条命令是否应进入导出的 Dockerfile："+
		"include=必须保留（改变了最终镜像状态），exclude=纯观测，unsure=拿不准交给导出翻译判断。"+
		"所有成功命令都会被记录并交给导出翻译；这两个标注只是帮助它判断，不会直接丢弃命令。", t.container)
}

func (t *ShellTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"command":{"type":"string","description":"要在容器内执行的命令"},` +
		`"kind":{"type":"string","enum":["build","probe"],` +
		`"description":"build=会改变环境（装包、写文件、编译、改配置）；probe=只观测（ls/cat/grep/ps/curl 探活等）"},` +
		`"dockerfile":{"type":"string","enum":["include","exclude","unsure"],` +
		`"description":"这条命令是否应进入导出的 Dockerfile：include=改变了最终镜像状态、必须保留；exclude=纯观测、不需要；unsure=拿不准，交给导出翻译判断"},` +
		`"purpose":{"type":"string","description":"这条命令想达到什么，一句话（便于日志排查）"}},` +
		`"required":["command","kind"]}`
}

// CommandKind 是一条命令的意图分类。
//
// 为什么让执行者自己标：一条命令到底是「搭环境」还是「看一眼」，只有执行者知道。
// 代码只能从字面猜（`echo hi` 是探测、`echo x > f` 是构建；`curl -o /dev/null` 是探测、
// `curl -o f` 是构建），猜错的代价是导出镜像里混进一堆无法复现的诊断命令。
type CommandKind string

const (
	// KindBuild 会改变容器环境，必须进入镜像构建配方。
	KindBuild CommandKind = "build"
	// KindProbe 只观测环境，不进入构建配方。
	KindProbe CommandKind = "probe"
)

// ParseCommandKind 校验并规范化 kind 参数。
func ParseCommandKind(s string) (CommandKind, error) {
	switch CommandKind(strings.ToLower(strings.TrimSpace(s))) {
	case KindBuild:
		return KindBuild, nil
	case KindProbe:
		return KindProbe, nil
	case "":
		return "", fmt.Errorf("kind 是必需参数：请标明这条命令是 build（改变环境）还是 probe（只观测）")
	default:
		return "", fmt.Errorf("kind 取值非法: %q（只能是 build 或 probe）", s)
	}
}

// DockerfileHint 是 worker 对「这条命令是否进 Dockerfile」的自述。
//
// 它只是**提示**，不是过滤器：导出翻译仍然会看到全部命令。这样既利用 worker
// 的现场判断，又不会因为一次误标丢掉真正的修复（历史真实事故：`rm -rf /tmp/...`
// 被标成 probe 后从镜像里消失）。
type DockerfileHint string

const (
	DockerfileInclude DockerfileHint = "include"
	DockerfileExclude DockerfileHint = "exclude"
	DockerfileUnsure  DockerfileHint = "unsure"
)

// ParseDockerfileHint 校验并规范化 dockerfile 参数；未填写视为 unsure。
func ParseDockerfileHint(s string) (DockerfileHint, error) {
	switch DockerfileHint(strings.ToLower(strings.TrimSpace(s))) {
	case "":
		return DockerfileUnsure, nil
	case DockerfileInclude:
		return DockerfileInclude, nil
	case DockerfileExclude:
		return DockerfileExclude, nil
	case DockerfileUnsure:
		return DockerfileUnsure, nil
	default:
		return DockerfileUnsure, fmt.Errorf("dockerfile 取值非法: %q（只能是 include / exclude / unsure）", s)
	}
}

type shellArgs struct {
	Command    string `json:"command"`
	Kind       string `json:"kind"`
	Dockerfile string `json:"dockerfile"`
	Purpose    string `json:"purpose"`
}

func (t *ShellTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a shellArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	cmd := strings.TrimSpace(a.Command)
	if cmd == "" {
		return "", fmt.Errorf("command 不能为空")
	}
	kind, err := ParseCommandKind(a.Kind)
	if err != nil {
		return "", err
	}
	hint, err := ParseDockerfileHint(a.Dockerfile)
	if err != nil {
		return "", err
	}
	// 立刻写进结构化元数据：配方与导出都靠它，不再靠猜测。
	tools.SetMeta(ctx, "kind", string(kind))
	tools.SetMeta(ctx, "dockerfile", string(hint))

	t.mu.Lock()
	if t.maxCmds > 0 && t.curCmds >= t.maxCmds {
		limit := t.maxCmds
		t.mu.Unlock()
		return "", fmt.Errorf("本stage的命令条数已达上限 %d 条（budget.max_cmds_per_stage）。"+
			"请直接基于已有的输出给出结论，把没做完的部分写清楚", limit)
	}
	t.seq++
	t.curCmds++
	seq := t.seq
	t.mu.Unlock()

	policy, maxBytes, baseDir := t.logPolicy()
	dir := ""
	if policy != "off" && baseDir != "" {
		dir = filepath.Join(baseDir, fmt.Sprintf("cmd-%03d", seq))
	}
	res, err := t.runner.Run(ctx, exec.Spec{
		Target:       t.container,
		Cmd:          cmd,
		Timeout:      t.timeout,
		OutDir:       dir,
		SummaryBytes: t.summary,
	})
	if err != nil {
		return "", fmt.Errorf("命令无法执行: %w", err)
	}

	// 成功命令默认不保留完整输出（failures 策略）：工具返回里已有摘要，
	// 而每条命令两个日志文件是产物目录膨胀的主要来源。
	if dir != "" {
		keep := policy == "full" || res.ExitCode != 0 || res.TimedOut
		if !keep {
			_ = os.RemoveAll(dir)
			res.StdoutPath = ""
			res.StderrPath = ""
		} else if maxBytes > 0 {
			truncateCaptureFile(filepath.Join(dir, "stdout.log"), maxBytes)
			truncateCaptureFile(filepath.Join(dir, "stderr.log"), maxBytes)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[shell] container=%s kind=%s dockerfile=%s exit=%d duration=%s\n", t.container, kind, hint, res.ExitCode, res.Duration.Round(time.Millisecond))
	// 结构化元数据：调度器靠它判断「这条命令算不算成功」，不解析文本。
	tools.SetMeta(ctx, "exit", strconv.Itoa(res.ExitCode))
	if res.TimedOut {
		tools.SetMeta(ctx, "timed_out", "true")
	}
	if res.StdoutPath != "" {
		tools.SetMeta(ctx, "log_path", t.relPath(res.StdoutPath))
	}
	if a.Purpose != "" {
		fmt.Fprintf(&b, "purpose: %s\n", a.Purpose)
	}
	if res.StdoutPath != "" {
		fmt.Fprintf(&b, "full_log: %s\n", t.relPath(res.StdoutPath))
	}
	if res.TimedOut {
		fmt.Fprintf(&b, "注意：命令超过 %s 被中止。请把命令拆小，或先确认是否有交互式提示在等待输入。\n", t.timeout)
	}
	b.WriteString("--- 摘要（头尾） ---\n")
	b.WriteString(res.Summary)
	if res.Stderr != "" && strings.TrimSpace(res.Stderr) != "" {
		if res.StderrPath != "" {
			fmt.Fprintf(&b, "\nstderr 共 %d 字节，完整内容见落盘文件\n", len(res.Stderr))
		} else {
			fmt.Fprintf(&b, "\nstderr 共 %d 字节（日志策略未落盘）\n", len(res.Stderr))
		}
	}
	return b.String(), nil
}

// relPath 把落盘路径转成相对任务产物根的路径，供模型直接交给 read_log / grep_log。
func (t *ShellTool) relPath(p string) string {
	if t.root == "" {
		return filepath.ToSlash(p)
	}
	rel, err := filepath.Rel(t.root, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(p)
	}
	return filepath.ToSlash(rel)
}

// -----------------------------------------------------------------------------
// read_log / grep_log：读宿主侧落盘的完整日志
// -----------------------------------------------------------------------------

// LogReadTool 按行范围读取落盘日志。
type LogReadTool struct {
	root string
}

// NewLogReadTool 创建 read_log。root 是任务产出目录，路径不允许逃出它。
func NewLogReadTool(root string) *LogReadTool { return &LogReadTool{root: root} }

func (t *LogReadTool) Name() string { return "read_log" }
func (t *LogReadTool) Slow() bool   { return false }

func (t *LogReadTool) Description() string {
	return "读取落盘日志的指定行区间（例如 shell 返回的 full_log 路径）。" +
		"用于查看被摘要截断的中间部分，避免把整份日志塞进上下文。"
}

func (t *LogReadTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"path":{"type":"string","description":"日志文件路径（用 shell 返回的 full_log）"},` +
		`"offset":{"type":"integer","description":"起始行号，从 1 开始，默认 1"},` +
		`"limit":{"type":"integer","description":"最多读取行数，默认 120，上限 500"}},` +
		`"required":["path"]}`
}

type readLogArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

func (t *LogReadTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a readLogArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	path, err := underRoot(t.root, a.Path)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("打开日志失败: %w", err)
	}
	defer f.Close()

	offset := a.Offset
	if offset <= 0 {
		offset = 1
	}
	limit := a.Limit
	if limit <= 0 {
		limit = 120
	}
	if limit > 500 {
		limit = 500
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	var b strings.Builder
	line, written := 0, 0
	for sc.Scan() {
		line++
		if line < offset {
			continue
		}
		if written >= limit {
			break
		}
		fmt.Fprintf(&b, "%6d\t%s\n", line, sc.Text())
		written++
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("读取日志失败: %w", err)
	}
	if written == 0 {
		return fmt.Sprintf("（从第 %d 行起没有内容，文件共 %d 行）", offset, line), nil
	}
	fmt.Fprintf(&b, "...（本次返回第 %d-%d 行）\n", offset, offset+written-1)
	return b.String(), nil
}

// LogGrepTool 在落盘日志里按正则检索。
type LogGrepTool struct {
	root string
}

// NewLogGrepTool 创建 grep_log。
func NewLogGrepTool(root string) *LogGrepTool { return &LogGrepTool{root: root} }

func (t *LogGrepTool) Name() string { return "grep_log" }
func (t *LogGrepTool) Slow() bool   { return false }

func (t *LogGrepTool) Description() string {
	return "在落盘日志里按正则检索，返回命中行（带行号）。" +
		"比 read_log 更适合在几万行输出里定位错误。"
}

func (t *LogGrepTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"path":{"type":"string","description":"日志文件路径"},` +
		`"pattern":{"type":"string","description":"RE2 正则，例如 error|failed|not found"},` +
		`"max_hits":{"type":"integer","description":"最多返回命中行数，默认 40"}},` +
		`"required":["path","pattern"]}`
}

type grepLogArgs struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
	MaxHits int    `json:"max_hits"`
}

func (t *LogGrepTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a grepLogArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Pattern) == "" {
		return "", fmt.Errorf("pattern 不能为空")
	}
	re, err := regexp.Compile(a.Pattern)
	if err != nil {
		return "", fmt.Errorf("正则非法: %w", err)
	}
	path, err := underRoot(t.root, a.Path)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("打开日志失败: %w", err)
	}
	defer f.Close()

	maxHits := a.MaxHits
	if maxHits <= 0 {
		maxHits = 40
	}
	if maxHits > 200 {
		maxHits = 200
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	var b strings.Builder
	line, hits := 0, 0
	for sc.Scan() {
		if ctx.Err() != nil {
			break
		}
		line++
		text := sc.Text()
		if !re.MatchString(text) {
			continue
		}
		if len(text) > 400 {
			text = text[:400] + "…"
		}
		fmt.Fprintf(&b, "%6d\t%s\n", line, text)
		hits++
		if hits >= maxHits {
			fmt.Fprintf(&b, "...（达到 %d 条上限）\n", maxHits)
			break
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("读取日志失败: %w", err)
	}
	if hits == 0 {
		return fmt.Sprintf("（在 %d 行里未命中 /%s/）", line, a.Pattern), nil
	}
	return b.String(), nil
}

// -----------------------------------------------------------------------------
// 组装
// -----------------------------------------------------------------------------

// AssembleRegistry 装配 worker 专用的工具集。
//
// 只有三个工具，且都围绕「在容器里干活」：
// shell 执行、read_log 看全文、grep_log 定位错误。
// 没有联网、没有物料获取——那些是规划期的职责，worker 不该重下源码。
func AssembleRegistry(shell *ShellTool, root string) *tools.Registry {
	reg := tools.NewRegistry()
	reg.Add(shell)
	reg.Add(NewLogReadTool(root))
	reg.Add(NewLogGrepTool(root))
	return reg
}

func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("参数解析失败（应为 JSON 对象）: %w; 原文=%s", err, string(raw))
	}
	return nil
}

// underRoot 把路径限制在 root 之内，阻止读任意文件。
func underRoot(root, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("path 不能为空")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("解析根目录失败: %w", err)
	}
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(rootAbs, abs)
	}
	abs, err = filepath.Abs(abs)
	if err != nil {
		return "", fmt.Errorf("解析路径失败: %w", err)
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("路径越界（只能读 %s 之内）: %s", rootAbs, p)
	}
	return abs, nil
}

// truncateCaptureFile 把过大的命令日志截成「头 + 尾 + 中间截断标记」。
// 直接截断尾部会丢掉最有用的报错，所以保留尾部。
func truncateCaptureFile(path string, max int64) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= max {
		return
	}
	if max < 1024 {
		max = 1024
	}
	half := max / 2
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	head := make([]byte, half)
	n, _ := f.Read(head)
	tail := make([]byte, half)
	_, _ = f.ReadAt(tail, st.Size()-half)

	removed := st.Size() - int64(n) - int64(len(tail))
	marker := fmt.Sprintf("\n…[日志超过 %d 字节，中间 %d 字节已截断]…\n", max, removed)
	out := make([]byte, 0, n+len(marker)+len(tail))
	out = append(out, head[:n]...)
	out = append(out, []byte(marker)...)
	out = append(out, tail...)
	_ = os.WriteFile(path, out, 0o644)
}
