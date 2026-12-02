// Package worker 是「容器内执行智能体」。
//
// 一个容器一个 worker，跨多个 stage 复用同一个会话（长会话）：
// 它知道前面装过什么、建过什么、踩过哪些坑，因此不需要每个 stage 重新侦察。
//
// 它的工具面刻意很小：只有「在容器里跑命令」和「读落盘日志」。
// 联网、取物料是规划期的职责，worker 不该重下源码；也没有后台执行——
// 命令一律阻塞运行，避免「提交了却不知道结果」的模糊状态。
package worker

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"envgear/internal/agent"
	"envgear/internal/contracts"
	"envgear/internal/exec"
	"envgear/internal/llm"
	"envgear/internal/prompts"
)

// Spec 是 worker 绑定的容器信息。这些内容构成系统提示词，**必须在一个容器内保持稳定**，
// 才能让多轮对话的前缀命中缓存。
type Spec struct {
	// Container 是容器名（同时是网络内的 DNS 名）。
	Container string
	// Role 是计划里声明的角色，例如 victim / attacker / service。
	Role string
	// WorkRoot 是容器内的默认可写工作目录。
	WorkRoot string
	// LogRoot 是本 worker 的日志目录（相对任务产物根），例如 workers/web。
	// 它会写进系统提示词，让 worker 知道 read_log / grep_log 该传什么路径。
	LogRoot string
	// Mounts 是挂给本容器的物料。
	Mounts []contracts.Mount
	// PeerAliases 是同一网络里其他容器的访问方式，供 worker 直接访问。
	PeerAliases []string
	// PlanFacts 是 planner 在规划期已经确认的容器级事实：
	// 任务目标、CVE 前提、冻结路径、物料、关键假设、根因结论。
	// 它写进每次派发消息，避免 worker 从零重新探索。
	PlanFacts string
}

// Worker 是容器内的执行智能体。
type Worker struct {
	spec    Spec
	ag      *agent.Agent
	shell   *ShellTool
	mu      sync.Mutex
	history []llm.Message
	calls   int
}

// New 创建 worker。shell 可为 nil（未注册 shell 工具时）。
func New(spec Spec, ag *agent.Agent, shell *ShellTool) *Worker {
	if spec.WorkRoot == "" {
		spec.WorkRoot = "/root"
	}
	return &Worker{spec: spec, ag: ag, shell: shell}
}

// BeginStage 在每个 stage 派发前重置命令条数预算（来自计划的 budget.max_cmds_per_stage）。
func (w *Worker) BeginStage(maxCmds int) {
	if w.shell != nil {
		w.shell.BeginStage(maxCmds)
	}
}

// Spec 返回绑定信息。
func (w *Worker) Spec() Spec { return w.spec }

// StageRequest 是一次 stage 派发。
type StageRequest struct {
	Stage       *contracts.Stage
	Attempt     int
	MaxAttempts int
	// LastReport 是上一次尝试失败的原因（探针实际观测），重试时附上。
	LastReport string
	// LastProbes 是上一次的探针结果，帮助 worker 判断差在哪。
	LastProbes []contracts.ProbeResult
	// RunHint 是「这个项目该怎么跑」（来自 task.project.run_hint）。
	RunHint string
	// RolledBackTo 非空表示环境已被回滚到该快照，之前的改动都撤销了。
	RolledBackTo string
	// Facts 是「上一轮试过什么」的机械事实摘要（冷重启时注入）。
	// 它只包含内核记录的命令、退出码与探针实测，不含模型的叙述。
	Facts string
	// PriorWork 是本容器此前成功执行过的命令摘要（跨 stage），
	// 让 worker 不必把已经装好/配置好的东西再试一遍。
	PriorWork string
}

// StageResult 是一次 stage 执行结果。
type StageResult struct {
	Answer string
	Run    *agent.Result
}

