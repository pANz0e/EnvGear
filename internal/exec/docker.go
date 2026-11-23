package exec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// isWindows 判断当前平台。
func isWindows() bool { return runtime.GOOS == "windows" }

// DockerRunner 通过 docker exec 在容器内执行命令。
//
// 约定：命令一律交给容器内的 `sh -lc` 解释。
// 用 -l（登录 shell）是为了读到 /etc/profile 里的 PATH 设置；
// 但计划里的探针仍然必须写绝对路径，不能依赖 worker 临时 export 的变量
// （worker 的 export 不会保留到下一次 exec）。
type DockerRunner struct {
	// DockerBin 缺省为 "docker"。
	DockerBin string
	// Shell 缺省为 "sh"。
	Shell string
}

// NewDockerRunner 创建容器执行器。
func NewDockerRunner() *DockerRunner {
	return &DockerRunner{DockerBin: "docker", Shell: "sh"}
}

// Run 在容器内执行命令。
func (d *DockerRunner) Run(ctx context.Context, spec Spec) (Result, error) {
	spec = withDefaults(spec)
	if strings.TrimSpace(spec.Cmd) == "" {
		return Result{}, fmt.Errorf("命令为空")
	}
	if spec.Target == "" || spec.Target == ControlTarget {
		// 目标没写容器名时按宿主机处理，避免静默跑到 docker exec 上。
		return NewLocalRunner().Run(ctx, spec)
	}

	bin := d.DockerBin
	if bin == "" {
		bin = "docker"
	}
	shell := d.Shell
	if shell == "" {
		shell = "sh"
	}

	cctx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, bin, "exec", spec.Target, shell, "-lc", spec.Cmd)
	start := time.Now()
	res, err := runCaptured(cmd, spec)
	res.Duration = time.Since(start)
	if cctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		return res, nil
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !asExitError(err, &exitErr) {
			return res, fmt.Errorf("docker exec 无法执行（容器 %s 可能未运行）: %w", spec.Target, err)
		}
		// 非零退出是正常观测，不是执行器错误。
	}
	return res, nil
}

// LocalRunner 在宿主机上执行命令（用于 @control 目标）。
type LocalRunner struct {
	// Shell 在 Windows 上缺省用 powershell，其它平台用 sh。
	Shell       string
	WorkDirRoot string
}

// NewLocalRunner 创建宿主机执行器。
func NewLocalRunner() *LocalRunner { return &LocalRunner{} }

// Run 在宿主机执行命令。
func (l *LocalRunner) Run(ctx context.Context, spec Spec) (Result, error) {
	spec = withDefaults(spec)
	if strings.TrimSpace(spec.Cmd) == "" {
		return Result{}, fmt.Errorf("命令为空")
	}

	name, args := hostShell(spec.Cmd, l.Shell)
	cctx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, name, args...)
	if l.WorkDirRoot != "" {
		cmd.Dir = l.WorkDirRoot
	}
	cmd.Env = hostEnv()

	start := time.Now()
	res, err := runCaptured(cmd, spec)
	res.Duration = time.Since(start)
	if cctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		return res, nil
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !asExitError(err, &exitErr) {
			return res, fmt.Errorf("宿主机命令无法执行: %w", err)
		}
	}
	return res, nil
}

// runCaptured 执行命令并收集输出。完整输出落盘（若指定 OutDir），同时保留内存副本供断言使用。
func runCaptured(cmd *exec.Cmd, spec Spec) (Result, error) {
	stdout := newCaptureBuffer()
	stderr := newCaptureBuffer()

	var stdoutPath, stderrPath string
	var files []*os.File
	if spec.OutDir != "" {
		if err := os.MkdirAll(spec.OutDir, 0o755); err == nil {
			if f, err := os.Create(filepath.Join(spec.OutDir, "stdout.log")); err == nil {
				stdoutPath = f.Name()
				files = append(files, f)
				cmd.Stdout = multiWrite(f, stdout)
			} else {
				cmd.Stdout = stdout
			}
			if f, err := os.Create(filepath.Join(spec.OutDir, "stderr.log")); err == nil {
				stderrPath = f.Name()
				files = append(files, f)
				cmd.Stderr = multiWrite(f, stderr)
			} else {
				cmd.Stderr = stderr
			}
		}
	}
	if cmd.Stdout == nil {
		cmd.Stdout = stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = stderr
	}

	runErr := cmd.Run()
	for _, f := range files {
		_ = f.Close()
	}

	res := Result{
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
		ExitCode:   0,
	}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	res.Summary = buildSummary(res.Stdout, res.Stderr, res.ExitCode, spec.SummaryBytes)
	return res, runErr
}

// buildSummary 组装给模型看的摘要：退出码 + 头部 + 尾部。
func buildSummary(stdout, stderr string, exit int, limit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit=%d\n", exit)
	if s := strings.TrimSpace(stderr); s != "" {
		fmt.Fprintf(&b, "--- stderr ---\n%s\n", summarize(s, limit/2))
	}
	if s := strings.TrimRight(stdout, "\r\n"); s != "" {
		fmt.Fprintf(&b, "--- stdout ---\n%s\n", summarize(s, limit))
	} else if stderr == "" {
		b.WriteString("（无输出）\n")
	}
	return b.String()
}

func multiWrite(f *os.File, buf *captureBuffer) *fanout {
	return &fanout{writers: []writer{f, buf}}
}

type writer interface {
	Write([]byte) (int, error)
}

type fanout struct{ writers []writer }

func (f *fanout) Write(p []byte) (int, error) {
	for _, w := range f.writers {
		if _, err := w.Write(p); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// hostShell 按平台挑选宿主机 shell。
func hostShell(command, override string) (string, []string) {
	if override != "" {
		if isWindows() {
			return override, []string{"-lc", command}
		}
		return override, []string{"-c", command}
	}
	if isWindows() {
		if p, err := exec.LookPath("pwsh"); err == nil {
			return p, []string{"-NoProfile", "-NonInteractive", "-Command", command}
		}
		return "powershell", []string{"-NoProfile", "-NonInteractive", "-Command", command}
	}
	return "sh", []string{"-c", command}
}

// hostEnv 剥离密钥类环境变量，避免被命令打印或上传。
func hostEnv() []string {
	keys := []string{"API_KEY", "APIKEY", "SECRET", "TOKEN", "PASSWORD", "CREDENTIAL"}
	prefixes := []string{"DEEPSEEK_", "GLM_", "DASHSCOPE_", "OPENAI_", "ANTHROPIC_"}
	var out []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		drop := false
		for _, k := range keys {
			if strings.Contains(upper, k) {
				drop = true
				break
			}
		}
		if !drop {
			for _, p := range prefixes {
				if strings.HasPrefix(upper, p) {
					drop = true
					break
				}
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	// 容器/宿主执行时保持 UTF-8 输出，便于中文日志。
	out = append(out, "LANG=C.UTF-8", "LC_ALL=C.UTF-8")
	return out
}

func asExitError(err error, target **exec.ExitError) bool {
	for err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
