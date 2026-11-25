package scheduler

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"envgear/internal/agent"
	"envgear/internal/contracts"
)

// CmdFact 是一条命令的机械事实。
//
// 它的每个字段都来自落盘记录或内核观测，**没有一条是模型叙述**。
type CmdFact struct {
	Step     int    `json:"step"`
	Command  string `json:"command"`
	ExitCode string `json:"exit_code"`
	TimedOut bool   `json:"timed_out,omitempty"`
	// KeyLines 是输出里最可能说明问题的几行（stderr 优先）。
	KeyLines string `json:"key_lines,omitempty"`
	LogPath  string `json:"log_path,omitempty"`
	// Times 是同一命令在本轮里被执行的次数（含被拦截的重复）。
	Times int `json:"times,omitempty"`
}

// AttemptFact 是一次失败尝试的「事实包」。
//
// 它同时服务两个用途：
//   - L2 冷重启：渲染成给新 worker 会话的摘要
//   - L3 重规划：交给 planner 作为局部重规划的证据
type AttemptFact struct {
	Stage     string `json:"stage"`
	Container string `json:"container"`
	Attempt   int    `json:"attempt"`
	// RolledBackTo 非空表示容器已被回滚，历史里的「成功」可能已经失效。
	RolledBackTo string `json:"rolled_back_to,omitempty"`

	// Failed 是失败的命令（按命令去重，保留首次出现的位置）。
	Failed []CmdFact `json:"failed,omitempty"`
	// Succeeded 是成功执行过的命令（同样去重）。
	Succeeded []CmdFact `json:"succeeded,omitempty"`

	// ProbeFailure 是内核判定失败的原因（探针实测，权威）。
	ProbeFailure []contracts.ProbeResult `json:"probe_failure,omitempty"`
	// CurrentState 是派发前实测的容器现状（可能为空：没有回滚时就用 ProbeFailure）。
	CurrentState []contracts.ProbeResult `json:"current_state,omitempty"`

	// WorkerNote 是 worker 的自评，**只是弱信号**，渲染时单独标注。
	WorkerNote string `json:"worker_note,omitempty"`
}

// maxFactsPerKind 限制每类事实的条数，避免摘要淹没模型。
const maxFactsPerKind = 12

// CollectFacts 从一次失败尝试中提取事实。
//
// records 是这一轮 worker 的全部工具调用；probes 是内核刚跑的探针结果；
// currentState 是回滚之后重新实测的探针结果（没有回滚就留空，用 probes 代替）。
func CollectFacts(stage *contracts.Stage, container string, attempt int,
	rolledBackTo string, records []agent.ToolRecord,
	probes, currentState []contracts.ProbeResult, note string) *AttemptFact {

	fact := &AttemptFact{
		Stage:        stage.ID,
		Container:    container,
		Attempt:      attempt,
		RolledBackTo: rolledBackTo,
		ProbeFailure: failedProbes(probes),
		CurrentState: currentState,
		WorkerNote:   strings.TrimSpace(note),
	}
	if len(fact.CurrentState) == 0 {
		fact.CurrentState = fact.ProbeFailure
	}

	// 按命令聚合：同一条命令可能失败多次后成功，两个方向都要如实记录。
	type bucket struct {
		step      int
		okCount   int
		failCount int
		timedOut  bool
		keyLines  string
		logPath   string
		failExit  string
	}
	order := make([]string, 0, len(records))
	buckets := map[string]*bucket{}

	for _, rec := range records {
		if rec.Name != "shell" {
			continue
		}
		var args struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal([]byte(rec.Args), &args); err != nil {
			continue
		}
		cmd := strings.TrimSpace(args.Command)
		if cmd == "" {
			continue
		}

		exit := rec.Meta["exit"]
		timedOut := rec.Meta["timed_out"] == "true"
		// 「成功」= 工具正常返回 + 退出码 0。被拦截/报错/超时都算失败。
		ok := rec.Error == "" && exit == "0" && !timedOut

		b, exists := buckets[cmd]
		if !exists {
			b = &bucket{step: rec.Step}
			buckets[cmd] = b
			order = append(order, cmd)
		}
		if ok {
			b.okCount++
			continue
		}
		b.failCount++
		b.timedOut = b.timedOut || timedOut
		if exit == "" {
			exit = "error"
		}
		b.failExit = exit
		b.keyLines = keyLines(rec)
		if p := rec.Meta["log_path"]; p != "" {
			b.logPath = p
		}
	}

	for _, cmd := range order {
		b := buckets[cmd]
		if b.failCount > 0 {
			fact.Failed = append(fact.Failed, CmdFact{
				Step:     b.step,
				Command:  cmd,
				ExitCode: b.failExit,
				TimedOut: b.timedOut,
				KeyLines: b.keyLines,
				LogPath:  b.logPath,
				Times:    b.failCount,
			})
		}
		if b.okCount > 0 {
			fact.Succeeded = append(fact.Succeeded, CmdFact{
				Step:     b.step,
				Command:  cmd,
				ExitCode: "0",
				Times:    b.okCount,
			})
		}
	}

	// 失败信息更重要，优先保留；两者都按条数上限截断（保留最早的，因为最早的
	// 通常是真正卡住的地方）。
	if len(fact.Failed) > maxFactsPerKind {
		fact.Failed = fact.Failed[:maxFactsPerKind]
	}
	if len(fact.Succeeded) > maxFactsPerKind {
		fact.Succeeded = fact.Succeeded[len(fact.Succeeded)-maxFactsPerKind:]
	}
	return fact
}

