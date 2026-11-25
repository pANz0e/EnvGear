package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestEnv 造一个把 RootDir 指向临时目录的 Env。
func newTestEnv(t *testing.T) *Env {
	t.Helper()
	return &Env{RootDir: t.TempDir(), Limits: DefaultLimits()}
}

// writeFile 在 root 下写一个文件（自动建目录）。
func writeFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindFindsFilesByName(t *testing.T) {
	env := newTestEnv(t)
	writeFile(t, env.RootDir, "go.mod", "module x")
	writeFile(t, env.RootDir, "cmd/app/main.go", "package main")
	writeFile(t, env.RootDir, "internal/a/a.go", "package a")
	writeFile(t, env.RootDir, "docs/readme.md", "# hi")
	writeFile(t, env.RootDir, "node_modules/pkg/go.mod", "should be skipped")

	tool := NewFindTool(env)
	out, err := tool.Run(context.Background(), json.RawMessage(`{"pattern":"go.mod"}`))
	if err != nil {
		t.Fatalf("查找失败: %v", err)
	}
	if !strings.Contains(out, "go.mod") {
		t.Errorf("应找到 go.mod:\n%s", out)
	}
	if strings.Contains(out, "node_modules") {
		t.Errorf("应跳过 node_modules:\n%s", out)
	}
	if strings.Contains(out, "readme.md") {
		t.Errorf("不该命中 readme.md:\n%s", out)
	}
}

func TestFindWildcardAndKind(t *testing.T) {
	env := newTestEnv(t)
	writeFile(t, env.RootDir, "a/one.go", "package a")
	writeFile(t, env.RootDir, "b/two.go", "package b")
	writeFile(t, env.RootDir, "c/three.txt", "x")

	tool := NewFindTool(env)
	out, err := tool.Run(context.Background(), json.RawMessage(`{"pattern":"*.go"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "one.go") || !strings.Contains(out, "two.go") {
		t.Errorf("通配应命中两个 go 文件:\n%s", out)
	}
	if strings.Contains(out, "three.txt") {
		t.Errorf("不该命中 txt:\n%s", out)
	}
	if !strings.Contains(out, "2 条") {
		t.Errorf("应报告命中条数:\n%s", out)
	}

	// kind=dir 只找目录
	out, err = tool.Run(context.Background(), json.RawMessage(`{"pattern":"a","kind":"dir"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "a/") {
		t.Errorf("应把目录标出来:\n%s", out)
	}
}

func TestFindRejectsBadArgs(t *testing.T) {
	env := newTestEnv(t)
	tool := NewFindTool(env)

	if _, err := tool.Run(context.Background(), json.RawMessage(`{"pattern":""}`)); err == nil {
		t.Error("空 pattern 应报错")
	}
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"pattern":"x","kind":"filex"}`)); err == nil {
		t.Error("非法 kind 应报错")
	}
}

func TestFindRespectsRootConfinement(t *testing.T) {
	env := newTestEnv(t)
	tool := NewFindTool(env)
	if _, err := tool.Run(context.Background(), json.RawMessage(
		`{"pattern":"*","path":"../../"}`)); err == nil {
		t.Error("越界路径应被 SafePath 拒绝")
	}
}

func TestListReportsTotals(t *testing.T) {
	env := newTestEnv(t)
	writeFile(t, env.RootDir, "a.txt", strings.Repeat("x", 100))
	writeFile(t, env.RootDir, "sub/b.txt", strings.Repeat("y", 200))

	tool := NewListTool(env)
	out, err := tool.Run(context.Background(), json.RawMessage(`{"depth":3}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "共 2 个文件") {
		t.Errorf("应给出文件总数（相当于 du 的口径）:\n%s", out)
	}
	if !strings.Contains(out, "总计") {
		t.Errorf("应给出总大小:\n%s", out)
	}
}

func TestReadReportsTotalLines(t *testing.T) {
	env := newTestEnv(t)
	var lines []string
	for i := 1; i <= 100; i++ {
		lines = append(lines, "line")
	}
	writeFile(t, env.RootDir, "big.txt", strings.Join(lines, "\n")+"\n")

	tool := NewReadTool(env)
	out, err := tool.Run(context.Background(), json.RawMessage(`{"path":"big.txt","max_lines":10}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "文件共 100 行") {
		t.Errorf("即使只读 10 行，也应报出总行数（相当于 wc -l）:\n%s", out)
	}
}
