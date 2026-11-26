//go:build unix

package runner

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts the adapter in its own process group, so that kill
// also reaches the harness processes it started.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killTree(cmd *exec.Cmd) {
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	cmd.Process.Kill()
}
