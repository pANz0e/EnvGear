package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"envgear/internal/agent"
	"envgear/internal/config"
	"envgear/internal/contracts"
	"envgear/internal/llmlog"
	"envgear/internal/prompts"
)

// AcceptanceState 是任务级验收的判定结果（四态）。
//
// 这是全系统唯一「任务是否完成」的信号。stage 探针全过只代表**环境可能可用**，
// 不代表任务达成——这两件事必须分开。
type AcceptanceState string

const (
	// AcceptancePass 任务达成。
	AcceptancePass AcceptanceState = "pass"
	// AcceptanceFail 环境不达标：命令跑通了，但断言不满足。
	AcceptanceFail AcceptanceState = "fail"
	// AcceptanceInvalid 验收标准本身有问题（命令不可执行 / PoC 无效等）。
	AcceptanceInvalid AcceptanceState = "invalid"
	// AcceptanceInconclusive 无法判定（超时、容器不在跑、输出无法解读）。
	AcceptanceInconclusive AcceptanceState = "inconclusive"
	// AcceptanceSkipped 环境都没建成，没资格跑验收。
	AcceptanceSkipped AcceptanceState = "skipped"
)

// AcceptanceResult 是一次任务级验收的完整结果。
type AcceptanceResult struct {
	State  AcceptanceState
	Reason string

	Kind   string
	RunIn  string
	Cmd    string
	Expect contracts.Expect

	Probes []contracts.ProbeResult
	// Diagnosis 是可选的 LLM 归因（只写进报告，不改变 State）。
	Diagnosis string
	// EvidenceDir 是这次验收的证据目录。
	EvidenceDir string
}

// Passed 判断验收是否通过。
func (r *AcceptanceResult) Passed() bool { return r != nil && r.State == AcceptancePass }

// VerifyPhase 是任务级验收阶段。
//
// 职责边界（很重要）：
//   - 它**判定**任务是否达成，不修环境、不改计划；
//   - 四态判定是**纯代码**（退出码 / 超时 / 断言），保证可复现；
//   - LLM 只在非通过时给一段归因说明，写进报告，**不参与判定**。
type VerifyPhase struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
	logger   *slog.Logger
}

// Name 返回阶段名。
func (v *VerifyPhase) Name() string { return "verify" }

// Run 执行任务级验收。
func (v *VerifyPhase) Run(ctx context.Context, st *RunState) error {
	if st.Plan == nil {
		return fmt.Errorf("没有计划，无法验收")
	}
	if st.Plan.Decision == "need_info" {
		st.Log.Warn("计划要求补充信息，跳过验收")
		return nil
	}

	// 官方部署模式没有 worker 里程碑，图的「全部通过」由执行阶段统一标记为 skipped，
	// 所以这里用「没有失败节点」来判断环境是否建成。
	if st.Graph == nil || !st.Graph.AllPassed() {
		st.Acceptance = &AcceptanceResult{
			State:  AcceptanceSkipped,
			Reason: "环境未建成（存在未通过的里程碑），没有执行任务级验收",
		}
		st.Log.Warn("环境未建成，跳过任务级验收")
		return nil
	}

	acc := st.Plan.Guide.Acceptance
	res := v.runOnce(ctx, st, acc)

	// 不确定的结论重跑一次（验收命令应当是幂等的）。
	if res.State == AcceptanceInconclusive {
		st.Log.Warn("验收结论不确定，重跑一次", "reason", res.Reason)
		res = v.runOnce(ctx, st, acc)
	}

	// 非通过时给一段归因说明（只影响报告，不改变四态）。
	if res.State != AcceptancePass && v.diagnosisEnabled() {
		res.Diagnosis = v.diagnose(ctx, st, res)
	}

	// L2：仓库自带的测试（官方部署模式下由 deploy.test_cmd 给出）。
	// 它比「服务活着」更能证明项目的代码真的在工作；没有就跳过，不做假。
	if res.State == AcceptancePass {
		if err := v.runProjectTests(ctx, st); err != nil {
			res.State = AcceptanceFail
			res.Reason = err.Error()
		}
	}

	st.Acceptance = res
	v.writeEvidence(st, res)

	st.Log.Info("任务级验收完成", "state", string(res.State), "reason", oneLine(res.Reason, 200))

	switch res.State {
	case AcceptancePass:
		return nil
	case AcceptanceFail:
		return fmt.Errorf("任务级验收未通过（环境未达成目标）：%s", res.Reason)
	case AcceptanceInvalid:
		return fmt.Errorf("任务级验收无效（验收标准本身有问题，不是环境问题）：%s", res.Reason)
	case AcceptanceInconclusive:
		return fmt.Errorf("任务级验收无法判定：%s", res.Reason)
	default:
		return fmt.Errorf("任务级验收状态异常: %s", res.State)
	}
}

