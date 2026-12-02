package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Review #162 r1: a signal while adapter-test's verdict waits on a full
// stdout pipe ends it with 130 at once: it does not wait for the verdict
// (run's signalGrace is for a command that has not ended), and what the
// pipe has not taken is not said. The pipe is read only after adapter-test
// ended, or, if it still runs half of signalGrace after the signal, from
// then on: then the verdict came out (as when its reader reads 140 ms after
// the signal). Linux: the wait is seen in /proc (a thread's wchan is
// pipe_write; anon_pipe_write on newer kernels).
func TestCtrlCWhileTheVerdictWaits(t *testing.T) {
	factory := build(t, ".")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			fill(t, w)
			// /bin/true exits at once: the check ends, and its verdict
			// (violations) is what is written.
			cmd := exec.Command(factory, "adapter-test", "--", "/bin/true")
			cmd.Stdout = w
			var stderr syncBuf
			cmd.Stderr = &stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			w.Close()
			ended := make(chan error, 1)
			go func() { ended <- cmd.Wait() }()
			t.Cleanup(func() {
				select {
				case err := <-ended:
					ended <- err
				default:
					cmd.Process.Kill()
					ended <- <-ended
				}
			})
			for until := time.Now().Add(signalBound); !writing(cmd.Process.Pid); time.Sleep(5 * time.Millisecond) {
				select {
				case err := <-ended:
					ended <- err
					t.Fatalf("adapter-test ended (%v) before its verdict waited; stderr:\n%s", err, stderr.String())
				default:
				}
				if time.Now().After(until) {
					t.Fatalf("adapter-test's verdict did not wait on the full pipe in %v; stderr:\n%s", signalBound, stderr.String())
				}
			}
			if sig == syscall.SIGINT {
				syscall.Kill(-cmd.Process.Pid, sig) // a terminal's Ctrl-C, to its group (not reaped yet)
			} else {
				cmd.Process.Signal(sig)
			}
			read := make(chan []byte, 1)
			select {
			case err := <-ended:
				ended <- err
			case <-time.After(signalGrace / 2):
				t.Errorf("adapter-test still runs %v after %v: it waits for its verdict", signalGrace/2, sig)
			}
			go func() { b, _ := io.ReadAll(r); read <- b }()
			select {
			case err := <-ended:
				ended <- err
				wantInterrupted(t, sig.String(), err)
			case <-time.After(signalBound):
				t.Fatalf("adapter-test still runs %v after %v", signalBound, sig)
			}
			b := <-read
			if rest := bytes.Trim(b, "\x00"); len(rest) > 0 {
				t.Errorf("stdout after the filler: %q, want nothing: a stopped run's verdict is not said", rest)
			}
		})
	}
}

// writing: a thread of pid waits in a write to a pipe.
func writing(pid int) bool {
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/wchan", pid))
	for _, f := range tasks {
		if b, err := os.ReadFile(f); err == nil && strings.HasSuffix(strings.TrimSpace(string(b)), "pipe_write") {
			return true
		}
	}
	return false
}
