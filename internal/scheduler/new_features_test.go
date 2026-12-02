package scheduler

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"envgear/internal/config"
	"envgear/internal/contracts"
)

func boolPtr(b bool) *bool { return &b }

// 每成功一个检查点产生一个快照；超过 keep 时最旧的快照被清理。
func TestPruneSnapshotsRolling(t *testing.T) {
	g := &contracts.Guide{
		Version: contracts.SchemaVersion,
		Stages: []contracts.Stage{
			{ID: "v1", Container: "app", Phase: "build"},
			{ID: "v2", Container: "app", Phase: "build"},
			{ID: "v3", Container: "app", Phase: "build"},
		},
	}
	graph, err := contracts.Materialize(g)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"v1", "v2", "v3"} {
		if err := graph.MarkRunning(id); err != nil {
			t.Fatal(err)
		}
		graph.MarkPassed(id, "snap-"+id, nil)
	}
	removed := graph.PruneSnapshots("app", 1)
	if len(removed) != 2 || removed[0] != "snap-v1" || removed[1] != "snap-v2" {
		t.Fatalf("应清理前两个快照，实际 %v", removed)
	}
	if got := graph.LatestSnapshotIn("app"); got != "snap-v3" {
		t.Errorf("最新快照应为 snap-v3，实际 %q", got)
	}
	if node, _ := graph.Node("v1"); node.Snapshot != "" {
		t.Errorf("被清理的快照标签应清空，实际 %q", node.Snapshot)
	}
	all := graph.ClearSnapshots()
	if len(all) != 1 || all[0] != "snap-v3" {
		t.Errorf("ClearSnapshots 应返回剩余一个快照，实际 %v", all)
	}
}

// 关键修复哪怕被标成 probe，也必须留在 All 与 Probes 里交给模型判断。
func TestExportSpecKeepsProbeMutations(t *testing.T) {
	c := contracts.Container{Name: "app", Image: "saiti1/task-0101:base"}
	entries := []RecipeEntry{
		{Seq: 1, Container: "app", Stage: "v1", Phase: "build", Kind: "probe",
			Command: "rm -rf /tmp/task-0101-poc && test ! -e /tmp/task-0101-poc"},
		{Seq: 2, Container: "app", Stage: "v1", Phase: "build", Kind: "probe",
			Command: "ls -la /tmp"},
	}
	spec := buildExportSpec(c, nil, entries, nil, "sleep infinity")
	if len(spec.All) != 2 {
		t.Fatalf("全部命令都应保留，实际 %d 条", len(spec.All))
	}
	body := spec.prompt()
	for _, want := range []string{"rm -rf /tmp/task-0101-poc", "ls -la /tmp", "kind=probe"} {
		if !strings.Contains(body, want) {
			t.Errorf("提示词缺少 %q\n---\n%s", want, body)
		}
	}
	if spec.MaterialOnly {
		t.Error("有命令时不应是 MaterialOnly")
	}
}

// 比赛交付的 Dockerfile 硬校验：FROM 必须是基础镜像，冻结路径不能改。
func TestValidateDockerfileCompetitionFrozen(t *testing.T) {
	spec := &exportSpec{
		Container:   "app",
		Base:        "saiti1/task-0103:base",
		Competition: true,
		FrozenPaths: []string{"/app"},
		Runtime:     []exportCommand{{Stage: "v2", Phase: "runtime", Command: "sleep infinity"}},
		Materials: []exportMaterial{
			{Name: "poc", To: "/poc", CtxPath: "assets/poc", External: true, Referenced: true},
		},
	}
	cases := []struct {
		name string
		text string
		ok   bool
	}{
		{"正确", "FROM saiti1/task-0103:base\nRUN rm -rf /tmp/poison\nCMD [\"sleep\",\"infinity\"]\n", true},
		{"错误基础镜像", "FROM ubuntu:24.04\nCMD [\"sleep\",\"infinity\"]\n", false},
		{"改冻结路径", "FROM saiti1/task-0103:base\nRUN rm -rf /app/busybox\nCMD [\"sleep\",\"infinity\"]\n", false},
		{"读冻结路径允许", "FROM saiti1/task-0103:base\nRUN test -f /app/busybox\nCMD [\"sleep\",\"infinity\"]\n", true},
		{"从冻结路径建外部链接", "FROM saiti1/task-0103:base\nRUN ln -sf /app/busybox /usr/local/bin/bb\nCMD [\"sleep\",\"infinity\"]\n", true},
		{"复制外部物料", "FROM saiti1/task-0103:base\nCOPY assets/poc /poc\nCMD [\"sleep\",\"infinity\"]\n", false},
	}
	for _, tc := range cases {
		err := validateDockerfile(tc.text, spec)
		if tc.ok && err != nil {
			t.Errorf("%s：应当通过，却报错 %v\n%s", tc.name, err, tc.text)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s：应当被拒，却通过\n%s", tc.name, tc.text)
		}
	}
}