// runProjectTests 跑仓库自带的测试命令（L2 验收）。
//
// 只在计划显式给出 deploy.test_cmd 时执行：很多仓库没有测试、或者测试需要
// 一整套外部依赖，硬套会制造假失败。测试跑不完一律判失败，绝不能当通过。
func (v *VerifyPhase) runProjectTests(ctx context.Context, st *RunState) error {
	d := st.Plan.Guide.Deploy
	if strings.TrimSpace(d.TestCmd) == "" {
		return nil
	}
	runIn := d.TestRunIn
	if runIn == "" {
		runIn = st.Plan.Guide.Acceptance.RunIn
	}
	timeout := time.Duration(d.TestTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}

	st.Log.Info("执行仓库自带测试（L2 验收）",
		"cmd", oneLine(d.TestCmd, 160), "run_in", runIn, "timeout", timeout)

	probe := contracts.Probe{
		Cmd:    d.TestCmd,
		Expect: contracts.Expect{ExitCode: intPtr(0)},
	}
	probe.Expect = contracts.Expect{ExitCode: intPtr(0)}
	dir := filepath.Join(st.OutDir, "evidence", "acceptance", "project-tests")
	// 第一个参数是**实际容器名**：runProbeSetOn 不做逻辑名解析。
	ok, results := runProbeSetOn(ctx, st, st.ResolveTarget(runIn), "acceptance:tests",
		[]contracts.Probe{probe}, dir, timeout)
	if ok {
		st.Log.Info("仓库自带测试通过")
		return nil
	}
	return fmt.Errorf("仓库自带测试未通过: %s", oneLine(probeSummary(results), 300))
}

// runOnce 跑一次验收并给出四态判定。
func (v *VerifyPhase) runOnce(ctx context.Context, st *RunState, acc contracts.Acceptance) *AcceptanceResult {
	res := &AcceptanceResult{
		Kind:   acc.Kind,
		RunIn:  acc.RunIn,
		Cmd:    acc.Cmd,
		Expect: acc.Expect,
	}
	res.EvidenceDir = filepath.Join(st.OutDir, "evidence", "_acceptance")

	if strings.TrimSpace(acc.Cmd) == "" {
		res.State = AcceptanceInvalid
		res.Reason = "验收命令为空"
		return res
	}

	probe := contracts.Probe{Cmd: acc.Cmd, Expect: acc.Expect}
	ok, results := runProbeSet(ctx, st, acc.RunIn, []contracts.Probe{probe}, res.EvidenceDir, probeTimeout(st))
	res.Probes = results

	if len(results) == 0 {
		res.State = AcceptanceInconclusive
		res.Reason = "没有拿到验收执行结果（执行器未返回）"
		return res
	}

	r := results[0]
	switch {
	case ok:
		res.State = AcceptancePass
		res.Reason = "验收断言全部满足"
	case r.ExecError:
		// 命令根本没跑起来（容器不在 / 执行器故障）：无法判定任务成败。
		res.State = AcceptanceInconclusive
		res.Reason = "验收命令未能执行: " + oneLine(r.Reason, 200)
	case r.TimedOut:
		res.State = AcceptanceInconclusive
		res.Reason = fmt.Sprintf("验收命令超时（>%s）", probeTimeout(st))
	case r.ExitCode == 126 || r.ExitCode == 127:
		// 程序不存在或不可执行：这是**验收命令写错了**，不是环境不达标。
		res.State = AcceptanceInvalid
		res.Reason = fmt.Sprintf("验收命令无法执行（退出码 %d），说明验收标准本身有问题：%s",
			r.ExitCode, oneLine(r.Reason, 200))
	default:
		res.State = AcceptanceFail
		res.Reason = r.Reason
	}
	return res
}

// diagnosisEnabled 判断是否允许在验收未通过时调一次 LLM 做归因。
func (v *VerifyPhase) diagnosisEnabled() bool {
	if v.cfg == nil {
		return false
	}
	return v.cfg.Tools.Runtime.VerifyDiagnosisEnabled()
}

