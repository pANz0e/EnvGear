package scheduler

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"envgear/internal/contracts"
)

// reTaskNumber 从任务描述里找「task-0103」这种题号。
//
// 运行标识通常是 task-20261201-113126，不是判分器认的 task-0103。
// 比赛交付目录必须用题号；优先用配置覆盖，其次从原始输入/计划里提取。
var reTaskNumber = regexp.MustCompile(`task-\d{4}`)

// competitionDelivery 判断这次运行是否按比赛形态交付：
// 启用比赛 + CVE 复现 + 单容器。只有这种形态才用 assets/ 前缀、无网构建与 answer.zip。
func competitionDelivery(st *RunState) bool {
	if st == nil || st.cfg == nil || !st.cfg.Competition.EnabledValue() || st.Plan == nil {
		return false
	}
	return st.Plan.Guide.Task.Kind == "cve_repro" && len(st.Plan.Guide.Containers) == 1
}

// TryWriteAnswerPackage 是比赛打包的「安全入口」：
// 只有启用了比赛、计划是 CVE 复现、且导出是单容器时才真正打包。
// 其它任务（项目运行、多容器）只记一条日志，不因为「不适合比赛交付」而让任务失败。
func TryWriteAnswerPackage(st *RunState) error {
	if st == nil || st.cfg == nil || !st.cfg.Competition.EnabledValue() {
		return nil
	}
	if st.Plan == nil || st.Export == nil {
		return nil
	}
	if st.Plan.Guide.Task.Kind != "cve_repro" {
		if st.Log != nil {
			st.Log.Info("比赛打包跳过：当前不是 CVE 复现任务", "kind", st.Plan.Guide.Task.Kind)
		}
		return nil
	}
	if !st.Export.Single {
		if st.Log != nil {
			st.Log.Warn("比赛打包跳过：当前导出是多容器；比赛要求单容器增量 Dockerfile",
				"containers", len(st.Export.Plans))
		}
		return nil
	}
	return WriteAnswerPackage(st)
}

// WriteAnswerPackage 按比赛要求生成 answer/ 与 answer.zip。
//
// 目录结构：
//
//	answer/
//	  task-XXXX/
//	    environment/Dockerfile
//	    environment/assets/...
//	    trace/...
//	    notes.md
//	answer.zip          （根目录直接平铺 task-XXXX/）
func WriteAnswerPackage(st *RunState) error {
	if st == nil || st.Plan == nil || st.Export == nil {
		return fmt.Errorf("缺少计划或导出产物，无法打包")
	}
	if !st.Export.Single {
		return fmt.Errorf("比赛交付要求单容器，当前导出有 %d 个容器", len(st.Export.Plans))
	}
	taskID := answerTaskID(st)
	answerRoot := filepath.Join(st.OutDir, st.cfg.Competition.AnswerDirValue())
	taskDir := filepath.Join(answerRoot, taskID)
	if err := os.RemoveAll(taskDir); err != nil {
		return err
	}
	envDir := filepath.Join(taskDir, "environment")
	if err := os.MkdirAll(envDir, 0o755); err != nil {
		return err
	}

	// 1) 环境：Dockerfile + assets
	srcDockerfile := filepath.Join(st.Export.Dir, "Dockerfile")
	if _, err := os.Stat(srcDockerfile); err != nil {
		return fmt.Errorf("导出目录里没有 Dockerfile: %w", err)
	}
	if err := copyFile(srcDockerfile, filepath.Join(envDir, "Dockerfile")); err != nil {
		return err
	}
	srcAssets := filepath.Join(st.Export.Dir, "assets")
	if _, err := os.Stat(srcAssets); err == nil {
		if err := copyTree(srcAssets, filepath.Join(envDir, "assets")); err != nil {
			return err
		}
	}

	// 2) trace：调度器、规划器、执行者、模型调用与证据
	traceDir := filepath.Join(taskDir, "trace")
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"scheduler", "planner", "workers", "llm"} {
		src := filepath.Join(st.OutDir, name)
		if _, err := os.Stat(src); err == nil {
			if err := copyTree(src, filepath.Join(traceDir, name)); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"evidence", "workspace"} {
		src := filepath.Join(st.OutDir, name)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		// workspace 只保留用户提供的物料清单，不整份复制大源码。
		if name == "workspace" {
			continue
		}
		if err := copyTree(src, filepath.Join(traceDir, name)); err != nil {
			return err
		}
	}
	for _, name := range []string{"plan.json", "plan.yaml", "summary.md", "USAGE.md",
		"state.json", "recipe.jsonl", "run.log", "input.json"} {
		src := filepath.Join(st.OutDir, name)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := copyFile(src, filepath.Join(traceDir, name)); err != nil {
			return err
		}
	}

	// 3) notes.md
	if err := writeAnswerNotes(st, taskDir); err != nil {
		return err
	}

	// 4) answer.zip
	st.Export.AnswerDir = answerRoot
	if st.cfg.Competition.ZipEnabled() {
		zipPath := filepath.Join(st.OutDir, "answer.zip")
		if err := zipDir(answerRoot, zipPath); err != nil {
			return err
		}
		st.Export.AnswerZip = zipPath
	}
	if st.Log != nil {
		st.Log.Info("比赛交付包已生成", "dir", taskDir, "zip", st.Export.AnswerZip)
	}
	return nil
}