// keyLines 从工具输出里挑出最可能说明问题的几行。
func keyLines(rec agent.ToolRecord) string {
	if rec.Error != "" {
		return oneLine(rec.Error, 300)
	}
	text := rec.Output
	var picked []string
	for _, ln := range strings.Split(text, "\n") {
		l := strings.TrimSpace(ln)
		if l == "" || strings.HasPrefix(l, "[shell]") || strings.HasPrefix(l, "purpose:") ||
			strings.HasPrefix(l, "full_log:") || strings.HasPrefix(l, "---") {
			continue
		}
		lower := strings.ToLower(l)
		if strings.Contains(lower, "error") || strings.Contains(lower, "not found") ||
			strings.Contains(lower, "no such") || strings.Contains(lower, "unable to") ||
			strings.Contains(lower, "denied") || strings.Contains(lower, "failed") ||
			strings.Contains(lower, "cannot") || strings.Contains(lower, "missing") {
			picked = append(picked, l)
			if len(picked) >= 3 {
				break
			}
		}
	}
	if len(picked) == 0 {
		// 没有明显错误行时，取摘要的最后两行（通常是最接近结论的地方）。
		lines := strings.Split(strings.TrimSpace(text), "\n")
		if n := len(lines); n > 0 {
			from := n - 2
			if from < 0 {
				from = 0
			}
			picked = lines[from:]
		}
	}
	return oneLine(strings.Join(picked, " | "), 400)
}

// failedProbes 只保留未通过的探针。
func failedProbes(probes []contracts.ProbeResult) []contracts.ProbeResult {
	var out []contracts.ProbeResult
	for _, p := range probes {
		if !p.Passed {
			out = append(out, p)
		}
	}
	return out
}

// -----------------------------------------------------------------------------
// 渲染：给 worker（L2 冷重启）
// -----------------------------------------------------------------------------

