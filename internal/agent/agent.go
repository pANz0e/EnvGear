// Package agent 是智能体基类。
//
// 它把「与模型来回对话、调用工具、压缩上下文、重试错误、后台慢操作、派生子智能体」
// 这一套流程封装一次，后续每个业务智能体（planner / worker / analyzer / verifier）
// 只需换系统提示词与工具集，不必重复实现。
//
// 刻意不做的（避免过度设计）：
//   - 不做流式输出
//   - 不做多智能体消息总线（那是调度器的职责）
//   - 不做记忆持久化（转录由调用方落盘）
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"text/template"
	"time"

	"envgear/internal/llm"
	"envgear/internal/prompts"
	"envgear/internal/tools"
)

// Options 是智能体的构造参数。
type Options struct {
	Name           string
	Client         llm.Client
	Prompts        *prompts.Loader
	Registry       *tools.Registry
	MaxSteps       int
	MaxContextChar int
	KeepRecent     int
	MaxRetries     int
	ToolTimeout    time.Duration
	ToolMaxChars   int
	ParallelTools  bool
	// Temperature 用指针，才能区分「没设置」与「显式设为 0」。
	// 0 是合法且有意义的值（确定性输出），不能被默认值悄悄覆盖。
	Temperature     *float64
	MaxTokens       int
	NativeWebSearch bool
	// MaxWallClock 是整次会话的墙钟预算，超时后强制收尾。0 表示不限制。
	MaxWallClock time.Duration
	// FinalInstruction 是步数/墙钟耗尽时追加给模型的收尾指令。
	// 为空时使用通用文案；规划器会用它强制模型输出计划 JSON。
	FinalInstruction string
	Logger           *slog.Logger
	// OnRequest 在每次真正发请求前被调用，拿到的是**即将发送的完整消息列表**。
	// 调度器用它把长会话上下文逐步落盘；默认 nil 表示不记录。
	OnRequest func(msgs []llm.Message)
}

// Input 是一次运行输入。
type Input struct {
	// PromptName 是系统提示词文件名，例如 "planner.system.md"。
	PromptName string
	// PromptVars 用于渲染系统提示词里的 {{.Key}}。
	PromptVars map[string]string
	// User 是用户消息。
	User string
	// History 是同一会话此前的消息（**不含** system 消息）。
	//
	// 传进来就实现「一个容器一个长会话 worker」：worker 跨多个 stage 复用同一份历史，
	// 因此知道前面装过什么、踩过什么坑。
	// 系统提示词每次由 PromptName 重新渲染并置于最前，所以这里不要包含 system 消息。
	History []llm.Message
}

// History 返回本轮的会话历史（去掉开头的 system 消息），可直接用于下一次 Run 的 History。
func (r *Result) History() []llm.Message {
	if r == nil || len(r.Messages) == 0 {
		return nil
	}
	i := 0
	for i < len(r.Messages) && r.Messages[i].Role == llm.RoleSystem {
		i++
	}
	out := make([]llm.Message, len(r.Messages)-i)
	copy(out, r.Messages[i:])
	return out
}

// ToolRecord 记录一次工具调用，用于转录与调试。
type ToolRecord struct {
	Step     int
	Name     string
	Args     string
	Output   string
	Error    string
	Duration time.Duration
	// Meta 是工具回传的结构化元数据（如 shell 的 exit / timed_out / log_path）。
	// 调度器靠它做机械判定，不去解析 Output 文本。
	Meta map[string]string
}

// Result 是一次运行结果。
type Result struct {
	Answer           string
	Steps            int
	Compactions      int
	Usage            llm.Usage
	Messages         []llm.Message
	ToolRecords      []ToolRecord
	NativeSearchUsed bool
	StopReason       string
}

// Agent 是智能体基类实例。
type Agent struct {
	opts Options
	reg  *tools.Registry
	log  *slog.Logger
}

