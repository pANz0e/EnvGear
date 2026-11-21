// Package preflight 做「开始调度之前」的环境检查。
//
// 设计取向：只拦真正会阻塞执行的问题；能降级的一律降级为警告。
// 开发机不一定装了 docker，所以容器运行时默认只警告，
// 需要严格模式时用 --require-runtime 打开。
package preflight

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Status 是单项检查结果。
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

// Check 是一项检查。
type Check struct {
	Name   string
	Status Status
	Detail string
}

// Report 是检查汇总。
type Report struct {
	Checks []Check
}

// HasFailure 判断是否存在硬失败项。
func (r Report) HasFailure() bool {
	for _, c := range r.Checks {
		if c.Status == StatusFail {
			return true
		}
	}
	return false
}

// Render 渲染成可读文本。
func (r Report) Render() string {
	var b strings.Builder
	for _, c := range r.Checks {
		mark := "✓"
		switch c.Status {
		case StatusWarn:
			mark = "!"
		case StatusFail:
			mark = "✗"
		}
		fmt.Fprintf(&b, "  %s %-22s %s\n", mark, c.Name, c.Detail)
	}
	return b.String()
}

// Options 是检查参数。
type Options struct {
	// RequireRuntime 为 true 时，容器运行时缺失视为硬失败。
	RequireRuntime bool
	// WorkDir 用于可写性检查。
	WorkDir string
	// StagingDir 会被创建以验证可写。
	StagingDir string
	// ConfigPath 与 PromptsDir 用于存在性检查。
	ConfigPath string
	PromptsDir string
	// APIHost 用于网络连通性检查（只做 TCP 连拨，不消耗额度）。
	APIHost string
}

// Run 执行全部检查。
func Run(ctx context.Context, opts Options) Report {
	var r Report
	add := func(name string, st Status, format string, args ...any) {
		r.Checks = append(r.Checks, Check{Name: name, Status: st, Detail: fmt.Sprintf(format, args...)})
	}

	// 1. 工作目录可写
	if opts.WorkDir != "" {
		probe := filepath.Join(opts.WorkDir, ".envgear_write_probe")
		if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
			add("工作目录可写", StatusFail, "%s 不可写: %v", opts.WorkDir, err)
		} else {
			_ = os.Remove(probe)
			add("工作目录可写", StatusOK, "%s", opts.WorkDir)
		}
	}

	// 2. 物料暂存区可创建
	if opts.StagingDir != "" {
		if err := os.MkdirAll(opts.StagingDir, 0o755); err != nil {
			add("物料暂存区", StatusFail, "无法创建 %s: %v", opts.StagingDir, err)
		} else {
			add("物料暂存区", StatusOK, "%s", opts.StagingDir)
		}
	}

	// 3. 配置与提示词
	if opts.ConfigPath != "" {
		if st, err := os.Stat(opts.ConfigPath); err != nil || st.IsDir() {
			add("配置文件", StatusFail, "找不到 %s", opts.ConfigPath)
		} else {
			add("配置文件", StatusOK, "%s", opts.ConfigPath)
		}
	}
	if opts.PromptsDir != "" {
		if st, err := os.Stat(opts.PromptsDir); err != nil || !st.IsDir() {
			add("提示词目录", StatusWarn, "%s 不存在，将只用内嵌提示词", opts.PromptsDir)
		} else {
			add("提示词目录", StatusOK, "%s（磁盘覆盖生效）", opts.PromptsDir)
		}
	}

	// 4. 容器运行时
	dockerVersion, dockerErr := runCmd(ctx, 8*time.Second, "docker", "version", "--format", "{{.Server.Version}}")
	if dockerErr != nil {
		msg := "未检测到可用的 docker"
		if dockerErr == errNotFound {
			msg = "未安装 docker（PATH 里找不到）"
		}
		st := StatusWarn
		if opts.RequireRuntime {
			st = StatusFail
		}
		add("容器运行时 docker", st, "%s；规划阶段不受影响，执行阶段需要", msg)
	} else {
		add("容器运行时 docker", StatusOK, "server %s", dockerVersion)
	}

	if _, err := runCmd(ctx, 8*time.Second, "docker", "compose", "version"); err == nil {
		add("docker compose", StatusOK, "可用")
	} else if _, err := runCmd(ctx, 8*time.Second, "docker-compose", "version"); err == nil {
		add("docker compose", StatusOK, "docker-compose（v1）可用")
	} else {
		st := StatusWarn
		if opts.RequireRuntime {
			st = StatusFail
		}
		add("docker compose", st, "未检测到；拓扑准备阶段会需要")
	}

	// 5. git
	if _, err := runCmd(ctx, 5*time.Second, "git", "--version"); err != nil {
		add("git", StatusWarn, "未安装；git_clone 工具将不可用，只能下载归档")
	} else {
		add("git", StatusOK, "可用")
	}

	// 6. 模型接口连通性（只连端口，不发请求，避免消耗额度）
	if opts.APIHost != "" {
		host := opts.APIHost
		if !strings.Contains(host, ":") {
			host += ":443"
		}
		d := net.Dialer{Timeout: 6 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", host)
		if err != nil {
			add("模型接口连通性", StatusWarn, "%s 连不通（可能需要代理）: %v", host, err)
		} else {
			conn.Close()
			add("模型接口连通性", StatusOK, "%s 可连通", host)
		}
	}

	return r
}

var errNotFound = fmt.Errorf("executable not found")

// runCmd 跑一条短命令并返回 trim 后的输出。
func runCmd(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		if _, lookErr := exec.LookPath(name); lookErr != nil {
			return "", errNotFound
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
