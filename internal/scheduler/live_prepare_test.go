package scheduler

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"envgear/internal/config"
	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/exec"
)

// TestLivePrepareKeepsContainerRunning 验证「空壳容器」在真实基础镜像上保持运行，
// 并且物料能复制进去。
//
// 这是针对一次真实故障的回归：某些基础镜像自带 ENTRYPOINT（例如 `sh` 或
// `/entrypoint.sh`），只覆盖 compose 的 command 会让容器立即退出，prepare 在
// 复制物料时报「container is not running」。
//
// 默认跳过（需要 docker 与已加载的镜像）。运行：
//
//	ENVGEAR_DOCKER_TEST=1 ENVGEAR_LIVE_IMAGE=saiti1/task-0103:base \
//	  go test ./internal/scheduler -run LivePrepare -v
func TestLivePrepareKeepsContainerRunning(t *testing.T) {
	if os.Getenv("ENVGEAR_DOCKER_TEST") != "1" {
		t.Skip("设置 ENVGEAR_DOCKER_TEST=1 才跑真实 docker 测试")
	}
	image := os.Getenv("ENVGEAR_LIVE_IMAGE")
	if image == "" {
		image = "saiti1/task-0103:base"
	}
	if !imageAvailable(t, image) {
		t.Skipf("本机没有镜像 %s", image)
	}

	pocDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pocDir, "run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	taskID := "live-prepare-" + time.Now().Format("150405")
	plan := &contracts.Plan{
		TaskID:   taskID,
		Decision: "proceed",
		Guide: contracts.Guide{
			Version: contracts.SchemaVersion,
			Task:    contracts.Task{ID: taskID, Kind: "cve_repro", Summary: "live prepare"},
			Deploy:  contracts.Deploy{Mode: contracts.DeploySynth},
			Containers: []contracts.Container{{
				Name: "app", Image: image, Role: "service", Workdir: "/app",
				ReadyCheck: &contracts.Probe{Cmd: "test -x /bin/sh", Expect: contracts.Expect{ExitCode: intPtr(0)}},
			}},
			Mounts: []contracts.Mount{{
				Name: "poc", Container: "app", LocalPath: pocDir, To: "/poc", Origin: "user",
				Check: []contracts.Probe{{Cmd: "test -f /poc/run.sh", Expect: contracts.Expect{ExitCode: intPtr(0)}}},
			}},
			Network: contracts.Network{Name: "env"},
			Stages: []contracts.Stage{{
				ID: "v1", Container: "app", Goal: "noop", Hint: "noop",
				PreCheck: []contracts.Probe{}, Phase: "build",
				Check: []contracts.Probe{{Cmd: "test -x /bin/sh", Expect: contracts.Expect{ExitCode: intPtr(0)}}},
			}},
			Acceptance: contracts.Acceptance{
				Kind: "script", RunIn: "app", Cmd: "test -f /poc/run.sh",
				Expect: contracts.Expect{ExitCode: intPtr(0)},
			},
		},
	}
	st := &RunState{
		Task:   &Task{ID: taskID},
		OutDir: out,
		Log:    slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
		Runner: exec.NewDockerRunner(),
		Plan:   plan,
		cfg: &config.File{Tools: config.ToolsConfig{Runtime: config.RuntimeCfg{
			ShellTimeoutSec: 60, ProbeTimeoutSec: 30, ReadyTimeoutSec: 60,
			ImagePullTimeoutSec: 60, ResourceBudgetRatio: 0.4,
		}}},
	}
	if err := (&PreparePhase{}).Run(context.Background(), st); err != nil {
		t.Fatalf("prepare 失败: %v", err)
	}
	defer func() {
		if st.Control != nil && st.Topology != nil {
			_ = st.Control.Down(context.Background(), *st.Topology)
		}
	}()

	name := st.ResolveTarget("app")
	if running, err := st.Control.Running(context.Background(), name); err != nil || !running {
		t.Fatalf("容器 %s 没有保持运行: running=%v err=%v", name, running, err)
	}
	outText, code, err := st.Control.ExecContainer(context.Background(), name,
		"test -f /poc/run.sh && echo material-ok", 30*time.Second)
	if err != nil || code != 0 {
		t.Fatalf("物料检查失败: code=%d err=%v out=%s", code, err, outText)
	}
	if outText == "" {
		t.Error("容器内命令没有输出")
	}
}

func imageAvailable(t *testing.T, image string) bool {
	t.Helper()
	cp := container.NewControlPlane(t.TempDir())
	return cp.ImageExists(context.Background(), image)
}
