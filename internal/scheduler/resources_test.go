package scheduler

import (
	"log/slog"
	"os"
	"testing"

	"envgear/internal/container"
	"envgear/internal/contracts"
)

func testState() *RunState {
	return &RunState{Log: slog.New(slog.NewTextHandler(os.Stderr,
		&slog.HandlerOptions{Level: slog.LevelError}))}
}

// 超配时按比例压缩：medusa 那轮要了 6 CPU / 10Gi，而 Docker VM 只有 12 CPU / 7.4Gi。
func TestClampResourcesScalesDown(t *testing.T) {
	topo := &container.Topology{Services: []container.Service{
		{Name: "app", CPUs: 4, Memory: "8Gi"},
		{Name: "db", CPUs: 2, Memory: "2Gi"},
	}}
	// 预算：4 CPU / 3GiB
	budget := container.Capacity{CPUs: 4, MemBytes: 3 << 30}
	clampResources(topo, budget, testState())

	var sumCPU float64
	var sumMem int64
	for _, s := range topo.Services {
		sumCPU += s.CPUs
		n, err := container.ParseMemory(s.Memory)
		if err != nil {
			t.Fatalf("解析内存失败: %v", err)
		}
		sumMem += n
	}
	if sumCPU > budget.CPUs+0.05 {
		t.Errorf("CPU 总量 %v 超过预算 %v", sumCPU, budget.CPUs)
	}
	if sumMem > budget.MemBytes {
		t.Errorf("内存总量 %d 超过预算 %d", sumMem, budget.MemBytes)
	}
	// 相对大小保留：app 应该仍然比 db 大。
	if topo.Services[0].CPUs <= topo.Services[1].CPUs {
		t.Errorf("压缩后应该保留相对大小: app=%v db=%v",
			topo.Services[0].CPUs, topo.Services[1].CPUs)
	}
	if topo.Services[0].CPUs < 0.1 {
		t.Errorf("CPU 不该被压到 0.1 以下: %v", topo.Services[0].CPUs)
	}
}

// 在预算内时不做任何改动。
func TestClampResourcesNoop(t *testing.T) {
	topo := &container.Topology{Services: []container.Service{
		{Name: "app", CPUs: 1, Memory: "1Gi"},
	}}
	clampResources(topo, container.Capacity{CPUs: 12, MemBytes: 8 << 30}, testState())
	if topo.Services[0].CPUs != 1 || topo.Services[0].Memory != "1Gi" {
		t.Errorf("预算充足时不该改动: %+v", topo.Services[0])
	}
}

// 内存下限：压得过小时保底 128MiB，避免出现 "0m"。
func TestRoundMemHasFloor(t *testing.T) {
	if got := roundMem(1); got != 128<<20 {
		t.Errorf("过小的内存应保底 128MiB，实际 %d", got)
	}
	if got := roundMem(3 << 30); got%(1<<20) != 0 {
		t.Errorf("应取整到 MiB，实际 %d", got)
	}
}

func TestRoundCPUHasFloor(t *testing.T) {
	if got := roundCPU(0.01); got != 0.1 {
		t.Errorf("CPU 应保底 0.1，实际 %v", got)
	}
	if got := roundCPU(1.234); got != 1.2 {
		t.Errorf("应保留一位小数，实际 %v", got)
	}
}

// 物料不再是卷挂载：拓扑里不该再有 mounts 的概念，只保留服务本身。
func TestBuildTopologyHasNoVolumes(t *testing.T) {
	plan := &contracts.Plan{
		TaskID: "t1",
		Guide: contracts.Guide{
			Version: contracts.SchemaVersion,
			Task:    contracts.Task{ID: "t1", Kind: "project", Summary: "x"},
			Containers: []contracts.Container{
				{Name: "app", Image: "node:20-bookworm", Workdir: "/app",
					Resources: contracts.Resources{CPUs: 1, Memory: "1Gi"}},
			},
			// 声明了物料，但它不该再出现在拓扑里（改为启动后复制）。
			Mounts: []contracts.Mount{
				{Name: "src", Container: "app", LocalPath: "/host/src", To: "/src"},
			},
		},
	}
	topo, err := BuildTopology(plan, "task-x")
	if err != nil {
		t.Fatal(err)
	}
	if len(topo.Services) != 1 {
		t.Fatalf("应组装出 1 个服务，实际 %d", len(topo.Services))
	}
	if topo.Services[0].Image != "node:20-bookworm" || topo.Services[0].WorkDir != "/app" {
		t.Errorf("服务字段组装不对: %+v", topo.Services[0])
	}
	if topo.Project != "task-x" {
		t.Errorf("项目名应跟着运行走，实际 %q", topo.Project)
	}
}
