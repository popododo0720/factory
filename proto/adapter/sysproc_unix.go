//go:build unix

package adapter

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts the adapter in its own process group so that
// killProcessTree also reaches the harness processes it started.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	cmd.Process.Kill()
}
