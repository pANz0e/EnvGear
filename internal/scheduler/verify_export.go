package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"envgear/internal/config"
	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/prompts"
)

// maxExportRepairs 是「构建复现失败 → 剔除那条命令 → 重建」的最大轮次。
const maxExportRepairs = 3

// VerifyExportPhase 验证导出的 Dockerfile / compose 真的能起来。
//
// 它由验证器负责（而不是导出器自己），因为「能不能跑起来」属于验收判断，
// 不属于产物的生成过程。
//
// 处理「翻译后启动失败」的策略（有界修复）：
//
//  1. 构建失败时，从 docker 输出里定位出错的那条 RUN；
//  2. 把它从 Dockerfile 里剔除后重建——绝大多数情况是「诊断型命令」
//     （例如 worker 当时跑过的 curl 探活）在构建期无法复现；
//  3. 最多修 maxExportRepairs 轮；
//  4. 构建成功后真的起服务，并在导出环境里跑一遍**任务级验收**；
//  5. 只有「能构建 + 能启动 + 验收通过」才算导出验证通过；否则任务停下并报告。
type VerifyExportPhase struct {
	cfg      *config.File
	resolved *config.Resolved
	prompts  *prompts.Loader
	logger   *slog.Logger
}

// Name 返回阶段名。
func (p *VerifyExportPhase) Name() string { return "verify-export" }

// Run 验证导出产物。
func (p *VerifyExportPhase) Run(ctx context.Context, st *RunState) error {
	// 官方部署模式没有可构建的 Dockerfile：产物就是官方 compose 本身，
	// 它已经在真实环境里跑起来并完成了验收。这里如实跳过，不假装验证。
	if st.Plan != nil && st.Plan.Guide.Deploy.IsOfficial() {
		st.Log.Info("官方部署模式：无 Dockerfile 需要验证，交付官方 compose 本身",
			"compose", st.Plan.Guide.Deploy.ComposeFile)
		return nil
	}
	if st.Export == nil || st.Export.ComposeFile == "" {
		st.Log.Info("没有导出产物，跳过导出验证")
		return nil
	}
	if st.Control == nil {
		return fmt.Errorf("控制面未初始化，无法验证导出产物")
	}

	res := st.Export
	// 官方资产模式没有可构建的 Dockerfile：产物就是官方 compose 本身，
	// 它已经在真实环境里跑过一次并完成了验收。这里如实跳过，不假装验证。
	if st.Plan != nil && st.Plan.Guide.Deploy.IsOfficial() {
		st.Log.Info("官方部署模式：无 Dockerfile 需要验证，交付官方 compose 本身",
			"compose", st.Plan.Guide.Deploy.ComposeFile)
		res.Verified = true
		return nil
	}
	project := projectName(st.Task.ID) + "-export"
	composeFile := res.ComposeFile
	drop := map[string]map[string]bool{} // 容器 → 被剔除的命令

	tolerant := false
	for attempt := 1; attempt <= maxExportRepairs+2; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		// 重建 Dockerfile（带已剔除集合 / 容错标记）。
		for _, plan := range res.Plans {
			dir := filepath.Join(res.Dir, safeName(plan.Container))
			if err := writeText(filepath.Join(dir, "Dockerfile"),
				renderDockerfile(plan, drop[plan.Container], tolerant)); err != nil {
				return err
			}
		}

		st.Log.Info("构建并启动导出产物", "attempt", attempt, "tolerant", tolerant, "compose", composeFile)
		out, err := st.Control.BuildAndUp(ctx, project, composeFile)
		res.BuildLog = out
		buildLogGlobal = out
		_ = writeText(filepath.Join(res.Dir, "verify", "build.log"), out)
		if err != nil {
			res.Started = false
			cmd, containerName, found := findFailingRun(out, res.Plans)

			// 逐个剔除在「上下文很大」时非常贵（medusa 每轮 20 分钟以上），
			// 所以剔除预算用完后切到**容错重建**：一次把所有失败的构建命令
			// 都当成可忽略，先把镜像做出来，再由验收判断它到底能不能用。
			if tolerant {
				res.Failure = fmt.Sprintf("容错重建仍然失败：%s", exportFailureSummary(out))
				_ = writeExportReadme(res.Dir, st, res)
				return fmt.Errorf("导出验证失败：%s", res.Failure)
			}
			if !found || attempt >= maxExportRepairs {
				tolerant = true
				res.Tolerant = true
				st.Log.Warn("逐个剔除代价过高，改为容错重建：构建命令失败不再中断镜像构建",
					"attempt", attempt)
				continue
			}
			if drop[containerName] == nil {
				drop[containerName] = map[string]bool{}
			}
			drop[containerName][cmd] = true
			if plan := planOf(res.Plans, containerName); plan != nil {
				plan.Dropped = append(plan.Dropped, cmd)
			}
			st.Log.Warn("剔除构建期无法复现的命令后重建",
				"container", containerName, "command", oneLine(cmd, 160))
			continue
		}

		res.Started = true
		if !p.waitExportedRunning(ctx, st, res) {
			res.Failure = "导出产物启动后容器未保持运行（很可能是 CMD 不对）"
			_ = writeExportReadme(res.Dir, st, res)
			return fmt.Errorf("导出验证失败：%s", res.Failure)
		}

		// 在**导出环境**里跑一遍任务级验收：这才是「翻译正确」的证明。
		checks := p.runAcceptanceOnExport(ctx, st, res)
		res.Checks = checks
		if len(checks) > 0 && checks[0].Passed {
			res.Verified = true
			res.Failure = ""
			_ = writeExportReadme(res.Dir, st, res)
			st.Log.Info("导出验证通过：能构建、能启动、验收在导出环境里同样通过",
				"dir", res.Dir)
			// 验证用的那套容器只是「一次性验收台」，验完就撤，
			// 只保留导出产物文件与运行期环境（用户要的那套）。
			if err := st.Control.DownFile(ctx, project, composeFile); err != nil {
				st.Log.Warn("回收导出验证容器失败（可手动 compose down）", "err", err)
			} else {
				st.Log.Info("导出验证容器已回收，产物保留在导出目录", "dir", res.Dir)
			}
			return nil
		}

		res.Failure = "导出产物能启动，但任务级验收在导出环境里未通过"
		if len(checks) > 0 {
			res.Failure += "：" + checks[0].Reason
		}
		_ = writeExportReadme(res.Dir, st, res)
		return fmt.Errorf("导出验证失败：%s", res.Failure)
	}
	return fmt.Errorf("导出验证失败：修复轮次用尽")
}