// Run 执行一个 stage。
func (w *Worker) Run(ctx context.Context, req StageRequest) (*StageResult, error) {
	if req.Stage == nil {
		return nil, fmt.Errorf("stage 为空")
	}
	w.mu.Lock()
	history := w.history
	w.calls++
	w.mu.Unlock()

	res, err := w.ag.Run(ctx, agent.Input{
		PromptName: prompts.WorkerSystem,
		PromptVars: w.promptVars(),
		User:       buildStageMessage(w.spec, req),
		History:    history,
	})
	if err != nil {
		return nil, err
	}

	w.mu.Lock()
	w.history = res.History()
	w.mu.Unlock()

	return &StageResult{Answer: res.Answer, Run: res}, nil
}

// HistoryLength 返回当前会话历史条数，便于日志观察长会话增长。
func (w *Worker) HistoryLength() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.history)
}

// promptVars 是渲染系统提示词用的变量。**只放容器级信息**，不放 stage 级信息，
// 否则每派发一个 stage 系统提示词就变一次，前缀缓存全废。
func (w *Worker) promptVars() map[string]string {
	s := w.spec
	mounts := make([]string, 0, len(s.Mounts))
	for _, m := range s.Mounts {
		mode := "可写"
		if m.IsReadonly() {
			mode = "只读"
		}
		mounts = append(mounts, fmt.Sprintf("- %s（%s）", m.To, mode))
	}
	if len(mounts) == 0 {
		mounts = append(mounts, "（本容器没有挂载任何物料）")
	}
	peers := s.PeerAliases
	if len(peers) == 0 {
		peers = []string{"（没有其他容器）"}
	}
	logDir := s.LogRoot
	if logDir == "" {
		logDir = "workers/" + s.Container
	}
	return map[string]string{
		"Container": s.Container,
		"Role":      s.Role,
		"WorkRoot":  s.WorkRoot,
		"LogDir":    logDir,
		"Mounts":    strings.Join(mounts, "\n"),
		"Peers":     strings.Join(peers, "、"),
	}
}

