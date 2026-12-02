package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestShellRunsCommand(t *testing.T) {
	dir := t.TempDir()
	env := &Env{RootDir: dir, StagingDir: dir, Limits: DefaultLimits()}
	tool := NewShellTool(env, ShellOptions{Enabled: true, TimeoutSec: 20, MaxOutputBytes: 4096})

	out, err := tool.Run(context.Background(), json.RawMessage(`{"command":"echo envgear-shell-ok"}`))
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if !strings.Contains(out, "envgear-shell-ok") {
		t.Errorf("输出里应包含命令结果:\n%s", out)
	}
	if !strings.Contains(out, "exit=0") {
		t.Errorf("应报告退出码:\n%s", out)
	}
}

func TestShellReportsNonZeroExit(t *testing.T) {
	dir := t.TempDir()
	env := &Env{RootDir: dir, StagingDir: dir, Limits: DefaultLimits()}
	tool := NewShellTool(env, ShellOptions{Enabled: true, TimeoutSec: 20, MaxOutputBytes: 4096})

	// 退出码非 0 不是工具的「错误」，而是结果的一部分，必须如实报告。
	out, err := tool.Run(context.Background(), json.RawMessage(`{"command":"exit 3"}`))
	if err != nil {
		t.Fatalf("非零退出不应返回工具错误: %v", err)
	}
	if !strings.Contains(out, "exit=3") {
		t.Errorf("应报告 exit=3:\n%s", out)
	}
}

// 破坏性命令必须被拦截：这里防的是误伤宿主机的操作。
func TestShellBlocksDestructiveCommands(t *testing.T) {
	cases := []string{
		"rm -rf /",
		"rm -fr /",
		"dd if=/dev/zero of=/dev/sda",
		"mkfs.ext4 /dev/sdb1",
		"shutdown -h now",
		"reboot",
		"format c:",
	}
	for _, c := range cases {
		if pat := findDeniedPattern(c); pat == "" {
			t.Errorf("应当拦截: %s", c)
		}
	}
}

// 常见但无害的命令不能被误拦。
func TestShellAllowsNormalCommands(t *testing.T) {
	cases := []string{
		"grep -rn foo .",
		"cat README.md",
		"ls -la",
		"go build ./...",
		"curl -sSL https://example.com/x.tar.gz -o x.tar.gz",
		"rm -rf ./build",
		"docker compose config",
	}
	for _, c := range cases {
		if pat := findDeniedPattern(c); pat != "" {
			t.Errorf("不该拦截 %q（命中片段 %q）", c, pat)
		}
	}
}

func TestShellRestrictsWorkdir(t *testing.T) {
	dir := t.TempDir()
	env := &Env{RootDir: dir, StagingDir: filepath.Join(dir, "staging"), Limits: DefaultLimits()}
	tool := NewShellTool(env, ShellOptions{Enabled: true, TimeoutSec: 10, MaxOutputBytes: 1024})

	_, err := tool.Run(context.Background(), json.RawMessage(`{"command":"echo hi","workdir":"../../"}`))
	if err == nil {
		t.Fatal("越界的工作目录应当被拒绝")
	}
	if !strings.Contains(err.Error(), "越界") {
		t.Errorf("错误信息应说明越界: %v", err)
	}
}

func TestSanitizedEnvDropsSecrets(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "sk-should-not-leak")
	t.Setenv("MY_SECRET_VALUE", "topsecret")
	t.Setenv("SOME_TOKEN", "tok")
	t.Setenv("ENVGEAR_TEST_PLAIN", "plain-value")

	env := sanitizedEnv()
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "sk-should-not-leak") {
		t.Error("API key 不应出现在子进程环境里")
	}
	if strings.Contains(joined, "topsecret") {
		t.Error("SECRET 类变量不应出现")
	}
	if strings.Contains(joined, "tok") && strings.Contains(joined, "SOME_TOKEN") {
		t.Error("TOKEN 类变量不应出现")
	}
	if !strings.Contains(joined, "ENVGEAR_TEST_PLAIN=plain-value") {
		t.Error("普通变量应当保留")
	}
}

func TestCapWriterTruncates(t *testing.T) {
	var buf bytes.Buffer
	w := &capWriter{w: &buf, limit: 10}

	n, err := w.Write([]byte("0123456789ABCDEF"))
	if err != nil {
		t.Fatal(err)
	}
	if n != 16 {
		t.Errorf("应报告写入全部字节，实际 %d", n)
	}
	if buf.Len() != 10 {
		t.Errorf("缓冲区应被限制在 10 字节，实际 %d", buf.Len())
	}
	if !w.truncated {
		t.Error("应当标记为已截断")
	}
}

func TestShellDescriptionMentionsFallback(t *testing.T) {
	dir := t.TempDir()
	env := &Env{RootDir: dir, StagingDir: dir, Limits: DefaultLimits()}
	tool := NewShellTool(env, ShellOptions{Enabled: true})
	if !strings.Contains(tool.Description(), "兜底") {
		t.Error("描述里应说明这是兜底工具，避免模型优先使用它")
	}
	if tool.Name() != "shell" {
		t.Errorf("工具名应为 shell，实际 %s", tool.Name())
	}
	if !tool.Slow() {
		t.Error("shell 应标记为慢操作，便于放进后台执行")
	}
}

// 前台命令挂住时必须在超时后返回，而不是等它自己退出。
// 这条覆盖的是「exec.Cmd 隐式管道 + 孙子进程占管道」导致的永久阻塞回归。
func TestShellTimeoutReturns(t *testing.T) {
	dir := t.TempDir()
	env := &Env{RootDir: dir, StagingDir: dir, Limits: DefaultLimits()}
	tool := NewShellTool(env, ShellOptions{Enabled: true, TimeoutSec: 1, MaxOutputBytes: 4096})

	cmd := `sleep 20`
	if runtime.GOOS == "windows" {
		cmd = `Start-Sleep -Seconds 20`
	}
	start := time.Now()
	_, err := tool.Run(context.Background(), json.RawMessage(`{"command":`+strconv.Quote(cmd)+`}`))
	if err == nil {
		t.Fatal("超时命令应当返回错误")
	}
	if !strings.Contains(err.Error(), "超过") {
		t.Errorf("错误信息应说明超时: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("超时应在数秒内返回，实际 %s", elapsed)
	}
}

// 输出截断的机制由 capWriter 单测覆盖；这里不再用跨平台差异大的 shell 循环验证。
func TestShellEmptyCommandRejected(t *testing.T) {
	dir := t.TempDir()
	env := &Env{RootDir: dir, StagingDir: dir, Limits: DefaultLimits()}
	tool := NewShellTool(env, ShellOptions{Enabled: true})
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"command":"   "}`)); err == nil {
		t.Fatal("空命令应当被拒绝")
	}
}