// waitExportedRunning 等待导出产物「跑起来」。
//
// 注意「跑起来」不等于「一直在跑」：CVE 这类环境的容器是**一次性**的
// （触发 PoC 然后正常退出，退出码 0）。所以判定规则是：
//   - 容器在跑 → 通过；
//   - 容器已退出且退出码 0 → 也算通过（它已经完成了自己的使命）；
//   - 容器已退出但退出码非 0 → 失败（这才是「起不来」）。
func (p *VerifyExportPhase) waitExportedRunning(ctx context.Context, st *RunState, res *ExportResult) bool {
	names := make([]string, 0, len(res.Plans))
	for _, plan := range res.Plans {
		names = append(names, exportContainerName(st, plan.Container))
	}

	deadline := time.Now().Add(120 * time.Second)
	for {
		allOK := true
		for _, n := range names {
			if running, err := st.Control.Running(ctx, n); err == nil && running {
				continue
			}
			// 没在跑：看它是不是「干净地跑完了」。
			if code, ok := st.Control.ExitCode(ctx, n); ok && code == 0 {
				st.Log.Info("导出容器已一次性跑完（退出码 0）", "container", n)
				continue
			}
			allOK = false
		}
		if allOK {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return false
		}
	}
}

// runAcceptanceOnExport 在导出环境里跑任务级验收。
func (p *VerifyExportPhase) runAcceptanceOnExport(ctx context.Context, st *RunState,
	res *ExportResult) []contracts.ProbeResult {

	if st.Plan == nil {
		return nil
	}
	acc := st.Plan.Guide.Acceptance
	if strings.TrimSpace(acc.Cmd) == "" || acc.RunIn == "" {
		return nil
	}

	target := exportContainerName(st, acc.RunIn)
	probe := contracts.Probe{Cmd: acc.Cmd, Expect: acc.Expect}
	dir := filepath.Join(res.Dir, "verify", "acceptance")

	// 导出环境刚起来时服务往往还没开始监听（medusa 要 ~60 秒）。
	// 这里做有界的「等待就绪」重试：容器在跑但验收不过就继续等，
	// 而不是立刻判失败。
	deadline := time.Now().Add(exportReadyWait)
	var last []contracts.ProbeResult
	for {
		var ok bool
		ok, last = runProbeSetOn(ctx, st, target, "export:"+acc.RunIn,
			[]contracts.Probe{probe}, dir, probeTimeout(st))
		if ok {
			return last
		}
		if time.Now().After(deadline) {
			return last
		}
		st.Log.Info("导出环境尚未就绪，稍后重试验收",
			"cmd", oneLine(acc.Cmd, 120), "reason", oneLine(probeSummary(last), 120))
		select {
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
			return last
		}
	}
}

