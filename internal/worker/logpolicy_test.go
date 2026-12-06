package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"envgear/internal/exec"
)

type captureRunner struct {
	exit int
	size int
}

func (r captureRunner) Run(_ context.Context, spec exec.Spec) (exec.Result, error) {
	var out, errPath string
	if spec.OutDir != "" {
		if err := os.MkdirAll(spec.OutDir, 0o755); err != nil {
			return exec.Result{}, err
		}
		out = filepath.Join(spec.OutDir, "stdout.log")
		errPath = filepath.Join(spec.OutDir, "stderr.log")
		body := strings.Repeat("x", r.size)
		_ = os.WriteFile(out, []byte(body), 0o644)
		_ = os.WriteFile(errPath, nil, 0o644)
	}
	return exec.Result{
		ExitCode:   r.exit,
		Stdout:     "ok",
		Summary:    "ok",
		StdoutPath: out,
		StderrPath: errPath,
	}, nil
}

func newPolicyTool(t *testing.T, runner exec.Runner, policy string, max int64) (*ShellTool, string) {
	t.Helper()
	root := t.TempDir()
	cmds := filepath.Join(root, "cmds")
	tool := NewShellTool(runner, "c1", cmds, root, 0, 0)
	tool.SetLogPolicy(policy, max)
	return tool, cmds
}

func TestWorkerCmdLogPolicyFailuresDropsSuccess(t *testing.T) {
	tool, cmds := newPolicyTool(t, captureRunner{exit: 0, size: 100}, "failures", 1<<20)
	out, err := tool.Run(context.Background(), []byte(`{"command":"true","kind":"probe","dockerfile":"exclude"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "full_log") {
		t.Errorf("成功命令不应再给 full_log:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(cmds, "cmd-001")); !os.IsNotExist(err) {
		t.Errorf("成功命令的日志目录应被删除，stat err=%v", err)
	}
}

func TestWorkerCmdLogPolicyFailuresKeepsFailure(t *testing.T) {
	tool, cmds := newPolicyTool(t, captureRunner{exit: 1, size: 100}, "failures", 1<<20)
	out, err := tool.Run(context.Background(), []byte(`{"command":"false","kind":"probe"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "full_log") {
		t.Errorf("失败命令应保留 full_log:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(cmds, "cmd-001", "stdout.log")); err != nil {
		t.Errorf("失败命令的日志应保留: %v", err)
	}
}

func TestWorkerCmdLogPolicyOff(t *testing.T) {
	tool, cmds := newPolicyTool(t, captureRunner{exit: 1, size: 100}, "off", 1<<20)
	if _, err := tool.Run(context.Background(), []byte(`{"command":"false","kind":"probe"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cmds, "cmd-001")); !os.IsNotExist(err) {
		t.Errorf("off 策略不应创建日志目录，stat err=%v", err)
	}
}

func TestTruncateCaptureFileKeepsHeadAndTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout.log")
	body := strings.Repeat("A", 5000) + "TAIL-MARKER" + strings.Repeat("B", 5000)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	truncateCaptureFile(path, 2048)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if len(got) > 4096 {
		t.Errorf("截断后仍过大: %d", len(got))
	}
	if !strings.Contains(got, "截断") {
		t.Errorf("应包含截断标记")
	}
	if !strings.HasSuffix(got, strings.Repeat("B", 100)) {
		t.Errorf("应保留尾部")
	}
}