// New 创建智能体。
func New(opts Options) (*Agent, error) {
	if opts.Client == nil {
		return nil, errors.New("agent: 缺少 llm 客户端")
	}
	if opts.Prompts == nil {
		return nil, errors.New("agent: 缺少提示词加载器")
	}
	if opts.Registry == nil {
		// 允许「无工具」的智能体（例如验收归因：它只读我们给的事实，不能碰环境）。
		// 用空注册表而不是报错，这样调用方不必为了「没有工具」专门造一个。
		opts.Registry = tools.NewRegistry()
	}
	if opts.MaxSteps <= 0 {
		opts.MaxSteps = 30
	}
	if opts.MaxContextChar <= 0 {
		opts.MaxContextChar = 240000
	}
	if opts.KeepRecent <= 0 {
		opts.KeepRecent = 6
	}
	if opts.ToolTimeout <= 0 {
		opts.ToolTimeout = 3 * time.Minute
	}
	if opts.ToolMaxChars <= 0 {
		opts.ToolMaxChars = 24000
	}
	if opts.Temperature == nil {
		def := 0.2
		opts.Temperature = &def
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if opts.Name == "" {
		opts.Name = "agent"
	}
	return &Agent{opts: opts, reg: opts.Registry, log: logger.With("agent", opts.Name)}, nil
}

// Registry 返回工具注册表，便于调用方检查。
func (a *Agent) Registry() *tools.Registry { return a.reg }

// WithoutTools 复制一个「没有工具」的会话，用于强制模型直接输出结构化结果。
//
// 典型用途：规划器的修复轮。上一次输出不是合法 JSON 时，再给它工具只会让它
// 继续探索（实测：修复轮又跑了 10 分钟工具调用，仍然没有产出计划）。
// 这里把工具面清空、步数压到 1，逼它只输出 JSON。
func (a *Agent) WithoutTools() (*Agent, error) {
	opts := a.opts
	opts.Name = a.opts.Name + "/no-tools"
	opts.Registry = tools.NewRegistry()
	opts.MaxSteps = 1
	opts.ParallelTools = false
	opts.NativeWebSearch = false
	opts.MaxWallClock = 3 * time.Minute
	return New(opts)
}

// Run 执行一次完整会话。
func (a *Agent) Run(ctx context.Context, in Input) (*Result, error) {
	systemPrompt, err := a.renderPrompt(in.PromptName, in.PromptVars)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.User) == "" {
		return nil, errors.New("agent: 用户输入为空")
	}

	res := &Result{}
	// 系统提示词固定在最前，历史居中，本轮输入在最后 —— 稳定的前缀更利于命中缓存。
	msgs := make([]llm.Message, 0, len(in.History)+2)
	msgs = append(msgs, llm.Message{Role: llm.RoleSystem, Content: systemPrompt})
	msgs = append(msgs, in.History...)
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: in.User})

	// agent loop start
	steps := 0
	guard := newRepeatGuard()
	guardBlocked := 0
	consecutiveFails := 0
	warnedAboutFailures := false
	finishReason := "max_steps"
	startedAt := time.Now()
	for steps < a.opts.MaxSteps {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		compacted, err := a.compactIfNeeded(ctx, &msgs)
		if err != nil {
			a.log.Warn("上下文压缩失败，继续使用原上下文", "err", err)
		}
		if compacted {
			res.Compactions++
		}

		resp, err := a.chat(ctx, msgs, true)
		if err != nil {
			// 上下文超长是唯一值得「压缩后重试」的错误，且不计入步数。
			if llm.IsContextOverflow(err) {
				ok, cerr := a.forceCompact(ctx, &msgs)
				if cerr == nil && ok {
					res.Compactions++
					a.log.Info("触发强制压缩后重试", "step", steps)
					continue
				}
			}
			return res, fmt.Errorf("第 %d 步调用模型失败: %w", steps+1, err)
		}

		steps++
		res.Steps = steps
		res.Usage.PromptTokens += resp.Usage.PromptTokens
		res.Usage.CompletionTokens += resp.Usage.CompletionTokens
		res.Usage.TotalTokens += resp.Usage.TotalTokens
		if resp.NativeSearchUsed {
			res.NativeSearchUsed = true
		}

		assistant := resp.Message
		assistant.Role = llm.RoleAssistant
		msgs = append(msgs, assistant)

		if len(assistant.ToolCalls) == 0 {
			res.Answer = strings.TrimSpace(assistant.Content)
			res.StopReason = "final"
			res.Messages = msgs
			return res, nil
		}

		a.log.Info("模型请求工具", "step", steps, "count", len(assistant.ToolCalls))
		toolMsgs, records, blocked := a.execTools(ctx, assistant.ToolCalls, steps, guard)
		guardBlocked += blocked
		msgs = append(msgs, toolMsgs...)
		res.ToolRecords = append(res.ToolRecords, records...)

		// 熔断：连续失败（通常是网络不可达）或重复调用过多时，别让模型把步数烧光。
		if len(records) > 0 && allFailed(records) {
			consecutiveFails++
		} else {
			consecutiveFails = 0
		}
		if consecutiveFails >= 3 && !warnedAboutFailures {
			warnedAboutFailures = true
			msgs = append(msgs, llm.Message{
				Role: llm.RoleUser,
				Content: fmt.Sprintf("注意：最近 %d 次工具调用全部失败，通常是外部网络不可达。"+
					"请立即停止尝试获取外部资源，改用不依赖物料的方案（例如让容器自己用包管理器安装），"+
					"或基于已有信息直接给出结论。", consecutiveFails),
			})
		}
		if consecutiveFails >= 5 || guardBlocked >= 4 {
			finishReason = "forced_finish"
			a.log.Warn("连续失败或重复调用过多，强制收尾",
				"consecutive_fails", consecutiveFails, "blocked", guardBlocked)
			break
		}
		// 墙钟熔断：整次会话不能无限拖长。
		if a.opts.MaxWallClock > 0 && time.Since(startedAt) > a.opts.MaxWallClock {
			finishReason = "timeout"
			a.log.Warn("会话超过墙钟预算，强制收尾", "elapsed", time.Since(startedAt).Round(time.Second))
			break
		}
	}

	switch finishReason {
	case "max_steps":
		a.log.Warn("达到最大步数，要求模型收尾", "max_steps", a.opts.MaxSteps)
	}
	closing := "已达到本次会话的步数上限。请立即基于现有信息给出最终回答，不要再调用任何工具。"
	switch finishReason {
	case "forced_finish":
		closing = "工具调用已连续失败或重复过多，继续尝试不会获得新信息。" +
			"请立即基于现有信息给出最终回答，不要再调用任何工具。"
	case "timeout":
		closing = "本次会话已超过时间预算，工具调用被中止。" +
			"请立即基于现有信息给出最终回答，不要再调用任何工具。"
	}
	if strings.TrimSpace(a.opts.FinalInstruction) != "" {
		closing = a.opts.FinalInstruction
	}
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: closing})
	resp, err := a.chat(ctx, msgs, false)
	if err != nil {
		return res, fmt.Errorf("收尾调用失败: %w", err)
	}
	steps++
	res.Steps = steps
	res.Usage.PromptTokens += resp.Usage.PromptTokens
	res.Usage.CompletionTokens += resp.Usage.CompletionTokens
	res.Usage.TotalTokens += resp.Usage.TotalTokens
	msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, Content: resp.Message.Content})
	res.Answer = strings.TrimSpace(resp.Message.Content)
	res.StopReason = finishReason
	res.Messages = msgs
	return res, nil
}

