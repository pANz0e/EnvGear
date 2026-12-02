package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	eg "envgear/internal/exec"
)

// ShellOptions 是 shell 兜底工具的配置。
type ShellOptions struct {
	Enabled        bool
	TimeoutSec     int
	MaxOutputBytes int
	// PreferBash 在 Windows 上强制使用 bash。默认用 PowerShell：
	// 本机的 bash 往往指向 WSL，工作目录会被映射到 /mnt/… 而不是 Windows 路径，
	// 容易让模型看到与项目根不一致的路径，反而制造困惑。
	PreferBash bool
}

// ShellTool 在宿主机上执行一条 shell 命令。
//
// 定位是**兜底**：专用工具（fs_* / web_* / download / unpack）覆盖不到的边角场景才用它。
// 规划阶段它跑在宿主机的工作目录里；后续执行阶段的 worker 会换成容器内的 exec。
//
// 安全边界（刻意保守）：
//   - 工作目录被限制在允许的根目录内；
//   - 明显破坏性的命令片段直接拒绝执行；
//   - 子进程环境里剥离所有 API Key / Token / Secret，避免被脚本打印或上传；
//   - 有超时与输出上限。
//
// 这些是「防误伤」而不是沙箱。真正的隔离靠后续的容器。
type ShellTool struct {
	env       *Env
	opts      ShellOptions
	shellName string
}

// NewShellTool 创建 shell 工具。
func NewShellTool(env *Env, opts ShellOptions) *ShellTool {
	if opts.TimeoutSec <= 0 {
		opts.TimeoutSec = 120
	}
	if opts.MaxOutputBytes <= 0 {
		opts.MaxOutputBytes = 64 << 10
	}
	name, _ := shellInvocationWith("", opts.PreferBash)
	return &ShellTool{env: env, opts: opts, shellName: name}
}

func (t *ShellTool) Name() string { return "shell" }
func (t *ShellTool) Slow() bool   { return true }
func (t *ShellTool) Description() string {
	hint := "命令语法为 POSIX sh（支持 &&、管道、>/dev/null）"
	if runtime.GOOS == "windows" && !strings.Contains(t.shellName, "bash") {
		hint = "命令语法为 PowerShell（用 ; 分隔语句，不支持 bash 的 && 与 2>/dev/null，" +
			"筛选用 Select-Object / Where-Object）"
	}
	return "在宿主机工作目录执行一条 shell 命令，返回退出码与合并输出。**仅作兜底**：" +
		"优先使用 fs_list / fs_read / fs_grep / web_fetch / download / unpack 这些专用工具。" +
		hint + "。工作目录被限制在当前项目根内，破坏性命令会被拒绝；子进程拿不到任何 API 密钥。"
}

