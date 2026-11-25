package scheduler

import (
	"context"
	"time"

	"envgear/internal/exec"
)

// waitRunning 等待容器重新可执行（回滚或重建后需要一点时间）。
func (e *ExecutePhase) waitRunning(ctx context.Context, st *RunState, target string) bool {
	if st.Control == nil || target == exec.ControlTarget {
		return true
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if running, err := st.Control.Running(ctx, st.ResolveTarget(target)); err == nil && running {
			return true
		}
		if time.Now().After(deadline) {
			st.Log.Warn("容器未在预期时间内恢复运行", "target", target)
			return false
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return false
		}
	}
}