// allFailed 判断这一批工具调用是否全部失败。
func allFailed(records []ToolRecord) bool {
	if len(records) == 0 {
		return false
	}
	for _, r := range records {
		if r.Error == "" {
			return false
		}
	}
	return true
}

// chat 带重试地调用模型。
func (a *Agent) chat(ctx context.Context, msgs []llm.Message, withTools bool) (*llm.ChatResponse, error) {
	if a.opts.OnRequest != nil {
		// 记录的是实际发送出去的内容（含本轮新追加的工具结果）。
		a.opts.OnRequest(append([]llm.Message(nil), msgs...))
	}
	req := llm.ChatRequest{
		Messages:        msgs,
		Temperature:     *a.opts.Temperature,
		MaxTokens:       a.opts.MaxTokens,
		NativeWebSearch: a.opts.NativeWebSearch,
	}
	if withTools {
		req.Tools = a.reg.Specs()
	}

	attempts := a.opts.MaxRetries
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 把尝试序号透传下去，日志才能区分「首次失败」与「重试成功」。
		callCtx := llm.WithAttempt(ctx, i+1)
		resp, err := a.opts.Client.Chat(callCtx, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if llm.IsAuthError(err) {
			return nil, fmt.Errorf("密钥或权限无效，重试无意义: %w", err)
		}
		if llm.IsContextOverflow(err) {
			return nil, err
		}
		if !llm.IsTransient(err) {
			return nil, err
		}
		backoff := time.Duration(1<<uint(i)) * time.Second
		if backoff > 15*time.Second {
			backoff = 15 * time.Second
		}
		a.log.Warn("模型调用可重试失败，退避后重试", "attempt", i+1, "backoff", backoff, "err", err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("重试 %d 次仍失败: %w", attempts, lastErr)
}

// repeatGuard 拦截「反复调用同一个工具、同一组参数」的死循环。
//
// 实测中模型会连续几十步重复同一个查询，白烧额度。这里给它三次机会，
// 之后直接返回一条警告，逼它换做法或直接给结论。
//
// 注意：并行工具调用时多个 goroutine 会同时进来，必须加锁——
// 之前漏了锁，导致并发读写 map 直接 panic。
type repeatGuard struct {
	mu     sync.Mutex
	counts map[string]int
}

func newRepeatGuard() *repeatGuard {
	return &repeatGuard{counts: map[string]int{}}
}

// hit 记录一次调用，返回 true 表示应当拦截。
func (g *repeatGuard) hit(name, args string) (bool, int) {
	key := name + "\x00" + args
	g.mu.Lock()
	defer g.mu.Unlock()
	g.counts[key]++
	return g.counts[key] > 3, g.counts[key]
}

// execTools 执行一批工具调用。工具错误会被包成文本回馈给模型，不中断会话。
// 返回的第三个值是「被重复调用守卫拦下的次数」。
func (a *Agent) execTools(ctx context.Context, calls []llm.ToolCall, step int, guard *repeatGuard) ([]llm.Message, []ToolRecord, int) {
	out := make([]llm.Message, len(calls))
	records := make([]ToolRecord, len(calls))

	runOne := func(i int, call llm.ToolCall) {
		rec := ToolRecord{Step: step, Name: call.Name, Args: call.Arguments}
		start := time.Now()
		content := a.runTool(ctx, call, &rec, guard)
		rec.Duration = time.Since(start)
		records[i] = rec
		out[i] = llm.Message{
			Role:       llm.RoleTool,
			Content:    content,
			ToolCallID: call.ID,
			Name:       call.Name,
		}
	}

	if a.opts.ParallelTools && len(calls) > 1 {
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func(i int, call llm.ToolCall) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						out[i] = llm.Message{
							Role:       llm.RoleTool,
							ToolCallID: call.ID,
							Name:       call.Name,
							Content:    fmt.Sprintf("[error] 工具 %s 发生 panic: %v", call.Name, r),
						}
						records[i] = ToolRecord{Step: step, Name: call.Name, Args: call.Arguments, Error: fmt.Sprint(r)}
					}
				}()
				runOne(i, call)
			}(i, call)
		}
		wg.Wait()
		return out, records, countBlocked(records)
	}

	for i, call := range calls {
		runOne(i, call)
	}
	return out, records, countBlocked(records)
}