// answerTaskID 决定交付目录名（必须是 task-XXXX）。
func answerTaskID(st *RunState) string {
	if st.cfg != nil && strings.TrimSpace(st.cfg.Competition.TaskID) != "" {
		return strings.TrimSpace(st.cfg.Competition.TaskID)
	}
	for _, s := range []string{
		st.Task.RawInput,
		st.Plan.Guide.Task.Summary,
		st.Plan.Guide.Task.ID,
	} {
		if m := findTaskNumber(s); m != "" {
			return m
		}
	}
	if id := strings.TrimSpace(st.Plan.Guide.Task.ID); id != "" {
		return id
	}
	return st.Task.ID
}

// findTaskNumber 找形如 task-0103 的题号，排除 task-20261201 这种时间戳。
func findTaskNumber(s string) string {
	for _, loc := range reTaskNumber.FindAllStringIndex(s, -1) {
		end := loc[1]
		if end < len(s) && s[end] >= '0' && s[end] <= '9' {
			continue
		}
		return s[loc[0]:loc[1]]
	}
	return ""
}

// writeAnswerNotes 写 notes.md：诊断结论、改动清单、验证方式。
func writeAnswerNotes(st *RunState, taskDir string) error {
	g := &st.Plan.Guide
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", answerTaskID(st))
	fmt.Fprintf(&b, "## 目标\n\n%s\n\n", strings.TrimSpace(g.Task.Summary))
	if g.Task.CVE != nil {
		fmt.Fprintf(&b, "- 漏洞：%s（%s %s）\n", g.Task.CVE.ID, g.Task.CVE.Component, g.Task.CVE.VulnerableVersion)
		if g.Task.CVE.TriggerPrecondition != "" {
			fmt.Fprintf(&b, "- 触发前提：%s\n", g.Task.CVE.TriggerPrecondition)
		}
	}
	if len(g.Task.FrozenPaths) > 0 {
		fmt.Fprintf(&b, "- 冻结路径：%s（未改动）\n", strings.Join(g.Task.FrozenPaths, "、"))
	}
	b.WriteString("\n")

	b.WriteString("## 诊断结论\n\n")
	if st.Plan.DecisionReason != "" {
		b.WriteString(st.Plan.DecisionReason)
		b.WriteString("\n\n")
	}
	for _, a := range st.Plan.Assumptions {
		if strings.TrimSpace(a.What) == "" {
			continue
		}
		fmt.Fprintf(&b, "- %s（依据：%s）\n", strings.TrimSpace(a.What), strings.TrimSpace(a.Why))
	}
	b.WriteString("\n")

	b.WriteString("## 改动清单\n\n")
	b.WriteString("见 `environment/Dockerfile`。内容如下：\n\n")
	if dockerfile, err := os.ReadFile(filepath.Join(taskDir, "environment", "Dockerfile")); err == nil {
		b.WriteString("```dockerfile\n")
		b.WriteString(strings.TrimRight(string(dockerfile), "\n"))
		b.WriteString("\n```\n")
	}
	b.WriteString("\n")

	b.WriteString("## 验证\n\n")
	if st.Acceptance != nil {
		fmt.Fprintf(&b, "- 运行期任务级验收：**%s**（%s）\n", st.Acceptance.State, st.Acceptance.Reason)
		fmt.Fprintf(&b, "- 验收命令：`%s`\n", g.Acceptance.Cmd)
		fmt.Fprintf(&b, "- 期望：%s\n", expectText(g.Acceptance.Expect))
		if len(st.Acceptance.Probes) > 0 && st.Acceptance.Probes[0].Observed != "" {
			fmt.Fprintf(&b, "- 实测输出：\n\n```\n%s\n```\n", clipText(st.Acceptance.Probes[0].Observed, 4000))
		}
	} else {
		fmt.Fprintf(&b, "- 验收命令：`%s`\n", g.Acceptance.Cmd)
		fmt.Fprintf(&b, "- 期望：%s\n", expectText(g.Acceptance.Expect))
	}
	if st.Export != nil {
		fmt.Fprintf(&b, "- 导出物验证：构建=%v，启动=%v，导出环境验收=%v\n",
			st.Export.BuildLog != "", st.Export.Started, st.Export.Verified)
		for _, c := range st.Export.Checks {
			fmt.Fprintf(&b, "  - 导出环境 `%s`：passed=%v exit=%d %s\n",
				oneLine(c.Cmd, 180), c.Passed, c.ExitCode, oneLine(c.Reason, 200))
			if c.Observed != "" {
				fmt.Fprintf(&b, "    - 实测：%s\n", oneLine(c.Observed, 800))
			}
		}
	}
	b.WriteString("\n")

	b.WriteString("## 复现方式\n\n")
	base := ""
	if len(g.Containers) > 0 {
		base = g.Containers[0].Image
	}
	fmt.Fprintf(&b, "```bash\ndocker build -t %s:fixed environment/\n", answerTaskID(st))
	if poc := pocMount(g); poc != nil {
		fmt.Fprintf(&b, "docker run --rm --network=none -v \"$PWD/poc:%s:ro\" --entrypoint sh %s:fixed -c \"sh /poc/run.sh\"\n",
			poc.To, answerTaskID(st))
	} else {
		fmt.Fprintf(&b, "docker run --rm --network=none --entrypoint sh %s:fixed -c \"%s\"\n",
			answerTaskID(st), g.Acceptance.Cmd)
	}
	b.WriteString("```\n\n")
	if base != "" {
		fmt.Fprintf(&b, "基础镜像：`%s`\n\n", base)
	}

	b.WriteString("## Trace\n\n")
	b.WriteString("`trace/` 保留了调度器会话、规划器会话、执行者会话、模型调用记录、验收证据与构建配方。\n")
	return writeText(filepath.Join(taskDir, "notes.md"), b.String())
}

// pocMount 找官方 PoC 物料（通常是外部只读挂载）。
func pocMount(g *contracts.Guide) *contracts.Mount {
	for i := range g.Mounts {
		m := &g.Mounts[i]
		if m.External && strings.Contains(m.To, "poc") {
			return m
		}
	}
	for i := range g.Mounts {
		m := &g.Mounts[i]
		if strings.Contains(m.To, "poc") {
			return m
		}
	}
	return nil
}

// zipDir 把目录内容打包成 zip（目录本身作为根下的第一层）。
func zipDir(srcDir, dstZip string) error {
	if err := os.MkdirAll(filepath.Dir(dstZip), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dstZip)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	defer zw.Close()

	base := srcDir
	var files []string
	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		_, cerr := io.Copy(w, in)
		_ = in.Close()
		if cerr != nil {
			return cerr
		}
	}
	return nil
}
