package scheduler

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"envgear/internal/container"
	"envgear/internal/contracts"
	"envgear/internal/exec"
)

// PreparePhase 是拓扑准备阶段：把计划里的容器与网络真正跑起来。
//
// 顺序严格：建网络 → 起空壳容器 → 校验物料挂载 → 跑容器就绪检查。
// 全部成功之后才允许进入执行阶段。
type PreparePhase struct{}

// Name 返回阶段名。
func (p *PreparePhase) Name() string { return "prepare" }

// Run 执行拓扑准备。
func (p *PreparePhase) Run(ctx context.Context, st *RunState) error {
	if st.Plan == nil {
		return fmt.Errorf("没有计划，无法准备拓扑")
	}
	if st.Plan.Decision == "need_info" {
		st.Log.Warn("计划要求补充信息，跳过拓扑准备")
		return nil
	}

	topo, err := BuildTopology(st.Plan, st.Task.ID)
	if err != nil {
		return err
	}
	if len(topo.Services) == 0 {
		return fmt.Errorf("计划里没有需要启动的容器")
	}
	st.Topology = &topo

	cp := container.NewControlPlane(st.OutDir)
	if err := cp.Available(ctx); err != nil {
		return err
	}
	st.Control = cp

	st.Log.Info("启动拓扑", "project", topo.Project, "network", container.NetworkName(topo),
		"services", len(topo.Services))

	// 先把镜像准备好：本地没有就从加速器拉，避免 compose up 卡在拉取上。
	mirror := ""
	if st.cfg != nil {
		mirror = st.cfg.Tools.Runtime.ImageMirror
	}
	seenImage := map[string]bool{}
	for _, svc := range topo.Services {
		if seenImage[svc.Image] {
			continue
		}
		seenImage[svc.Image] = true
		if err := cp.EnsureImage(ctx, svc.Image, mirror); err != nil {
			return err
		}
	}

	if err := cp.Prepare(ctx, topo); err != nil {
		return err
	}

	// 建立逻辑名 -> 实际容器名 的映射。
	st.ContainerNames = make(map[string]string, len(st.Plan.Guide.Targets))
	for _, t := range st.Plan.Guide.Targets {
		st.ContainerNames[t.Name] = container.ContainerName(topo.Project, t.Name)
	}

	// 容器就绪 + 物料挂载校验。
	for _, t := range st.Plan.Guide.Targets {
		running, err := cp.Running(ctx, st.ResolveTarget(t.Name))
		if err != nil {
			return err
		}
		if !running {
			return fmt.Errorf("容器 %s 未处于运行状态", t.Name)
		}
		if err := checkContainerReady(ctx, st, t); err != nil {
			return err
		}
	}

	// 物料挂载校验：读不到物料的话，后面所有 stage 都会白跑。
	for _, m := range st.Plan.Guide.Materials {
		for _, ex := range m.Expose {
			if ex.Target == exec.ControlTarget || ex.Target == "" {
				continue
			}
			probes := m.Verify
			if len(probes) == 0 {
				continue
			}
			ok, results := runProbeSet(ctx, st, ex.Target, probes,
				filepath.Join(st.OutDir, "evidence", "_prepare", m.Name+"@"+ex.Target), probeTimeout(st))
			if !ok {
				return fmt.Errorf("物料 %s 在容器 %s 的挂载校验未通过:\n%s",
					m.Name, ex.Target, probeSummary(results))
			}
			st.Log.Info("物料挂载校验通过", "material", m.Name, "target", ex.Target, "to", ex.To)
		}
	}

	st.Log.Info("拓扑准备完成")
	return nil
}

// BuildTopology 把计划转成容器拓扑。
// BuildTopology 把计划转成容器拓扑。
//
// taskID 用来生成项目名：项目名必须跟着**运行**走，而不是跟着计划走——
// 同一份计划可能被多次运行（例如反复调执行阶段），用计划里的 task_id 会导致
// 两次运行撞同一个 compose 项目与容器名。
func BuildTopology(plan *contracts.Plan, taskID string) (container.Topology, error) {
	if plan == nil {
		return container.Topology{}, fmt.Errorf("计划为空")
	}
	g := &plan.Guide
	topo := container.Topology{
		Project: projectName(taskID),
		Network: g.Network.Name,
	}

	for _, t := range g.Targets {
		svc := container.Service{
			Name:      t.Name,
			Image:     t.Image,
			Command:   t.Command,
			WorkDir:   t.Workdir,
			Env:       t.Env,
			CPUs:      float64(t.Resources.CPUs),
			Memory:    t.Resources.Memory,
			DependsOn: append([]string(nil), t.DependsOn...),
		}
		// 物料挂载：只有声明给这个容器的才挂。
		for _, m := range g.Materials {
			for _, ex := range m.Expose {
				if ex.Target != t.Name || m.StagingPath == "" {
					continue
				}
				svc.Mounts = append(svc.Mounts, container.Mount{
					Source:   m.StagingPath,
					Target:   ex.To,
					ReadOnly: ex.Mode == "" || ex.Mode == "ro",
				})
			}
		}
		// 对外发布端口。
		for _, pub := range g.Network.Publish {
			if pub.Target != t.Name {
				continue
			}
			svc.Ports = append(svc.Ports, container.PublishedPort{
				HostPort:      pub.HostPort,
				ContainerPort: pub.ContainerPort,
			})
		}
		topo.Services = append(topo.Services, svc)
	}
	return topo, nil
}

// projectName 把任务标识清洗成 docker compose 认的项目名（小写、字母数字与连字符）。
func projectName(taskID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(taskID) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-_")
	if name == "" {
		name = "envgear-task"
	}
	if len(name) > 40 {
		name = name[:40]
	}
	return name
}

// checkContainerReady 跑容器就绪检查：优先用计划声明的 ready_probe，缺省只看容器在跑。
func checkContainerReady(ctx context.Context, st *RunState, t contracts.Target) error {
	if strings.TrimSpace(t.ReadyProbe.Cmd) == "" {
		return nil
	}
	ok, results := runProbeSet(ctx, st, st.ResolveTarget(t.Name), []contracts.Probe{t.ReadyProbe},
		filepath.Join(st.OutDir, "evidence", "_prepare", "ready@"+t.Name), probeTimeout(st))
	if !ok {
		return fmt.Errorf("容器 %s 就绪检查未通过:\n%s", t.Name, probeSummary(results))
	}
	return nil
}
