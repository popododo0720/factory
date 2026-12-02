package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
// the signal). Linux: the wait is seen in /proc (waiting).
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
			for until := time.Now().Add(signalBound); !waiting(cmd.Process.Pid); time.Sleep(5 * time.Millisecond) {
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

// Review #162 r2: the same with stderr full too. The signal's diagnostic
// then waits on stderr until run's signalGrace ends it, and stdout is read
// to its end meanwhile: what the verdict had not written at the signal
// does not come out then either.
func TestCtrlCWhileTheVerdictAndItsDiagnosticWait(t *testing.T) {
	factory := build(t, ".")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			var r, w [2]*os.File
			for i := range 2 {
				var err error
				if r[i], w[i], err = os.Pipe(); err != nil {
					t.Fatal(err)
				}
				defer r[i].Close()
				defer w[i].Close()
				fill(t, w[i])
			}
			cmd := exec.Command(factory, "adapter-test", "--", "/bin/true")
			cmd.Stdout, cmd.Stderr = w[0], w[1]
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			w[0].Close()
			w[1].Close()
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
			pid := cmd.Process.Pid
			for _, c := range []struct {
				what string
				now  func() bool
			}{
				{"its verdict waited on the full stdout", func() bool { return waiting(pid) }},
				{"its diagnostic waited on the full stderr", func() bool { return writesTo(pid, 2) }},
			} {
				for until := time.Now().Add(signalBound); !c.now(); time.Sleep(5 * time.Millisecond) {
					select {
					case err := <-ended:
						ended <- err
						t.Fatalf("adapter-test ended (%v) before %s", err, c.what)
					default:
					}
					if time.Now().After(until) {
						t.Fatalf("not within %v: %s", signalBound, c.what)
					}
				}
				if c.what == "its verdict waited on the full stdout" {
					syscall.Kill(-pid, sig) // to its group, as a terminal does (not reaped yet)
				}
			}
			read := make(chan []byte, 1)
			go func() { b, _ := io.ReadAll(r[0]); read <- b }()
			select {
			case err := <-ended:
				ended <- err
				wantInterrupted(t, sig.String(), err)
			case <-time.After(signalBound):
				t.Fatalf("adapter-test still runs %v after %v", signalBound, sig)
			}
			if rest := bytes.Trim(<-read, "\x00"); len(rest) > 0 {
				t.Errorf("stdout after the filler: %q, want nothing: a stopped run's verdict is not said, also when read after the signal", rest)
			}
		})
	}
}

// waiting: a thread of pid waits to write to a pipe: in the write
// (pipe_write; anon_pipe_write on newer kernels) or in poll, for room.
func waiting(pid int) bool {
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/wchan", pid))
	for _, f := range tasks {
		if b, err := os.ReadFile(f); err == nil {
			w := strings.TrimSpace(string(b))
			if strings.HasSuffix(w, "pipe_write") || strings.HasPrefix(w, "poll_schedule_timeout") {
				return true
			}
		}
	}
	return false
}

// writesTo: a thread of pid is in a write(2) to fd (its /proc syscall line:
// the call's number, then its arguments).
func writesTo(pid, fd int) bool {
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/syscall", pid))
	for _, f := range tasks {
		if b, err := os.ReadFile(f); err == nil {
			if c := strings.Fields(string(b)); len(c) > 1 && c[0] == strconv.Itoa(syscall.SYS_WRITE) && c[1] == fmt.Sprintf("%#x", fd) {
				return true
			}
		}
	}
	return false
}
