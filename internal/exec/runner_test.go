package exec

import (
	"context"
	"strings"
	"testing"
	"time"

	"envgear/internal/contracts"
)

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func TestEvalExitCode(t *testing.T) {
	ok, reason := Eval(contracts.Expect{ExitCode: intPtr(0)}, Result{ExitCode: 0})
	if !ok {
		t.Fatalf("退出码 0 应通过，原因: %s", reason)
	}
	ok, reason = Eval(contracts.Expect{ExitCode: intPtr(0)}, Result{ExitCode: 2})
	if ok {
		t.Fatal("退出码 2 不该通过")
	}
	if !strings.Contains(reason, "退出码") {
		t.Errorf("原因应说明退出码，实际 %q", reason)
	}
}

func TestEvalStdoutMatches(t *testing.T) {
	e := contracts.Expect{StdoutMatches: `2\.4\.49`}
	if ok, _ := Eval(e, Result{Stdout: "Server version: Apache/2.4.49 (Unix)"}); !ok {
		t.Error("匹配成功时应通过")
	}
	if ok, reason := Eval(e, Result{Stdout: "Apache/2.4.51"}); ok {
		t.Error("版本不符时不该通过")
	} else if !strings.Contains(reason, "没有匹配") {
		t.Errorf("原因应说明未匹配，实际 %q", reason)
	}
}

func TestEvalStdoutEqualsIgnoresTrailingNewline(t *testing.T) {
	e := contracts.Expect{StdoutEquals: "ok"}
	if ok, _ := Eval(e, Result{Stdout: "ok\n"}); !ok {
		t.Error("末尾换行不该影响精确匹配")
	}
	if ok, _ := Eval(e, Result{Stdout: "ok!"}); ok {
		t.Error("内容不同不该通过")
	}
}

// 探针里的正则非法时要给出可读原因，而不是当作通过。
func TestEvalInvalidRegex(t *testing.T) {
	ok, reason := Eval(contracts.Expect{StdoutMatches: "("}, Result{Stdout: "x"})
	if ok {
		t.Fatal("非法正则不该判定通过")
	}
	if !strings.Contains(reason, "正则") {
		t.Errorf("原因应提到正则，实际 %q", reason)
	}
}

// not_triggered 用于差分验证：期望「不触发」= 命令必须非零退出。
func TestEvalNotTriggered(t *testing.T) {
	e := contracts.Expect{NotTriggered: boolPtr(true)}
	if ok, _ := Eval(e, Result{ExitCode: 0}); ok {
		t.Error("命令成功意味着被触发，期望不触发时不该通过")
	}
	if ok, _ := Eval(e, Result{ExitCode: 1}); !ok {
		t.Error("命令失败意味着未被触发，应当通过")
	}
}

func TestEvalTimeoutMentionsTimeout(t *testing.T) {
	ok, reason := Eval(contracts.Expect{ExitCode: intPtr(0)}, Result{ExitCode: -1, TimedOut: true, Duration: time.Second})
	if ok {
		t.Fatal("超时不该通过")
	}
	if !strings.Contains(reason, "超时") {
		t.Errorf("原因应提到超时，实际 %q", reason)
	}
}

func TestSummarizeKeepsHeadAndTail(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 1000; i++ {
		b.WriteString("line-with-some-content\n")
	}
	s := summarize(b.String(), 200)
	if len(s) > 400 {
		t.Errorf("摘要不应超过约定长度太多，实际 %d", len(s))
	}
	if !strings.Contains(s, "中间省略") {
		t.Error("摘要应标注被省略的中间部分")
	}
	if !strings.HasPrefix(s, "line-with") {
		t.Error("摘要应保留头部")
	}
}

func TestCaptureBufferTruncates(t *testing.T) {
	buf := newCaptureBuffer()
	buf.limit = 10
	n, err := buf.Write([]byte("0123456789ABCDEF"))
	if err != nil {
		t.Fatal(err)
	}
	if n != 16 {
		t.Errorf("应报告写入全部字节，实际 %d", n)
	}
	if !buf.truncated {
		t.Error("应标记为已截断")
	}
	if !strings.Contains(buf.String(), "截断") {
		t.Error("截断后应带标记")
	}
}

// @control 目标由本地执行器处理；这里只验证「目标为空/控制目标时会路由到本机」这一分支。
func TestDockerRunnerRoutesControlTargetToLocal(t *testing.T) {
	r := NewDockerRunner()
	if r.Shell != "sh" || r.DockerBin != "docker" {
		t.Fatalf("默认配置不对: %+v", r)
	}

	// 用一个必然存在的命令验证本地执行路径可用（默认超时足够）。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := r.Run(ctx, Spec{Target: ControlTarget, Cmd: "echo envgear-control"})
	if err != nil {
		t.Skipf("本地 shell 不可用，跳过: %v", err)
	}
	if !strings.Contains(res.Stdout, "envgear-control") {
		t.Errorf("本地执行应返回命令输出，实际 %q", res.Stdout)
	}
	if res.ExitCode != 0 {
		t.Errorf("退出码应为 0，实际 %d", res.ExitCode)
	}
}

func TestEmptyCommandRejected(t *testing.T) {
	if _, err := NewDockerRunner().Run(context.Background(), Spec{Target: "x", Cmd: "   "}); err == nil {
		t.Fatal("空命令应当报错")
	}
}