// answer.zip 的根目录必须直接是 task-XXXX/，不能多一层 answer/。
func TestWriteAnswerPackageLayout(t *testing.T) {
	out := t.TempDir()
	exportDir := filepath.Join(out, "export")
	if err := os.MkdirAll(filepath.Join(exportDir, "assets", "poc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exportDir, "Dockerfile"),
		[]byte("FROM saiti1/task-0103:base\nRUN rm -rf /tmp/poison\nCMD [\"sleep\",\"infinity\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exportDir, "assets", "poc", "run.sh"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := &contracts.Plan{
		PlanID:         "p1",
		TaskID:         "task-20261201-113126",
		Decision:       "proceed",
		DecisionReason: "删除污染目录后 PoC 触发成功",
		Guide: contracts.Guide{
			Version: contracts.SchemaVersion,
			Task: contracts.Task{
				ID:          "task-20261201-113126",
				Kind:        "cve_repro",
				Summary:     "修复 /tmp 污染目录",
				FrozenPaths: []string{"/app"},
				Submission:  "incremental_dockerfile",
				CVE:         &contracts.CVETask{ID: "CVE-2018-1000517", Component: "busybox", VulnerableVersion: "1.28.3"},
			},
			Containers: []contracts.Container{{Name: "app", Image: "saiti1/task-0103:base"}},
			Acceptance: contracts.Acceptance{
				Kind: "poc", RunIn: "app", Cmd: "sh /poc/run.sh",
				Expect: contracts.Expect{ExitCode: intPtr(0), StdoutMatches: "VULNERABLE"},
			},
		},
	}
	st := &RunState{
		Task:   &Task{ID: "task-20261201-113126", RawInput: "环境在 /home/x/task-0103"},
		OutDir: out,
		Plan:   plan,
		Export: &ExportResult{Dir: exportDir, Single: true},
		cfg: &config.File{
			Competition: config.CompetitionConfig{Enabled: boolPtr(true), Zip: boolPtr(true)},
		},
	}
	if err := os.MkdirAll(filepath.Join(out, "scheduler"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "scheduler", "decision.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteAnswerPackage(st); err != nil {
		t.Fatal(err)
	}

	taskDir := filepath.Join(out, "answer", "task-0103")
	if _, err := os.Stat(filepath.Join(taskDir, "environment", "Dockerfile")); err != nil {
		t.Errorf("缺少 environment/Dockerfile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "environment", "assets", "poc", "run.sh")); err != nil {
		t.Errorf("缺少 environment/assets: %v", err)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "notes.md")); err != nil {
		t.Errorf("缺少 notes.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "trace", "scheduler", "decision.json")); err != nil {
		t.Errorf("trace 未包含调度器记录: %v", err)
	}
	zipPath := filepath.Join(out, "answer.zip")
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("answer.zip 打不开: %v", err)
	}
	defer zr.Close()
	found := false
	for _, f := range zr.File {
		if f.Name == "task-0103/environment/Dockerfile" {
			found = true
		}
		if strings.HasPrefix(f.Name, "answer/") {
			t.Errorf("zip 里不应出现 answer/ 前缀：%s", f.Name)
		}
	}
	if !found {
		t.Error("zip 根目录下缺少 task-0103/environment/Dockerfile")
	}
}

// COPY 子路径（物料目录下的文件）应当被允许；279 的导出失败就是卡在精确匹配。
func TestValidateDockerfileAllowsCOPYSubpath(t *testing.T) {
	spec := &exportSpec{
		Container: "app",
		Base:      "saiti1/task-0279:base",
		TaskKind:  "cve_repro",
		Materials: []exportMaterial{{Name: "src", To: "/src", CtxPath: "assets/src", Referenced: true}},
	}
	text := "FROM saiti1/task-0279:base\nCOPY assets/src/project_library.sql /tmp/seed.sql\nCMD [\"sleep\",\"infinity\"]\n"
	if err := validateDockerfile(text, spec); err != nil {
		t.Fatalf("物料子路径应当允许: %v", err)
	}
}

// RUN heredoc 里的 COPY 不是 Dockerfile 指令，不能触发 COPY 校验。
func TestValidateDockerfileIgnoresRUNHeredoc(t *testing.T) {
	spec := &exportSpec{Container: "app", Base: "saiti1/task-0279:base", TaskKind: "cve_repro"}
	text := "FROM saiti1/task-0279:base\nRUN <<'EOF'\nCOPY PRIMARY something\nEOF\nCMD [\"sleep\",\"infinity\"]\n"
	if err := validateDockerfile(text, spec); err != nil {
		t.Fatalf("heredoc 内容不应被当成指令: %v", err)
	}
}
