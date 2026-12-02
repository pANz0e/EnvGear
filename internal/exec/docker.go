package exec

import (
	"context"
	"fmt"
	"io"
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
	res, err := runCaptured(cctx, cmd, spec)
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
	res, err := runCaptured(cctx, cmd, spec)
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

// runCaptured 执行命令并收集输出。
//
// 关键：stdout/stderr 直接写**文件**，不走 exec.Cmd 的隐式管道。
//
// 为什么必须这样：如果 Stdout 是一个非 *os.File 的 writer，exec.Cmd 会创建
// os.Pipe 并起一个 goroutine 拷贝；cmd.Wait 要等这个 goroutine 读到 EOF。
// 一旦命令在容器里留下了孙子进程（daemon、后台服务、setsid 的子进程），它们会
// 继承写端，父进程退出后 EOF 永远不来，Wait 就永远阻塞——这就是之前后台任务
// 经常卡死的根因。写文件没有管道，Wait 只等父进程本身。
// RunCaptured 执行一个由调用方构造好的命令，输出直接落文件后再读回。
//
// 供 tools.shell 这类需要自定义 shell 与环境的调用方复用：只要走这里，
// 就不会出现 exec.Cmd 隐式管道导致的「孙子进程继承写端、Wait 永不返回」。
func RunCaptured(ctx context.Context, cmd *exec.Cmd, spec Spec) (Result, error) {
	return runCaptured(ctx, cmd, withDefaults(spec))
}

func runCaptured(ctx context.Context, cmd *exec.Cmd, spec Spec) (Result, error) {
	stdoutPath, stderrPath, cleanup, err := captureFiles(spec.OutDir)
	if err != nil {
		return Result{}, err
	}
	defer cleanup()

	stdoutFile, err := os.Create(stdoutPath)
	if err != nil {
		return Result{}, fmt.Errorf("创建 stdout 捕获文件失败: %w", err)
	}
	defer stdoutFile.Close()
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		return Result{}, fmt.Errorf("创建 stderr 捕获文件失败: %w", err)
	}
	defer stderrFile.Close()

	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	setProcessGroup(cmd)

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var runErr error
	timedOut := false
	select {
	case runErr = <-done:
	case <-ctx.Done():
		// 先杀整个进程组：只杀父进程会把孙子进程留成孤儿，继续占用文件/端口。
		killProcessTree(cmd)
		select {
		case runErr = <-done:
		case <-time.After(5 * time.Second):
			runErr = fmt.Errorf("进程在强制终止后仍未退出")
		}
	case <-time.After(spec.Timeout):
		timedOut = true
		killProcessTree(cmd)
		select {
		case runErr = <-done:
		case <-time.After(5 * time.Second):
			runErr = fmt.Errorf("进程在超时强制终止后仍未退出")
		}
	}

	_ = stdoutFile.Close()
	_ = stderrFile.Close()

	stdout, _ := readCapture(stdoutPath, hardCaptureSize)
	stderr, _ := readCapture(stderrPath, hardCaptureSize)

	res := Result{
		Stdout:     stdout,
		Stderr:     stderr,
		StdoutPath: "",
		StderrPath: "",
		ExitCode:   0,
		TimedOut:   timedOut,
		Duration:   time.Since(start),
	}
	if spec.OutDir != "" {
		res.StdoutPath = stdoutPath
		res.StderrPath = stderrPath
	}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	res.Summary = buildSummary(res.Stdout, res.Stderr, res.ExitCode, spec.SummaryBytes)
	return res, runErr
}

// captureFiles 返回 stdout/stderr 的捕获文件路径与清理函数。
//
// 指定 OutDir 时直接写日志文件；否则用临时文件，读完即删。
func captureFiles(outDir string) (stdout, stderr string, cleanup func(), err error) {
	if outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return "", "", nil, err
		}
		return filepath.Join(outDir, "stdout.log"), filepath.Join(outDir, "stderr.log"), func() {}, nil
	}
	dir, err := os.MkdirTemp("", "envgear-exec-")
	if err != nil {
		return "", "", nil, err
	}
	return filepath.Join(dir, "stdout.log"), filepath.Join(dir, "stderr.log"),
		func() { _ = os.RemoveAll(dir) }, nil
}

// readCapture 读取捕获文件，最多 limit 字节。
func readCapture(path string, limit int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if limit <= 0 {
		limit = hardCaptureSize
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", err
	}
	if info, statErr := f.Stat(); statErr == nil && info.Size() > limit {
		return string(b) + "\n...[完整输出超过内存上限，已截断；完整日志见落盘文件]", nil
	}
	return string(b), nil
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
