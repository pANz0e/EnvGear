package container

import (
	"context"
	"strings"
	"time"
)

// 空壳容器的「常驻命令」选择。
//
// 背景：synthesized 模式下容器只是干活的壳，真正的工作由 worker 用 docker exec 执行，
// 所以容器本身必须有一个不会自己退出的前台进程。之前固定注入:
//
//	command: ["sleep", "infinity"]
//
// 这个写法有两个坑，都实测过：
//
//  1. **镜像 ENTRYPOINT 是 shell 时会被吃掉**。Docker 把 entrypoint 和 command 拼起来：
//     ENTRYPOINT ["sh"] + CMD ["sleep","infinity"] → 实际执行 `sh sleep infinity`，
//     sh 把 sleep 当成脚本文件名，报
//     `sh: 0: cannot open sleep: No such file`，容器直接退出。
//  2. **裸命令名依赖容器内 PATH**。exec 形式会用容器环境的 PATH 查找可执行文件；
//     计划里一旦给容器设了不含 /bin 的 PATH，裸 `sleep` 立刻 127
//     （实测：PATH=/nonexistent + `sleep infinity` → exit 127；换成 /bin/sleep → running）。
//
// 所以这里改成：
//   - **同时覆写 entrypoint 与 command**（entrypoint 用绝对路径），拼出来永远是
//     `/bin/sleep infinity`，与镜像自带的 ENTRYPOINT 无关、与 PATH 无关；
//   - 逐个镜像**探测**到底有哪个二进制可用（/bin/sleep → /usr/bin/sleep →
//     /bin/tail → /usr/bin/tail），Debian（coreutils）与 Alpine（busybox）都覆盖；
//   - 全都没有（scratch / distroless 这类既无 sleep 又无 sh 的镜像）时**不注入**，
//     退回「继承镜像自带入口」——那才是这类镜像唯一能常驻的方式。

// keepAliveSpec 是一条「常驻命令」候选：entrypoint + command 两段拼成最终 argv。
type keepAliveSpec struct {
	Entrypoint []string
	Command    []string
	// Label 是给人看的写法，写进日志。
	Label string
}

// keepAliveProbePaths 是探测顺序：先用两个 sleep 位置，再退到 tail。
//
// /bin/sleep 对 Debian（usrmerge 下 /bin 指向 /usr/bin）与 Alpine（busybox 符号链接）
// 都存在，所以排第一；/usr/bin/sleep 只对 usrmerge 系统存在，排第二。
var keepAliveProbePaths = []string{"/bin/sleep", "/usr/bin/sleep", "/bin/tail", "/usr/bin/tail"}

// keepAliveFromPath 把探测到的可执行文件映射成候选规格。
func keepAliveFromPath(p string) *keepAliveSpec {
	switch strings.TrimSpace(p) {
	case "/bin/sleep", "/usr/bin/sleep":
		return &keepAliveSpec{
			Entrypoint: []string{p},
			Command:    []string{"infinity"},
			Label:      p + " infinity",
		}
	case "/bin/tail", "/usr/bin/tail":
		return &keepAliveSpec{
			Entrypoint: []string{p},
			Command:    []string{"-f", "/dev/null"},
			Label:      p + " -f /dev/null",
		}
	}
	return nil
}

// keepAliveFor 返回该镜像可用的常驻命令；nil 表示镜像里没有可用二进制。
//
// 结果按镜像缓存：同一任务里多个容器用同一镜像时只探测一次。
func (c *ControlPlane) keepAliveFor(ctx context.Context, image string) *keepAliveSpec {
	c.kaMu.Lock()
	if c.keepAlive == nil {
		c.keepAlive = map[string]*keepAliveSpec{}
	}
	if spec, ok := c.keepAlive[image]; ok {
		c.kaMu.Unlock()
		return spec
	}
	c.kaMu.Unlock()

	spec := c.probeKeepAlive(ctx, image)

	c.kaMu.Lock()
	c.keepAlive[image] = spec
	c.kaMu.Unlock()
	return spec
}