func countBlocked(records []ToolRecord) int {
	n := 0
	for _, r := range records {
		if r.Error == errRepeatBlocked {
			n++
		}
	}
	return n
}

const errRepeatBlocked = "repeat blocked"

// runTool 执行单个工具并产出回传给模型的文本。
func (a *Agent) runTool(ctx context.Context, call llm.ToolCall, rec *ToolRecord, guard *repeatGuard) string {
	tool, ok := a.reg.Get(call.Name)
	if !ok {
		msg := fmt.Sprintf("[error] 没有名为 %q 的工具。可用工具: %s",
			call.Name, strings.Join(a.reg.Names(), ", "))
		rec.Error = "unknown tool"
		return msg
	}

	if guard != nil {
		if blocked, n := guard.hit(call.Name, call.Arguments); blocked {
			rec.Error = errRepeatBlocked
			a.log.Warn("拦截重复工具调用", "tool", call.Name, "times", n)
			return fmt.Sprintf("[error] 你已经用完全相同的参数调用 %s 共 %d 次，没有获得新信息。"+
				"请换一种做法（换参数、换工具），或基于已有信息直接给出结论。", call.Name, n)
		}
	}

	args := json.RawMessage(call.Arguments)
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}

	tctx, cancel := context.WithTimeout(ctx, a.opts.ToolTimeout)
	defer cancel()
	// 给工具一个写结构化元数据的位置（例如 shell 的退出码）。
	meta := tools.Meta{}
	tctx = tools.WithMeta(tctx, meta)

	output, err := tool.Run(tctx, args)
	if len(meta) > 0 {
		rec.Meta = map[string]string(meta)
	}
	if err != nil {
		rec.Error = err.Error()
		a.log.Info("工具返回错误", "tool", call.Name, "err", err)
		return fmt.Sprintf("[error] 工具 %s 执行失败: %s\n请据此调整参数或换一种做法。", call.Name, err)
	}
	output = truncate(output, a.opts.ToolMaxChars)
	rec.Output = output
	a.log.Info("工具执行完成", "tool", call.Name, "bytes", len(output))
	return output
}

