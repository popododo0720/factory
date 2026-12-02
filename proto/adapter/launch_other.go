//go:build !unix

package adapter

import (
	"os"
	"os/exec"
)

// launch starts the adapter as this process's own child. There are no
// process groups here: p.end ends the adapter alone, through its handle,
// and what the adapter started is left. Options.Hold is not used.
func (c *checker) launch(p *proc, argv []string, stdin, stdout, stderr *os.File) bool {
	cmd := exec.Command(c.bin, argv[1:]...)
	cmd.Dir = c.dirs[EnvWorkspace]
	cmd.Env = c.env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if startHook != nil {
		startHook(c.opt.Stop)
	}
	select {
	case <-c.opt.Stop:
		return false
	default:
	}
	if err := cmd.Start(); err != nil {
		c.add(RuleProcessExit, "cannot start %q: %v", argv[0], err)
		return false
	}
	p.end = func() { cmd.Process.Kill() }
	go func() {
		cmd.Wait()
		p.exitOK, p.exitMsg = cmd.ProcessState.Success(), cmd.ProcessState.String()
		close(p.exited)
		close(p.gone)
	}()
	go p.endOnStop()
	return true
}