// RenderForWorker 渲染成给「冷重启后的 worker」的摘要。
//
// 三条纪律：
//   - 只写观测（命令、退出码、探针实测），不写因果推断
//   - 明确标注哪些是**确定**的、哪些是**不确定**的
//   - 「失败的命令」不等于「失败的方向」，措辞上必须区分
func (f *AttemptFact) RenderForWorker() string {
	if f == nil {
		return ""
	}
	var b strings.Builder

	b.WriteString("\n### 这个里程碑之前试过什么（内核记录，不是你的回忆）\n\n")
	if len(f.Failed) == 0 {
		b.WriteString("（没有记录到失败的 shell 命令）\n")
	} else {
		b.WriteString("确认执行失败的命令（不要原样重复）：\n")
		for _, c := range f.Failed {
			fmt.Fprintf(&b, "- [step %d] `%s` → 退出码 %s%s\n",
				c.Step, oneLine(c.Command, 200), c.ExitCode, timesSuffix(c.Times))
			if c.KeyLines != "" {
				fmt.Fprintf(&b, "  关键输出：%s\n", c.KeyLines)
			}
			if c.LogPath != "" {
				fmt.Fprintf(&b, "  完整日志：%s\n", c.LogPath)
			}
		}
	}
	if len(f.Succeeded) > 0 {
		b.WriteString("\n成功执行过的命令（**不代表现在仍然有效**）：\n")
		for _, c := range f.Succeeded {
			fmt.Fprintf(&b, "- [step %d] `%s` → 退出码 0%s\n",
				c.Step, oneLine(c.Command, 200), timesSuffix(c.Times))
		}
	}

	b.WriteString("\n### 当前容器状态（内核在你开始前实测，优先级高于上面任何历史）\n\n")
	if f.RolledBackTo != "" {
		fmt.Fprintf(&b, "- **容器已回滚到快照 %s**：那之后的所有改动都已撤销，上面「成功执行过」的产物可能已经不在。\n", f.RolledBackTo)
	} else {
		b.WriteString("- 本轮没有回滚，容器保持上一次尝试结束时的状态。\n")
	}
	for _, p := range f.CurrentState {
		state := "通过"
		if !p.Passed {
			state = "未通过"
		}
		fmt.Fprintf(&b, "- `%s` → %s（%s）\n", oneLine(p.Cmd, 160), state, oneLine(p.Reason, 200))
	}
	if len(f.CurrentState) == 0 {
		b.WriteString("- （没有可用的实测状态）\n")
	}

	if len(f.ProbeFailure) > 0 {
		b.WriteString("\n### 内核判定这个里程碑失败的原因（探针实测）\n\n")
		for _, p := range f.ProbeFailure {
			fmt.Fprintf(&b, "- `%s` → %s\n", oneLine(p.Cmd, 160), oneLine(p.Reason, 240))
			if p.Observed != "" {
				fmt.Fprintf(&b, "  实测输出：%s\n", oneLine(p.Observed, 300))
			}
		}
	}

	b.WriteString("\n### 这份摘要里**确定**与**不确定**的部分（务必读完再动手）\n\n")
	b.WriteString("确定的：\n")
	b.WriteString("- 上面列出的命令原文、退出码、探针实测结果，都是内核记录的事实。\n")
	b.WriteString("不确定的（不要当成事实使用）：\n")
	b.WriteString("- 「成功执行过的命令」只说明当时成功了；若已回滚，产物现在**可能不存在**。以「当前容器状态」为准。\n")
	b.WriteString("- 「确认执行失败的命令」只说明**那几条具体命令**没成功，**不代表整个方向走不通**。换参数、换包名、换源可能就成。\n")
	b.WriteString("- 上面没有任何关于「为什么失败」的解释——因果需要你自己用只读命令去核实，不要凭猜测直接改方案。\n")
	b.WriteString("- 探针之外的环境细节（进程是否还活着、文件是否被改过）都没有记录，需要你自己确认。\n")

	if f.WorkerNote != "" {
		b.WriteString("\n### 上一轮 worker 的自评（**只是弱信号**，可能与内核观测冲突，以实测为准）\n\n")
		b.WriteString(f.WorkerNote)
		b.WriteString("\n")
	}

	b.WriteString("\n### 这一轮的要求\n\n")
	b.WriteString("1. 先跑只读命令确认当前状态，不要假设上一轮的成果还在。\n")
	b.WriteString("2. 不要再执行上面「确认执行失败」的那些命令。\n")
	b.WriteString("3. 换一种做法时，明确说出你换的是什么思路。\n")
	return b.String()
}

func timesSuffix(n int) string {
	if n <= 1 {
		return ""
	}
	return fmt.Sprintf("（执行了 %d 次）", n)
}

// -----------------------------------------------------------------------------
// 渲染：给 planner（L3 局部重规划）
// -----------------------------------------------------------------------------