// renderPrompt 渲染系统提示词。
func (a *Agent) renderPrompt(name string, vars map[string]string) (string, error) {
	raw, err := a.opts.Prompts.Get(name)
	if err != nil {
		return "", err
	}
	tpl, err := template.New(name).Option("missingkey=zero").Parse(raw)
	if err != nil {
		return "", fmt.Errorf("提示词 %s 模板解析失败: %w", name, err)
	}
	var buf strings.Builder
	if err := tpl.Execute(&buf, vars); err != nil {
		return "", fmt.Errorf("提示词 %s 渲染失败: %w", name, err)
	}
	return buf.String(), nil
}

func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("\n...[工具输出已截断，原始长度 %d 字节]", len(s))
}

// -----------------------------------------------------------------------------
// 子智能体：Agent 实现 tools.Spawner
// -----------------------------------------------------------------------------

// Spawn 派生子智能体处理独立子任务，返回其结论。
func (a *Agent) Spawn(ctx context.Context, task string) (string, error) {
	childReg := tools.NewRegistry()
	for _, name := range a.reg.Names() {
		if name == "spawn_subagent" || name == "background_run" {
			continue // 子智能体不再派生，也不再管理后台任务，避免复杂化
		}
		if t, ok := a.reg.Get(name); ok {
			childReg.Add(t)
		}
	}
	childOpts := a.opts
	childOpts.Name = a.opts.Name + "/sub"
	childOpts.Registry = childReg
	childOpts.MaxSteps = 14
	if a.opts.MaxSteps < childOpts.MaxSteps {
		childOpts.MaxSteps = a.opts.MaxSteps
	}
	childOpts.NativeWebSearch = false

	child, err := New(childOpts)
	if err != nil {
		return "", err
	}
	res, err := child.Run(ctx, Input{
		PromptName: prompts.SubAgentSystem,
		PromptVars: map[string]string{"Task": task},
		User:       task,
	})
	if err != nil {
		return "", err
	}
	if res.Answer == "" {
		return "（子智能体没有给出文字结论）", nil
	}
	return res.Answer, nil
}

// 确保 Agent 实现了 tools.Spawner。
var _ tools.Spawner = (*Agent)(nil)