// buildStageMessage 把 stage 声明渲染成给 worker 的一次派发消息。
func buildStageMessage(spec Spec, req StageRequest) string {
	s := req.Stage
	var b strings.Builder

	fmt.Fprintf(&b, "## 当前里程碑：%s\n\n", s.ID)
	if req.MaxAttempts > 1 {
		fmt.Fprintf(&b, "这是第 %d 次尝试（最多 %d 次）。\n\n", req.Attempt, req.MaxAttempts)
	}
	if req.RolledBackTo != "" {
		fmt.Fprintf(&b, "**注意：环境已回滚到快照 %s，你在那之后做的所有改动都已撤销。**\n"+
			"不要假设之前装过的东西还在，先用只读命令确认现状。\n\n", req.RolledBackTo)
	}
	fmt.Fprintf(&b, "目标：%s\n", s.Goal)
	if s.Phase != "" {
		fmt.Fprintf(&b, "阶段标签：%s（build=装包构建配置 / runtime=起服务 / verify=验证）\n", s.Phase)
	}
	if req.RunHint != "" {
		fmt.Fprintf(&b, "项目运行方式（规划期确定的意图）：%s\n", req.RunHint)
	}
	if s.Hint != "" {
		fmt.Fprintf(&b, "执行方向：%s\n", s.Hint)
	}
	if len(s.MustNot) > 0 {
		b.WriteString("约束（必须遵守）：\n")
		for _, c := range s.MustNot {
			fmt.Fprintf(&b, "- %s\n", c)
		}
	}

	if s.Pin != nil {
		fmt.Fprintf(&b, "\n版本要求：%s %s（来源：%s）\n", s.Pin.Package, s.Pin.Version, s.Pin.From)
	}

	b.WriteString("\n### 前置检查（内核会在你开始前跑；全部满足则整段跳过）\n")
	if len(s.PreCheck) == 0 {
		b.WriteString("（无）\n")
	}
	for _, p := range s.PreCheck {
		fmt.Fprintf(&b, "- `%s` → %s\n", p.Cmd, describeExpect(p))
	}

	b.WriteString("\n### 探针（你做完后由内核执行；必须全部通过，否则这个里程碑不算完成）\n")
	for _, p := range s.Check {
		mark := ""
		if p.Soft {
			mark = "（仅告警，不阻塞）"
		}
		fmt.Fprintf(&b, "- `%s` → %s%s\n", p.Cmd, describeExpect(p), mark)
	}

	if len(spec.Mounts) > 0 {
		b.WriteString("\n### 可用物料\n")
		for _, m := range spec.Mounts {
			mode := "只读"
			if !m.IsReadonly() {
				mode = "可写"
			}
			fmt.Fprintf(&b, "- %s（%s）\n", m.To, mode)
		}
		b.WriteString("只读物料不能就地修改：需要解包/编译请复制或解到可写目录（例如 " + spec.WorkRoot + " 下）。\n")
	}

	if strings.TrimSpace(spec.PlanFacts) != "" {
		b.WriteString("\n### 规划期已确认的事实（先读这里，不要重复探索）\n")
		b.WriteString(spec.PlanFacts)
		b.WriteString("\n这些是 planner 在规划期已经实测/确认的结论。只有你发现它们与当前现场冲突时，才需要重新核实；\n" +
			"不要把已经确认的事情再做一遍。\n")
	}

	if strings.TrimSpace(req.PriorWork) != "" {
		b.WriteString("\n### 本容器此前成功执行过的命令（不要重复试错）\n")
		b.WriteString(req.PriorWork)
		b.WriteString("\n这些命令已经成功执行过，状态就在当前容器里。需要确认现状可以用只读命令，但不要重新安装/重新配置。\n")
	}

	b.WriteString("\n### 自主性说明\n")
	b.WriteString("检查点（check）是**验收标准**，不是执行脚本；hint 是规划期给的建议，不是必须逐条照做的命令。\n")
	b.WriteString("你可以选择更直接、更可靠的做法，只要满足 check、遵守 must_not、不修改冻结路径即可。\n")

	if req.Facts != "" {
		b.WriteString(req.Facts)
	}

	if req.LastReport != "" {
		b.WriteString("\n### 上一次尝试为什么失败（探针实测，不是主观判断）\n")
		b.WriteString(req.LastReport)
		b.WriteString("\n请针对这个具体失败修正，不要重复上一次的做法。\n")
	}

	b.WriteString("\n### 要求\n")
	b.WriteString("1. 在容器内把目标真正达成，而不是让某条命令看起来成功。\n")
	b.WriteString("2. 命令输出很长时先看摘要；需要细节用 grep_log 找错误行、read_log 看指定区间，不要把整份日志读进上下文。\n")
	b.WriteString("3. 完成后用 3~5 行说明：做了什么、当前状态、还有哪些没解决。\n")
	return b.String()
}

// describeExpect 把断言渲染成一句人话。
func describeExpect(p contracts.Probe) string {
	e := p.Expect
	var parts []string
	if e.ExitCode != nil {
		parts = append(parts, fmt.Sprintf("退出码=%d", *e.ExitCode))
	}
	if e.StdoutMatches != "" {
		parts = append(parts, fmt.Sprintf("stdout 匹配 /%s/", e.StdoutMatches))
	}
	if e.StdoutEquals != "" {
		parts = append(parts, fmt.Sprintf("stdout 等于 %q", e.StdoutEquals))
	}
	if e.NotTriggered != nil {
		parts = append(parts, fmt.Sprintf("not_triggered=%v", *e.NotTriggered))
	}
	if len(parts) == 0 {
		return "（未给出期望）"
	}
	return strings.Join(parts, "，")
}

// ProbesText 把一组探针结果渲染成给 worker 的失败报告。
func ProbesText(probes []contracts.ProbeResult) string {
	var b strings.Builder
	for _, p := range probes {
		if p.Passed {
			continue
		}
		soft := ""
		if p.Soft {
			soft = "（仅告警）"
		}
		fmt.Fprintf(&b, "- `%s`：%s%s\n", p.Cmd, p.Reason, soft)
		if p.Observed != "" {
			fmt.Fprintf(&b, "  实测输出：%s\n", oneLine(p.Observed, 300))
		}
	}
	if b.Len() == 0 {
		return "（探针没有报出具体原因）"
	}
	return b.String()
}

func oneLine(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " | ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// 编译期检查：worker 的 shell 工具依赖 exec.Runner。
var _ exec.Runner = (*exec.DockerRunner)(nil)