// RenderForPlanner 渲染成给规划器的失败证据。
func (f *AttemptFact) RenderForPlanner() string {
	if f == nil {
		return ""
	}
	var b strings.Builder

	fmt.Fprintf(&b, "## 失败的里程碑：%s（容器 %s，第 %d 次尝试后仍失败）\n\n",
		f.Stage, f.Container, f.Attempt)
	if f.RolledBackTo != "" {
		fmt.Fprintf(&b, "- 容器已被回滚到快照 %s\n", f.RolledBackTo)
	}

	b.WriteString("\n### 内核判定的失败原因（探针实测）\n\n")
	for _, p := range f.ProbeFailure {
		fmt.Fprintf(&b, "- `%s`：%s\n", p.Cmd, p.Reason)
		if p.Observed != "" {
			fmt.Fprintf(&b, "  实测输出：%s\n", oneLine(p.Observed, 400))
		}
	}

	b.WriteString("\n### 试过并失败的命令\n\n")
	if len(f.Failed) == 0 {
		b.WriteString("（无）\n")
	}
	for _, c := range f.Failed {
		fmt.Fprintf(&b, "- `%s` → 退出码 %s%s\n", oneLine(c.Command, 300), c.ExitCode, timesSuffix(c.Times))
		if c.KeyLines != "" {
			fmt.Fprintf(&b, "  输出：%s\n", c.KeyLines)
		}
	}

	b.WriteString("\n### 成功执行过的命令\n\n")
	if len(f.Succeeded) == 0 {
		b.WriteString("（无）\n")
	}
	for _, c := range f.Succeeded {
		fmt.Fprintf(&b, "- `%s` → 退出码 0\n", oneLine(c.Command, 300))
	}

	if f.WorkerNote != "" {
		b.WriteString("\n### worker 自评（弱信号）\n\n")
		b.WriteString(f.WorkerNote)
		b.WriteString("\n")
	}
	return b.String()
}

// Save 把事实包落盘，便于事后复查与给 planner 引用。
func (f *AttemptFact) Save(dir string) (string, error) {
	if f == nil || dir == "" {
		return "", nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-attempt-%02d.json", safeName(f.Stage), f.Attempt))
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, raw, 0o644)
}

// -----------------------------------------------------------------------------
// 失败签名：只用来检测「原地打转」，不用来区分根因
// -----------------------------------------------------------------------------

var (
	reDigits  = regexp.MustCompile(`\d+`)
	reSpaces  = regexp.MustCompile(`\s+`)
	rePaths   = regexp.MustCompile(`/[^\s:]+`)
	reQuoted  = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	reHexLike = regexp.MustCompile(`\b[0-9a-f]{8,}\b`)
)

// FailureSignature 计算一次失败的签名。
//
// 它的**唯一可靠用途**是判断「是不是在同一种失败上反复打转」：
// 签名相同 = 很可能在重复无效做法；签名不同 = 可能在逐步逼近。
// 它**不能**用来区分根因（两条完全不同的命令都可能 exit=1 + 断言不匹配）。
//
// 组成：失败的探针命令 + 失败类型（超时/退出码/断言不匹配）+ 规范化后的观测输出。
// 规范化把数字、路径、引号内容、长十六进制串抹掉，避免「每次输出都略有不同」
// 导致签名永远不同、永远检测不到打转。
func FailureSignature(stageID string, probes []contracts.ProbeResult) string {
	var parts []string
	parts = append(parts, stageID)
	for _, p := range probes {
		if p.Passed {
			continue
		}
		kind := "assert"
		switch {
		case p.TimedOut:
			kind = "timeout"
		case p.ExitCode == 126 || p.ExitCode == 127:
			kind = "noexec"
		case p.ExitCode != 0:
			kind = "exitcode"
		}
		parts = append(parts, p.Cmd+"|"+kind+"|"+normalizeObserved(p.Observed+" "+p.Reason))
	}
	if len(parts) == 1 {
		return ""
	}
	sort.Strings(parts[1:])
	sum := sha1.Sum([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])[:12]
}

// normalizeObserved 把观测输出里的易变部分抹掉，留下结构性特征。
func normalizeObserved(s string) string {
	s = strings.ToLower(s)
	s = reQuoted.ReplaceAllString(s, `"x"`)
	s = rePaths.ReplaceAllString(s, "/p")
	s = reHexLike.ReplaceAllString(s, "h")
	s = reDigits.ReplaceAllString(s, "n")
	s = reSpaces.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}
