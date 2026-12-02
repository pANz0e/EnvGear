package exec

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLiveExecTimeoutKillsTree 验证：容器内命令超时后，宿主侧 docker exec
// 必须及时返回，不能因为孙子进程占着 stdio 而永远等待。
//
// 默认跳过；运行：
//
//	ENVGEAR_DOCKER_TEST=1 go test ./internal/exec -run LiveExec -v
func TestLiveExecTimeoutKillsTree(t *testing.T) {
	if os.Getenv("ENVGEAR_DOCKER_TEST") != "1" {
		t.Skip("设置 ENVGEAR_DOCKER_TEST=1 才跑真实 docker 测试")
	}
	image := os.Getenv("ENVGEAR_LIVE_IMAGE")
	if image == "" {
		image = "saiti1/task-0105:base"
	}
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("本机没有镜像 %s", image)
	}
	name := "envgear-exec-timeout-test"
	_ = exec.Command("docker", "rm", "-f", name).Run()
	out, err := exec.Command("docker", "run", "-d", "--name", name,
		"--entrypoint", "sleep", image, "infinity").CombinedOutput()
	if err != nil {
		t.Fatalf("启动测试容器失败: %v\n%s", err, out)
	}
	defer exec.Command("docker", "rm", "-f", name).Run()

	r := NewDockerRunner()
	start := time.Now()
	res, err := r.Run(context.Background(), Spec{
		Target:       name,
		Cmd:          "sleep 1000",
		Timeout:      2 * time.Second,
		SummaryBytes: 2000,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("期望超时，实际 exit=%d summary=%s", res.ExitCode, res.Summary)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("超时后仍阻塞了 %s", elapsed)
	}
}

// TestLiveExecOrphanDoesNotBlock 验证：后台子进程占着 stdout 时，父命令正常
// 结束后上层也能返回，而不是等孙子进程 EOF。
func TestLiveExecOrphanDoesNotBlock(t *testing.T) {
	if os.Getenv("ENVGEAR_DOCKER_TEST") != "1" {
		t.Skip("设置 ENVGEAR_DOCKER_TEST=1 才跑真实 docker 测试")
	}
	image := os.Getenv("ENVGEAR_LIVE_IMAGE")
	if image == "" {
		image = "saiti1/task-0105:base"
	}
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("本机没有镜像 %s", image)
	}
	name := "envgear-exec-orphan-test"
	_ = exec.Command("docker", "rm", "-f", name).Run()
	out, err := exec.Command("docker", "run", "-d", "--name", name,
		"--entrypoint", "sleep", image, "infinity").CombinedOutput()
	if err != nil {
		t.Fatalf("启动测试容器失败: %v\n%s", err, out)
	}
	defer exec.Command("docker", "rm", "-f", name).Run()

	r := NewDockerRunner()
	start := time.Now()
	res, err := r.Run(context.Background(), Spec{
		Target:       name,
		Cmd:          "sleep 1000 & echo done",
		Timeout:      10 * time.Second,
		SummaryBytes: 2000,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if res.TimedOut {
		t.Fatalf("父命令已经结束，却被后台子进程拖到超时")
	}
	if !strings.Contains(res.Stdout, "done") {
		t.Fatalf("stdout 缺少 done: %q", res.Stdout)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("命令返回过慢: %s", elapsed)
	}
}
