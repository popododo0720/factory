//go:build !unix

package adapter

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

// killProcessTree kills only the adapter itself on this platform.
func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		cmd.Process.Kill()
	}
}
