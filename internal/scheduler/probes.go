package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"envgear/internal/contracts"
	"envgear/internal/exec"
)

// probeTimeout 返回单条探针的超时。
//
// 探针应当很快，所以它有自己的短超时，不与 worker 干活的超时共用——
// 否则「探针卡住」会被误报成「整个 stage 超时」，归因就错了。
func probeTimeout(st *RunState) time.Duration {
	sec := 60
	if st != nil && st.cfg != nil && st.cfg.Tools.Runtime.ProbeTimeoutSec > 0 {
		sec = st.cfg.Tools.Runtime.ProbeTimeoutSec
	}
	return time.Duration(sec) * time.Second
}

// runProbeSet 串行执行一组探针，返回「是否全部通过」与逐条结果。
//
// soft 探针失败只记警告，不影响整体判定——这是「只告警不阻塞」的落点。
func runProbeSet(ctx context.Context, st *RunState, target string, probes []contracts.Probe,
	outDir string, timeout time.Duration) (bool, []contracts.ProbeResult) {
	return runProbeSetOn(ctx, st, st.ResolveTarget(target), target, probes, outDir, timeout)
}

// runProbeSetOn 在**指定的实际容器名**上跑探针，绕过「逻辑名 → 实际容器名」映射。
//
// 导出验证要用它：导出产物里的容器名与运行期容器名不是同一个。
func runProbeSetOn(ctx context.Context, st *RunState, actualContainer, label string,
	probes []contracts.Probe, outDir string, timeout time.Duration) (bool, []contracts.ProbeResult) {

	results := make([]contracts.ProbeResult, 0, len(probes))
	allPassed := true

	for i, p := range probes {
		dir := ""
		if st == nil || st.keepEvidence() {
			dir = filepath.Join(outDir, fmt.Sprintf("probe-%02d", i+1))
		}
		pr := contracts.ProbeResult{Cmd: p.Cmd, Soft: p.Soft}

		if strings.TrimSpace(p.Cmd) == "" {
			pr.Passed = false
			pr.Reason = "探针命令为空"
		} else {
			res, err := st.Runner.Run(ctx, exec.Spec{
				Target:  actualContainer,
				Cmd:     p.Cmd,
				Timeout: timeout,
				OutDir:  dir,
			})
			pr.ExitCode = res.ExitCode
			pr.TimedOut = res.TimedOut
			pr.Duration = res.Duration
			pr.Observed = res.Summary
			pr.Evidence = res.StdoutPath

			if err != nil {
				pr.Passed = false
				pr.ExecError = true
				pr.Reason = "执行失败: " + err.Error()
			} else {
				ok, reason := exec.Eval(p.Expect, res)
				pr.Passed = ok
				pr.Reason = reason
			}
		}

		if !pr.Passed && !pr.Soft {
			allPassed = false
		}
		if dir != "" {
			writeProbeRecord(dir, pr, st)
		}
		results = append(results, pr)

		if st != nil && st.Log != nil {
			if pr.Passed {
				st.Log.Info("探针通过", "target", label, "cmd", p.Cmd)
			} else if pr.Soft {
				st.Log.Warn("探针未通过（soft，不阻塞）", "target", label, "cmd", p.Cmd, "reason", pr.Reason)
			} else {
				st.Log.Warn("探针失败", "target", label, "cmd", p.Cmd, "reason", pr.Reason)
			}
		}
	}
	return allPassed, results
}

// writeProbeRecord 把探针的判定结果落盘，供分析器与报告使用。
func writeProbeRecord(dir string, pr contracts.ProbeResult, st *RunState) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	raw, err := json.MarshalIndent(pr, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "result.json"), raw, 0o644)
}

// probeSummary 把失败探针渲染成一段可读文本（用于错误信息与重试提示）。
func probeSummary(results []contracts.ProbeResult) string {
	var b strings.Builder
	for _, r := range results {
		if r.Passed {
			continue
		}
		soft := ""
		if r.Soft {
			soft = "（仅告警）"
		}
		fmt.Fprintf(&b, "  - %s → %s%s\n", r.Cmd, r.Reason, soft)
		if r.Evidence != "" {
			fmt.Fprintf(&b, "    完整输出: %s\n", r.Evidence)
		}
	}
	if b.Len() == 0 {
		return "  （没有失败项）\n"
	}
	return b.String()
}
