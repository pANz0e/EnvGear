package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"envgear/internal/contracts"
)

func writeTempLog(t *testing.T, dir, name string, lines []string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadLogReturnsRequestedRange(t *testing.T) {
	dir := t.TempDir()
	lines := make([]string, 0, 200)
	for i := 1; i <= 200; i++ {
		lines = append(lines, "line-"+itoa(i))
	}
	path := writeTempLog(t, dir, "cmd-001/stdout.log", lines)

	tool := NewLogReadTool(dir)
	out, err := tool.Run(context.Background(), json.RawMessage(
		`{"path":"`+filepath.ToSlash(path)+`","offset":50,"limit":3}`))
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if !strings.Contains(out, "line-50") || !strings.Contains(out, "line-52") {
		t.Errorf("应返回第 50-52 行:\n%s", out)
	}
	if strings.Contains(out, "line-53") {
		t.Errorf("不应超过 limit:\n%s", out)
	}
}

func TestReadLogRejectsPathEscape(t *testing.T) {
	dir := t.TempDir()
	tool := NewLogReadTool(dir)
	_, err := tool.Run(context.Background(), json.RawMessage(`{"path":"../../etc/passwd"}`))
	if err == nil {
		t.Fatal("越界路径应当被拒绝")
	}
	if !strings.Contains(err.Error(), "越界") {
		t.Errorf("错误信息应说明越界: %v", err)
	}
}

func TestGrepLogFindsMatches(t *testing.T) {
	dir := t.TempDir()
	path := writeTempLog(t, dir, "cmd-002/stdout.log", []string{
		"configure: ok",
		"error: missing libssl",
		"make: ok",
		"error: undefined reference",
	})
	tool := NewLogGrepTool(dir)
	out, err := tool.Run(context.Background(), json.RawMessage(
		`{"path":"`+filepath.ToSlash(path)+`","pattern":"error"}`))
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if !strings.Contains(out, "missing libssl") || !strings.Contains(out, "undefined reference") {
		t.Errorf("应命中两条错误行:\n%s", out)
	}
	if strings.Contains(out, "configure: ok") {
		t.Errorf("不应命中非错误行:\n%s", out)
	}
}

func TestGrepLogReportsNoMatch(t *testing.T) {
	dir := t.TempDir()
	path := writeTempLog(t, dir, "x.log", []string{"a", "b"})
	tool := NewLogGrepTool(dir)
	out, err := tool.Run(context.Background(), json.RawMessage(
		`{"path":"`+filepath.ToSlash(path)+`","pattern":"zzz"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "未命中") {
		t.Errorf("应说明未命中:\n%s", out)
	}
}

func TestGrepLogInvalidRegex(t *testing.T) {
	dir := t.TempDir()
	path := writeTempLog(t, dir, "x.log", []string{"a"})
	tool := NewLogGrepTool(dir)
	if _, err := tool.Run(context.Background(), json.RawMessage(
		`{"path":"`+filepath.ToSlash(path)+`","pattern":"("}`)); err == nil {
		t.Fatal("非法正则应当报错")
	}
}

func TestAssembleRegistryHasThreeTools(t *testing.T) {
	dir := t.TempDir()
	shell := NewShellTool(nil, "c1", dir, dir, 0, 0)
	reg := AssembleRegistry(shell, dir)
	names := strings.Join(reg.Names(), ",")
	for _, want := range []string{"grep_log", "read_log", "shell"} {
		if !strings.Contains(names, want) {
			t.Errorf("工具集应包含 %s，实际 %s", want, names)
		}
	}
	// worker 不该有联网/物料工具，避免它自己去重下源码。
	for _, forbidden := range []string{"web_fetch", "download", "git_clone", "web_search"} {
		if strings.Contains(names, forbidden) {
			t.Errorf("worker 不该有 %s 工具", forbidden)
		}
	}
}

func TestBuildStageMessageIncludesProbesAndFailure(t *testing.T) {
	stage := &contracts.Stage{
		ID:        "v2",
		Container: "web",
		After:     []string{"v1"},
		Goal:      "编译并安装",
		PreCheck: []contracts.Probe{{
			Cmd:    "test -x /usr/bin/gcc",
			Expect: contracts.Expect{ExitCode: intPtr(0)},
		}},
		Hint:    "在 /src 里解包后 make install",
		MustNot: []string{"不要重新下载源码"},
		Phase:   "build",
		Check: []contracts.Probe{{
			Cmd:    "/usr/local/bin/app -v",
			Expect: contracts.Expect{ExitCode: intPtr(0), StdoutMatches: `1\.0`},
		}},
	}
	req := StageRequest{
		Stage:       stage,
		Attempt:     2,
		MaxAttempts: 3,
		LastReport:  "探针失败：退出码 1",
	}
	msg := buildStageMessage(Spec{Container: "web", WorkRoot: "/root"}, req)

	for _, want := range []string{
		"第 2 次尝试",
		"目标：编译并安装",
		"执行方向：在 /src 里解包后 make install",
		"不要重新下载源码",
		"test -x /usr/bin/gcc",
		"/usr/local/bin/app -v",
		"上一次尝试为什么失败",
		"退出码 1",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("派发消息里应包含 %q:\n%s", want, msg)
		}
	}
}

func intPtr(v int) *int { return &v }

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestParseDockerfileHint(t *testing.T) {
	cases := map[string]DockerfileHint{
		"":        DockerfileUnsure,
		"include": DockerfileInclude,
		"EXCLUDE": DockerfileExclude,
		"unsure":  DockerfileUnsure,
	}
	for in, want := range cases {
		got, err := ParseDockerfileHint(in)
		if err != nil {
			t.Errorf("%q 不应报错: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	if _, err := ParseDockerfileHint("maybe"); err == nil {
		t.Error("非法取值应报错")
	}
}