// exportReadyWait 是「等导出环境就绪」的上限。
const exportReadyWait = 4 * time.Minute

// exportContainerName 是导出产物里容器实际使用的名字。
//
// 带 -export- 前缀是为了和运行期容器（<project>-<name>）区分开，
// 避免同一个任务的两套环境互相干扰。
func exportContainerName(st *RunState, logical string) string {
	project := "envgear"
	if st != nil && st.Task != nil && st.Task.ID != "" {
		project = projectName(st.Task.ID)
	}
	return project + "-export-" + logical
}

// reBuildStep 匹配 buildkit 的两类输出行：
//
//	#11 [app  7/12] RUN set +e ...
//	 > [app  7/12] RUN set +e ...
var reBuildStep = regexp.MustCompile(`(?m)^\s*(?:#\d+\s+|>\s*)?\[([^\]]+)\]\s+RUN\s+(.+)$`)

// findFailingRun 从 docker 构建输出里定位失败的那条 RUN。
//
// 返回（命令文本, 容器名, 是否找到）。分三层尝试，越往后越宽松：
//
//  1. 严格：buildkit 的 `#N [stage x/y] RUN <cmd>` 行，取最后一条；
//  2. 失败摘要：`process "sh -lc <script>" did not complete successfully`
//     —— 多行/heredoc 命令走 exec 形式时，只有这条消息带脚本本体；
//  3. 兜底：日志里任何一条 `RUN ...` 行。
//
// 早先的版本在第 1 层没匹配到就直接返回失败，导致 heredoc 类命令永远无法被定位，
// 修复循环空转到上限（实测踩过）。
func findFailingRun(buildLog string, plans []*imagePlan) (string, string, bool) {
	buildLogGlobal = buildLog

	// 第 1 层：严格的 buildkit 步骤行。
	if matches := reBuildStep.FindAllStringSubmatch(buildLog, -1); len(matches) > 0 {
		last := matches[len(matches)-1]
		stageField := strings.TrimSpace(last[1])
		cmd := strings.TrimSpace(last[2])
		containerName := stageField
		if i := strings.IndexByte(stageField, ' '); i > 0 {
			containerName = stageField[:i]
		}
		if c, name, ok := matchRunCommand(cmd, containerName, plans, false); ok {
			return c, name, true
		}
	}

	// 第 2 层：失败摘要里的脚本本体。
	if m := reProcessScript.FindStringSubmatch(buildLog); len(m) == 2 {
		script := strings.ReplaceAll(m[1], `\n`, "\n")
		if c, name, ok := matchRunCommand(script, "", plans, false); ok {
			return c, name, true
		}
	}

	// 第 3 层：任何一条 RUN 行，从后往前找。
	lines := reAnyRunLine.FindAllStringSubmatch(buildLog, -1)
	for i := len(lines) - 1; i >= 0; i-- {
		if c, name, ok := matchRunCommand(strings.TrimSpace(lines[i][1]), "", plans, false); ok {
			return c, name, true
		}
	}
	return "", "", false
}

