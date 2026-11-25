//go:build unix

package adapter_test

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// Harness processes the adapter started are gone after the run.
func TestChildProcessesAreKilled(t *testing.T) {
	t.Parallel()
	pidfile := filepath.Join(t.TempDir(), "child.pid")
	opt := testOptions(t)
	opt.Env = []string{"FAKE_CHILD_PIDFILE=" + pidfile}
	wantPass(t, []string{fakeBin, "-break=grandchild"}, opt)
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(string(b))
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return
		}
	}
	t.Errorf("child %d of the adapter still runs", pid)
}