// diagnose 让模型基于「已被内核判定过的事实」写一段归因说明。
//
// 它**没有工具**，只能看到我们给的证据文本，所以不可能改动环境，
// 也不可能改变四态结论。
func (v *VerifyPhase) diagnose(ctx context.Context, st *RunState, res *AcceptanceResult) string {
	if v.resolved == nil || v.prompts == nil {
		return ""
	}

	var observed strings.Builder
	for _, p := range res.Probes {
		fmt.Fprintf(&observed, "- 命令：`%s`\n  期望：%s\n  实测退出码：%d，是否超时：%v\n  判定理由：%s\n",
			p.Cmd, expectText(res.Expect), p.ExitCode, p.TimedOut, p.Reason)
		if p.Observed != "" {
			fmt.Fprintf(&observed, "  实测输出（截断）：%s\n", oneLine(p.Observed, 800))
		}
	}

	var stageState strings.Builder
	if st.Graph != nil {
		for _, n := range st.Graph.Nodes() {
			fmt.Fprintf(&stageState, "- %s（%s）：%s\n", n.Stage.ID, n.Stage.Container, n.State)
		}
	}

	ag, err := agent.New(agent.Options{
		Name:           "verify/diagnose",
		Client:         llmlog.Wrap(newLLMClient(v.cfg, v.resolved), st.LLMLog, "verify/diagnose"),
		Prompts:        v.prompts,
		Registry:       nil,
		MaxSteps:       1,
		MaxContextChar: v.cfg.ContextCharsFor(v.resolved.Provider),
		KeepRecent:     v.cfg.Agent.KeepRecentMsgs,
		MaxRetries:     v.cfg.Agent.RetriesValue(),
		ToolTimeout:    time.Minute,
		ToolMaxChars:   v.cfg.Agent.ToolOutputMaxChar,
		ParallelTools:  false,
		Temperature:    floatPtr(v.cfg.Agent.TemperatureValue()),
		MaxWallClock:   2 * time.Minute,
		Logger:         st.Log,
	})
	if err != nil {
		st.Log.Warn("创建归因智能体失败", "err", err)
		return ""
	}

	answer, err := ag.Run(ctx, agent.Input{
		PromptName: prompts.VerifyDiagnose,
		PromptVars: map[string]string{
			"State":      string(res.State),
			"Reason":     res.Reason,
			"Kind":       res.Kind,
			"RunIn":      res.RunIn,
			"Cmd":        res.Cmd,
			"Observed":   observed.String(),
			"StageState": stageState.String(),
			"TaskKind":   st.Plan.Guide.Task.Kind,
			"TaskID":     st.Plan.Guide.Task.ID,
		},
		User: "请给出归因说明。",
	})
	if err != nil {
		st.Log.Warn("归因调用失败", "err", err)
		return ""
	}
	return strings.TrimSpace(answer.Answer)
}

// writeEvidence 把验收结果落盘。
func (v *VerifyPhase) writeEvidence(st *RunState, res *AcceptanceResult) {
	dir := res.EvidenceDir
	var b strings.Builder
	fmt.Fprintf(&b, "# 任务级验收\n\n")
	fmt.Fprintf(&b, "- 状态：**%s**\n", res.State)
	fmt.Fprintf(&b, "- 理由：%s\n", res.Reason)
	fmt.Fprintf(&b, "- 类型：%s\n", res.Kind)
	fmt.Fprintf(&b, "- 执行位置：%s\n", res.RunIn)
	fmt.Fprintf(&b, "- 命令：`%s`\n", res.Cmd)
	fmt.Fprintf(&b, "- 期望：%s\n", expectText(res.Expect))
	b.WriteString("\n## 逐条实测\n\n")
	for _, p := range res.Probes {
		state := "通过"
		if !p.Passed {
			state = "未通过"
		}
		fmt.Fprintf(&b, "- `%s` → %s（退出码 %d，超时 %v）\n", p.Cmd, state, p.ExitCode, p.TimedOut)
		if p.Reason != "" {
			fmt.Fprintf(&b, "  - 判定：%s\n", p.Reason)
		}
		if p.Observed != "" {
			fmt.Fprintf(&b, "  - 实测输出：%s\n", oneLine(p.Observed, 500))
		}
	}
	if res.Diagnosis != "" {
		b.WriteString("\n## 归因说明（模型给出，仅供参考，不改变判定）\n\n")
		b.WriteString(res.Diagnosis)
		b.WriteString("\n")
	}
	_ = writeText(filepath.Join(dir, "acceptance.md"), b.String())
}