// matchRunCommand 用规范化后的前缀匹配，把 docker 回显的命令对回配方里的原始命令。
func matchRunCommand(cmd, containerName string, plans []*imagePlan, allowFallback bool) (string, string, bool) {
	want := normalizeCommand(cmd)
	if want == "" {
		return "", "", false
	}

	// 先在同一容器里找，再退化为全局找。
	for _, pass := range []bool{true, false} {
		for _, plan := range plans {
			if pass && plan.Container != containerName {
				continue
			}
			for _, c := range plan.RunLines {
				got := normalizeCommand(c)
				if got == want || strings.HasPrefix(got, want) || strings.HasPrefix(want, got) {
					return c, plan.Container, true
				}
			}
		}
	}

	// 兜底一：docker 的报错摘要里直接带脚本，最可靠。
	// 形如：process "sh -lc <script>" did not complete successfully
	if allowFallback {
		if m := reProcessScript.FindStringSubmatch(buildLogGlobal); len(m) == 2 {
			script := strings.ReplaceAll(m[1], `\n`, "\n")
			if c, name, ok := matchRunCommand(script, containerName, plans, false); ok {
				return c, name, true
			}
		}
		// 兜底二：扫所有 RUN 行（含 `[stage n/m]` 前缀形式），取最后一条能对上的。
		lines := reAnyRunLine.FindAllStringSubmatch(buildLogGlobal, -1)
		for i := len(lines) - 1; i >= 0; i-- {
			if c, name, ok := matchRunCommand(strings.TrimSpace(lines[i][1]), containerName, plans, false); ok {
				return c, name, true
			}
		}
	}
	return "", "", false
}

// reAnyRunLine 兜底匹配：日志里任何一条 RUN 行（可能带 `[stage x/y]` 前缀）。
var reAnyRunLine = regexp.MustCompile("(?m)^\\s*(?:#\\d+\\s+|>\\s*)?(?:\\[[^\\]]*\\]\\s*)?RUN\\s+(.+)$")

// reProcessScript 从 docker 的失败摘要里抠出脚本本体。
var reProcessScript = regexp.MustCompile(`(?s)process "sh -lc (.*?)" did not complete successfully`)

// buildLogGlobal 仅用于兜底匹配时访问原始日志。
var buildLogGlobal string

// normalizeCommand 把命令规范成可比较的形式。
//
// 需要处理两种 docker 回显：
//   - 反斜杠续行的命令会被拼成一行；
//   - exec 形式（多行/heredoc 命令走 JSON 形式），回显是 ["sh","-lc","..."]。
func normalizeCommand(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		var argv []string
		if err := json.Unmarshal([]byte(s), &argv); err == nil && len(argv) > 0 {
			s = argv[len(argv)-1]
		}
	}
	s = strings.ReplaceAll(s, "\\\n", " ")
	s = strings.ReplaceAll(s, "\\", " ")
	return strings.Join(strings.Fields(s), " ")
}

// exportFailureSummary 从构建日志里挑出真正说明问题的那几行。
//
// docker 的输出开头常有一条无害的 `http2: server: error reading preface ...`
// 噪声，直接截前 N 个字符会把噪声当成原因，所以优先找 ERROR / failed to solve。
func exportFailureSummary(buildLog string) string {
	var picked []string
	for _, ln := range strings.Split(buildLog, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if strings.Contains(t, "ERROR") || strings.HasPrefix(t, "failed to solve") ||
			strings.HasPrefix(t, "Error response") {
			picked = append(picked, t)
		}
	}
	if len(picked) > 0 {
		return clipExport(strings.Join(picked, " | "), 1500)
	}
	lines := strings.Split(strings.TrimSpace(buildLog), "\n")
	if len(lines) > 12 {
		lines = lines[len(lines)-12:]
	}
	return clipExport(strings.Join(lines, "\n"), 1500)
}

func planOf(plans []*imagePlan, container string) *imagePlan {
	for _, p := range plans {
		if p.Container == container {
			return p
		}
	}
	return nil
}

func clipExport(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// 编译期检查：导出的端口语法与容器包保持一致。
var _ = container.PortSpec
var _ = os.Stat
