//go:build !windows

package exec

import (
	"os/exec"
	"syscall"
)

// setProcessGroup 让命令在独立进程组里启动，便于超时/取消时杀掉整棵树。
func setProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree 杀掉整个进程组，而不是只杀父进程。
//
// 只 kill 父进程会留下 docker exec / sh -c 的孙子进程，它们继续占用 stdout
// 管道、端口和容器会话，上层就会永远等不到 EOF。
func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
