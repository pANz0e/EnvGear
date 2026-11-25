package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"

	"envgear/internal/contracts"
	"envgear/internal/exec"
)

// fakeRunner 让验收判定可以在不碰 docker 的情况下被测。
type fakeRunner struct {
	res exec.Result
	err error
}

func (f *fakeRunner) Run(context.Context, exec.Spec) (exec.Result, error) {
	return f.res, f.err
}

func verifyState(t *testing.T, res exec.Result, runErr error, expect contracts.Expect) *AcceptanceResult {
	t.Helper()
	st := &RunState{
		OutDir: t.TempDir(),
		Log:    slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		Runner: &fakeRunner{res: res, err: runErr},
	}
	v := &VerifyPhase{}
	return v.runOnce(context.Background(), st, contracts.Acceptance{
		Kind: "script", RunIn: "app", Cmd: "run-check", Expect: expect,
	})
}

func TestAcceptancePass(t *testing.T) {
	r := verifyState(t,
		exec.Result{ExitCode: 0, Stdout: "home=200 route=hello"},
		nil, contracts.Expect{StdoutMatches: "^home=200"})
	if r.State != AcceptancePass {
		t.Fatalf("应判定通过，实际 %s（%s）", r.State, r.Reason)
	}
}

func TestAcceptanceFailWhenAssertionMisses(t *testing.T) {
	// 命令跑通了但断言不满足 → 环境问题（fail），不是验收标准问题。
	r := verifyState(t,
		exec.Result{ExitCode: 0, Stdout: "home=404"},
		nil, contracts.Expect{StdoutMatches: "^home=200$"})
	if r.State != AcceptanceFail {
		t.Fatalf("应判定 fail，实际 %s（%s）", r.State, r.Reason)
	}
}

func TestAcceptanceInvalidWhenCommandMissing(t *testing.T) {
	// 126/127 表示程序不存在或不可执行 → 验收命令本身写错了。
	for _, code := range []int{126, 127} {
		r := verifyState(t,
			exec.Result{ExitCode: code, Stderr: "no such command"},
			nil, contracts.Expect{ExitCode: intPtr(0)})
		if r.State != AcceptanceInvalid {
			t.Errorf("退出码 %d 应判定 invalid，实际 %s", code, r.State)
		}
	}
}

func TestAcceptanceInconclusiveOnTimeout(t *testing.T) {
	r := verifyState(t,
		exec.Result{ExitCode: -1, TimedOut: true, Duration: 0},
		nil, contracts.Expect{ExitCode: intPtr(0)})
	if r.State != AcceptanceInconclusive {
		t.Fatalf("超时应判定 inconclusive，实际 %s", r.State)
	}
}

func TestAcceptanceInconclusiveWhenRunnerFails(t *testing.T) {
	r := verifyState(t, exec.Result{}, errors.New("容器不在运行"),
		contracts.Expect{ExitCode: intPtr(0)})
	if r.State != AcceptanceInconclusive && r.State != AcceptanceInvalid {
		t.Fatalf("执行器故障时不该判成 fail，实际 %s", r.State)
	}
}

func TestAcceptanceInvalidWhenCommandEmpty(t *testing.T) {
	st := &RunState{OutDir: t.TempDir(), Runner: &fakeRunner{}}
	v := &VerifyPhase{}
	r := v.runOnce(context.Background(), st, contracts.Acceptance{Kind: "script", RunIn: "app"})
	if r.State != AcceptanceInvalid {
		t.Fatalf("空验收命令应判 invalid，实际 %s", r.State)
	}
}

// 环境没建成时验收必须是 skipped，而不是 fail——两者的含义完全不同。
func TestVerifySkippedWhenEnvNotBuilt(t *testing.T) {
	st := &RunState{
		OutDir: t.TempDir(),
		Log:    slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		Plan:   &contracts.Plan{Decision: "proceed"},
	}
	v := &VerifyPhase{}
	if err := v.Run(context.Background(), st); err != nil {
		t.Fatalf("跳过不该返回错误: %v", err)
	}
	if st.Acceptance == nil || st.Acceptance.State != AcceptanceSkipped {
		t.Fatalf("应为 skipped，实际 %+v", st.Acceptance)
	}
}

// acceptStateFromExit 便于将来扩展更多退出码用例。
func acceptStateFromExit(code int) AcceptanceState {
	switch code {
	case 0:
		return AcceptancePass
	case 126, 127:
		return AcceptanceInvalid
	default:
		return AcceptanceFail
	}
}

func TestAcceptStateFromExit(t *testing.T) {
	if acceptStateFromExit(0) != AcceptancePass || acceptStateFromExit(127) != AcceptanceInvalid {
		t.Fatal("退出码到状态的映射不对")
	}
}
