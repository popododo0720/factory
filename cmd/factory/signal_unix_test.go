//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func build(t *testing.T, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if out, err := exec.Command("go", "build", "-o", bin, pkg).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	return bin
}

// interrupt starts cmd in a process group of its own, sends SIGINT to the
// group as a terminal's Ctrl-C does, and returns how cmd ended.
func interrupt(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	time.Sleep(500 * time.Millisecond)
	syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		t.Fatal("still running 10 s after SIGINT")
		return nil
	}
}

// signaled says how cmd ended: by which signal, if one ended it.
func signaled(err error) (syscall.Signal, bool) {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return 0, false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return 0, false
	}
	return ws.Signal(), true
}

// Review #61 r1: Ctrl-C ends a connect that waits for the code: 130.
func TestCtrlCWhileConnectWaits(t *testing.T) {
	cmd := exec.Command(build(t, "."), "connect", "http://127.0.0.1:1")
	cmd.Env = []string{"FACTORY_CONFIG=" + filepath.Join(t.TempDir(), "c.json")}
	stdin, err := cmd.StdinPipe() // open, never written
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	var ee *exec.ExitError
	if err := interrupt(t, cmd); !errors.As(err, &ee) || ee.ExitCode() != exitInterrupted {
		t.Errorf("connect: %v, want exit %d", err, exitInterrupted)
	}
}

// Review #61 r1 and r3: adapter-test does not take the signal; SIGINT ends
// it as the OS does, while it waits for an adapter that is up (stdout open)
// and has not said ready. The adapter is in a process group of its own, so
// the terminal's SIGINT does not reach it; it ends because its stdin closes
// with adapter-test, as the adapter protocol says an adapter does. One that
// ignores its stdin outlives adapter-test.
func TestCtrlCDuringAdapterTest(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command(build(t, "."), "adapter-test", "-ready-timeout=60s", "--", "sh", "-c", `echo $$ > "$0"; read x`, pidFile)
	start := time.Now()
	err := interrupt(t, cmd)
	if sig, ok := signaled(err); !ok || sig != syscall.SIGINT {
		t.Errorf("adapter-test ended %v, want by SIGINT", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("adapter-test took %s to stop", d)
	}
	raw, err := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid == 0 {
		t.Fatalf("the adapter did not start: %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the adapter outlived adapter-test")
		}
	}
}

// Review #61 r2 and r3: Ctrl-C ends a command whose output is blocked (a
// pipe nobody reads) with 130, also when the pipe is read again soon after
// the signal: the output that was cut is not a success.
func TestCtrlCWithStdoutBlocked(t *testing.T) {
	factory := build(t, ".")
	var list strings.Builder
	list.WriteString(`{"devices":[`)
	for i := range 3000 {
		if i > 0 {
			list.WriteString(",")
		}
		fmt.Fprintf(&list, `{"id":"dv_%d","name":"device number %d","created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z"}`, i, i)
	}
	list.WriteString("]}")
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, list.String()) }))
	defer hs.Close()
	for _, args := range [][]string{{"device", "ls"}, {"device", "ls", "--json"}} {
		for _, readAfter := range []time.Duration{0, 200 * time.Millisecond} {
			cmd := exec.Command(factory, args...)
			cmd.Env = []string{"FACTORY_SERVER_URL=" + hs.URL, "FACTORY_TOKEN=t"}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if readAfter > 0 { // read it all, from a while after the signal
				go func() { time.Sleep(500*time.Millisecond + readAfter); io.Copy(io.Discard, out) }()
			}
			var ee *exec.ExitError
			if err := interrupt(t, cmd); !errors.As(err, &ee) || ee.ExitCode() != exitInterrupted {
				t.Errorf("%v, read %v after: %v, want exit %d", args, readAfter, err, exitInterrupted)
			}
		}
	}
}

// Review #61 r3: a write cut by the interrupt goes on with its own copy of
// the bytes; the caller may reuse its buffer at once.
func TestCancelWriterCopies(t *testing.T) {
	release := make(chan struct{})
	var got []byte
	done := make(chan struct{})
	w := writerFunc(func(b []byte) (int, error) {
		<-release
		got = append(got, b...)
		close(done)
		return len(b), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	buf := []byte("hello")
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := (cancelWriter{ctx, w}).Write(buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("write: %v", err)
	}
	copy(buf, "XXXXX")
	close(release)
	<-done
	if string(got) != "hello" {
		t.Errorf("the cut write sent %q", got)
	}
	if n, err := (cancelWriter{ctx, w}).Write([]byte("more")); n != 0 || err == nil {
		t.Errorf("a write after the interrupt: %d, %v", n, err)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