func (t *ShellTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"command":{"type":"string","description":"要执行的命令（单条，可以是管道）"},` +
		`"workdir":{"type":"string","description":"相对项目根的目录，默认根目录"},` +
		`"timeout_sec":{"type":"integer","description":"超时秒数，默认取配置值"}},` +
		`"required":["command"]}`
}

type shellArgs struct {
	Command    string `json:"command"`
	Workdir    string `json:"workdir"`
	TimeoutSec int    `json:"timeout_sec"`
}

func (t *ShellTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a shellArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	cmdText := strings.TrimSpace(a.Command)
	if cmdText == "" {
		return "", fmt.Errorf("command 不能为空")
	}
	if pat := findDeniedPattern(cmdText); pat != "" {
		return "", fmt.Errorf("命令包含被拒绝的破坏性片段 %q，已阻止执行。"+
			"本工具只用于兜底检查，不允许执行会破坏宿主机的操作", pat)
	}

	dir, err := t.env.SafePath(a.Workdir)
	if err != nil {
		return "", err
	}

	timeout := t.opts.TimeoutSec
	if a.TimeoutSec > 0 && a.TimeoutSec < timeout {
		timeout = a.TimeoutSec
	}
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	name, args := shellInvocationWith(cmdText, t.opts.PreferBash)
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = sanitizedEnv()

	start := time.Now()
	res, runErr := eg.RunCaptured(cctx, cmd, eg.Spec{
		Timeout:      time.Duration(timeout) * time.Second,
		SummaryBytes: t.opts.MaxOutputBytes,
	})
	elapsed := time.Since(start).Round(time.Millisecond)

	if cctx.Err() == context.DeadlineExceeded || res.TimedOut {
		return "", fmt.Errorf("命令执行超过 %d 秒被中止。若这是长时间的构建/下载，"+
			"请改用 background_run 把它放到后台；若是 `docker run` 起的服务一直不退，"+
			"容器可能仍在运行，请先用 `docker ps` 找到并 `docker rm -f` 清理，"+
			"再改成 `docker run -d` + `docker exec` + `docker rm -f`", timeout)
	}

	if runErr != nil {
		var exitErr *exec.ExitError
		if !asExitError(runErr, &exitErr) {
			return "", fmt.Errorf("命令无法执行（shell 不存在或参数非法）: %w", runErr)
		}
	}

	exit := res.ExitCode
	var buf bytes.Buffer
	writer := &capWriter{w: &buf, limit: t.opts.MaxOutputBytes}
	_, _ = writer.Write([]byte(res.Stdout))
	_, _ = writer.Write([]byte(res.Stderr))

	head := fmt.Sprintf("[shell] shell=%s exit=%d duration=%s", name, exit, elapsed)
	if writer.truncated {
		head += fmt.Sprintf(" (输出超过 %d 字节已截断)", t.opts.MaxOutputBytes)
	}
	out := strings.TrimRight(buf.String(), "\n")
	if out == "" {
		out = "（无输出）"
	}
	return head + "\n" + out, nil
}

// capWriter 限制写入总量，避免一条命令把内存和上下文一起撑爆。
type capWriter struct {
	w         *bytes.Buffer
	limit     int
	truncated bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.w.Len() >= c.limit {
		c.truncated = true
		return len(p), nil
	}
	room := c.limit - c.w.Len()
	if len(p) > room {
		c.w.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	return c.w.Write(p)
}

// shellInvocationWith 按当前平台选择 shell。
//
// Windows 默认用 PowerShell：它与 Windows 路径一致，工作目录不会在
// /mnt/… 与 G:\… 之间错位。只有显式要求（PreferBash）时才用 bash。
// 其它平台用 sh -c。
func shellInvocationWith(command string, preferBash bool) (string, []string) {
	if runtime.GOOS == "windows" {
		if preferBash {
			if p, err := exec.LookPath("bash"); err == nil {
				return p, []string{"-lc", command}
			}
		}
		if p, err := exec.LookPath("pwsh"); err == nil {
			return p, []string{"-NoProfile", "-NonInteractive", "-Command", command}
		}
		return "powershell", []string{"-NoProfile", "-NonInteractive", "-Command", command}
	}
	return "sh", []string{"-c", command}
}

// deniedPatterns 是明显会破坏宿主机或逃出工作目录的片段。
// 刻意保持短小：这里防的是误伤，不是恶意（恶意要靠容器隔离）。
var deniedPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\brm\s+-[a-z]*[rf][a-z]*\s+/(\s|$)`),
	regexp.MustCompile(`(?i)\bmkfs(\.|\s)`),
	regexp.MustCompile(`(?i)\bdd\b[^\n]*\bof=/dev/`),
	regexp.MustCompile(`(?i)\b(shutdown|reboot|halt|poweroff)\b`),
	regexp.MustCompile(`(?i):\s*\(\s*\)\s*\{`),  // fork bomb
	regexp.MustCompile(`(?i)\bformat\s+[a-z]:`), // Windows 格式化
	regexp.MustCompile(`(?i)\bdel\s+/[fsq][^\n]*[a-z]:\\`),
	regexp.MustCompile(`(?i)\bremove-item\b[^\n]*-recurse[^\n]*[a-z]:\\`),
	regexp.MustCompile(`(?i)\breg\s+delete\s+hklm`),
	regexp.MustCompile(`(?i)\bchmod\s+-r\s+777\s+/\s*$`),
	regexp.MustCompile(`(?i)>\s*/dev/(sd|nvme|disk)`),
}

// reDBShutdown 允许「在容器里关闭数据库」这类诊断命令。
// 例如 docker run ... mysqladmin shutdown；它关闭的是容器内的临时 mysqld，
// 不是宿主机。deniedPatterns 里的 shutdown 仍会拦住真正的宿主机关机。
var reDBShutdown = regexp.MustCompile(`(?i)\b(mysqladmin|mariadb-admin)\b[^\n]*\bshutdown\b`)

func findDeniedPattern(command string) string {
	if reDBShutdown.MatchString(command) {
		return ""
	}
	for _, re := range deniedPatterns {
		if loc := re.FindString(command); loc != "" {
			return loc
		}
	}
	return ""
}

// sanitizedEnv 剥离密钥类环境变量，避免被脚本打印进日志或上传到外部。
func sanitizedEnv() []string {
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
	return out
}

// asExitError 是 errors.As 的薄包装。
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