// probeKeepAlive 在镜像里探测可用的常驻二进制。
//
// 用 `--entrypoint /bin/sh` 覆盖镜像入口再跑一段检查脚本；镜像没有 sh
// （distroless / scratch）时命令会失败，这时返回 nil：
// 没有 shell 通常也意味着没有 sleep，让它继承镜像入口才是对的。
func (c *ControlPlane) probeKeepAlive(ctx context.Context, image string) *keepAliveSpec {
	script := "for p in " + strings.Join(keepAliveProbePaths, " ") +
		"; do if [ -x \"$p\" ]; then echo \"$p\"; exit 0; fi; done; exit 1"

	probeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	out, err := run(probeCtx, c.bin(), "run", "--rm", "--network", "none",
		"--entrypoint", "/bin/sh", image, "-c", script)
	if err != nil {
		// 探测本身失败（没有 sh / 镜像不可用）：当作「没有可用常驻命令」，
		// 由调用方退回继承镜像入口。这里不算错误，只在日志里说明。
		return nil
	}
	path := strings.TrimSpace(out)
	if i := strings.IndexAny(path, "\r\n"); i >= 0 {
		path = strings.TrimSpace(path[:i])
	}
	return keepAliveFromPath(path)
}

// applyKeepAlive 给「没有命令」的服务补上常驻命令。
//
// 只动 command 与 entrypoint 都没显式指定的服务；对这类服务：
//   - 探测到可用二进制 → 覆写 entrypoint + command（拼成绝对路径调用）；
//   - 探测不到 → 保持原样（继承镜像自带入口），并记一条日志说明原因。
func (c *ControlPlane) applyKeepAlive(ctx context.Context, topo *Topology) {
	if topo == nil {
		return
	}
	for i := range topo.Services {
		s := &topo.Services[i]
		if len(s.Command) > 0 || len(s.Entrypoint) > 0 {
			continue
		}
		spec := c.keepAliveFor(ctx, s.Image)
		if spec == nil {
			c.logf("镜像 %s 里既没有 sleep/tail 也没有 sh，无法注入常驻命令；"+
				"改为继承镜像自带入口（可能随之立即退出，请检查镜像入口行为）", s.Image)
			continue
		}
		s.Entrypoint = append([]string(nil), spec.Entrypoint...)
		s.Command = append([]string(nil), spec.Command...)
		c.logf("容器 %s 用常驻命令 %s（镜像 %s）", s.Name, spec.Label, s.Image)
	}
}

// logf 写一条控制面日志（未设置回调时静默）。
func (c *ControlPlane) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// ExitDetail 汇总一个容器的退出信息，用于「容器没在跑」时的错误说明。
//
// 常驻命令失效（例如镜像里没有 sleep）时，容器会立刻退出并留下 127/126；
// 只报「未处于运行状态」没法定位，所以把退出码和最近几行日志一起带上。
func (c *ControlPlane) ExitDetail(ctx context.Context, name string) string {
	info, err := run(ctx, c.bin(), "inspect", "-f",
		"{{.State.Status}}|{{.State.ExitCode}}", name)
	if err != nil {
		return ""
	}
	parts := strings.SplitN(strings.TrimSpace(info), "|", 2)
	status, code := parts[0], ""
	if len(parts) == 2 {
		code = parts[1]
	}

	logs, _ := run(ctx, c.bin(), "logs", "--tail", "5", name)
	logs = strings.TrimSpace(logs)
	// docker 把容器的 stderr 也并进来，这里统一压成一行，避免刷屏。
	logs = strings.Join(strings.Fields(logs), " ")
	if len(logs) > 300 {
		logs = logs[:300] + "…"
	}

	var b strings.Builder
	if code != "" && code != "0" {
		b.WriteString("，exit=" + code)
	} else if status != "" {
		b.WriteString("，status=" + status)
	}
	if logs != "" {
		b.WriteString("；最近日志：" + logs)
	}
	if b.Len() == 0 {
		return ""
	}
	return "（" + strings.TrimPrefix(b.String(), "，") + "）"
}
