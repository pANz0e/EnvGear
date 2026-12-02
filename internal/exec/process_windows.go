//go:build windows

package exec

import (
	"os/exec"
	"strconv"
)

// setProcessGroup 在 Windows 上使用 taskkill /T 杀整棵树，不需要额外进程组设置。
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessTree 用 taskkill /T /F 杀掉父进程及其全部子进程。
//
// taskkill 不存在或失败时退回 Process.Kill，至少保证调用方能返回。
func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	_ = exec.Command("taskkill", "/T", "/F", "/PID", pid).Run()
	_ = cmd.Process.Kill()
}
