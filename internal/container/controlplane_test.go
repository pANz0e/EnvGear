package container

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"envgear/internal/exec"
)

// 以下用例会真的起容器、打快照、回滚，默认跳过。
//
// 运行方法：
//
//	$env:ENVGEAR_DOCKER_TEST="1"
//	go test ./internal/container/ -run Live -v
//
// 它存在的意义：快照与回滚是「计划失败后能否局部重来」的基础，
// 只靠读代码无法确认 compose + docker commit + force-recreate 这套组合真的成立。
// 测试结束会自行清理容器与镜像。
func TestLiveSnapshotAndRollback(t *testing.T) {
	if os.Getenv("ENVGEAR_DOCKER_TEST") != "1" {
		t.Skip("跳过真实 docker 测试（设置 ENVGEAR_DOCKER_TEST=1 才运行）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cp := NewControlPlane(t.TempDir())
	if err := cp.Available(ctx); err != nil {
		t.Fatalf("docker 不可用: %v", err)
	}
	const image = "python:3.11-slim"
	if err := cp.EnsureImage(ctx, image, os.Getenv("ENVGEAR_IMAGE_MIRROR")); err != nil {
		t.Fatalf("准备镜像失败: %v", err)
	}

	topo := Topology{
		Project: "envgear-snaptest",
		Network: "snaptest",
		Services: []Service{{
			Name:    "box",
			Image:   image,
			Command: []string{"sleep", "infinity"},
		}},
	}
	// 无论成败都要清理，避免留下容器/镜像。
	defer func() {
		_ = cp.Down(context.Background(), topo)
		cp.RemoveImages(context.Background(), []string{SnapshotTag(topo.Project, "box", "s1")})
	}()

	if err := cp.Prepare(ctx, topo); err != nil {
		t.Fatalf("启动拓扑失败: %v", err)
	}
	containerName := ContainerName(topo.Project, "box")
	if running, err := cp.Running(ctx, containerName); err != nil || !running {
		t.Fatalf("容器应处于运行状态: running=%v err=%v", running, err)
	}

	runner := exec.NewDockerRunner()
	write := func(content string) {
		t.Helper()
		res, err := runner.Run(ctx, exec.Spec{
			Target:  containerName,
			Cmd:     "mkdir -p /tmp/probe && printf '" + content + "' > /tmp/probe/marker",
			Timeout: 30 * time.Second,
		})
		if err != nil {
			t.Fatalf("写标记失败: %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("写标记退出码 %d: %s", res.ExitCode, res.Stderr)
		}
	}
	read := func() string {
		t.Helper()
		res, err := runner.Run(ctx, exec.Spec{
			Target:  containerName,
			Cmd:     "cat /tmp/probe/marker",
			Timeout: 30 * time.Second,
		})
		if err != nil {
			t.Fatalf("读标记失败: %v", err)
		}
		return strings.TrimSpace(res.Stdout)
	}

	// 1) 造出「干净状态」并打快照
	write("CLEAN")
	if err := cp.Snapshot(ctx, containerName, SnapshotTag(topo.Project, "box", "s1")); err != nil {
		t.Fatalf("快照失败: %v", err)
	}

	// 2) 破坏状态
	write("DIRTY")
	if got := read(); got != "DIRTY" {
		t.Fatalf("破坏后应读到 DIRTY，实际 %q", got)
	}

	// 3) 回滚到快照
	if err := cp.Rollback(ctx, topo, "box", SnapshotTag(topo.Project, "box", "s1")); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	// 重建容器需要一点时间才能接受 exec。
	deadline := time.Now().Add(45 * time.Second)
	for {
		if running, err := cp.Running(ctx, containerName); err == nil && running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("回滚后容器未在预期时间内恢复运行")
		}
		time.Sleep(time.Second)
	}

	if got := read(); got != "CLEAN" {
		t.Fatalf("回滚后应恢复为 CLEAN，实际 %q", got)
	}
}
