//go:build unix

package main

import (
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

// interrupt starts cmd in a process group of its own, sends sig to the
// group after a while (SIGINT as a terminal's Ctrl-C does) and returns how
// cmd ended.
func interrupt(t *testing.T, cmd *exec.Cmd, sig syscall.Signal) error {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	time.Sleep(500 * time.Millisecond)
	syscall.Kill(-cmd.Process.Pid, sig)
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		t.Fatalf("still running 10 s after %v", sig)
		return nil
	}
}

func wantInterrupted(t *testing.T, what string, err error) {
	t.Helper()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != exitInterrupted {
		t.Errorf("%s: %v, want exit %d", what, err, exitInterrupted)
	}
}

// Review #61 r1: Ctrl-C ends a connect that waits for the code: 130. So
// does SIGTERM.
func TestCtrlCWhileConnectWaits(t *testing.T) {
	factory := build(t, ".")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		cmd := exec.Command(factory, "connect", "http://127.0.0.1:1")
		cmd.Env = []string{"FACTORY_CONFIG=" + filepath.Join(t.TempDir(), "c.json")}
		stdin, err := cmd.StdinPipe() // open, never written
		if err != nil {
			t.Fatal(err)
		}
		wantInterrupted(t, sig.String(), interrupt(t, cmd, sig))
		stdin.Close()
	}
}

// Review #62 r1: a signal ends a command that waits where nothing takes a
// context: the saved connection, or an @file, on a FIFO nobody writes.
func TestCtrlCWhileAFileIsRead(t *testing.T) {
	factory := build(t, ".")
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(http.NotFoundHandler())
	defer hs.Close()
	for what, c := range map[string]struct{ env, args []string }{
		"the saved connection": {[]string{"FACTORY_CONFIG=" + fifo}, []string{"device", "ls"}},
		"--instructions @file": {[]string{"FACTORY_SERVER_URL=" + hs.URL, "FACTORY_TOKEN=t"}, []string{"agent", "set", "ag_1", "--instructions", "@" + fifo}},
	} {
		cmd := exec.Command(factory, c.args...)
		cmd.Env = c.env
		wantInterrupted(t, what, interrupt(t, cmd, syscall.SIGINT))
	}
}

// Review #61 r1 and r3, #62 r1: adapter-test does not take the signal;
// SIGINT ends it as the OS does, while it waits for an adapter that is up
// (stdout open) and has not said ready. The adapter is in a process group
// of its own, so the terminal's SIGINT does not reach it; it ends because
// its stdin closes with adapter-test, as the adapter protocol says an
// adapter does: it says so in a file of the test's (a pid that answers
// kill 0 may be a zombie nobody has reaped).
func TestCtrlCDuringAdapterTest(t *testing.T) {
	dir := t.TempDir()
	pidFile, endFile := filepath.Join(dir, "pid"), filepath.Join(dir, "end")
	cmd := exec.Command(build(t, "."), "adapter-test", "-ready-timeout=60s", "--",
		"sh", "-c", `echo $$ > "$0"; read x; echo "$?" > "$1"`, pidFile, endFile)
	start := time.Now()
	err := interrupt(t, cmd, syscall.SIGINT)
	var ee *exec.ExitError
	ws, ok := syscall.WaitStatus(0), errors.As(err, &ee)
	if ok {
		ws, ok = ee.Sys().(syscall.WaitStatus)
	}
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGINT {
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
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(endFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the adapter's stdin did not close with adapter-test")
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
			wantInterrupted(t, fmt.Sprint(args, " read ", readAfter, " after"), interrupt(t, cmd, syscall.SIGINT))
		}
	}
}

// Review #62 r1: the exit code is decided after the error is printed. A
// signal that comes while stderr is blocked (a full pipe) ends the command
// with 130, not the error's code: 4 here (unavailable), also when stderr
// is read again soon after.
func TestCtrlCWithStderrBlocked(t *testing.T) {
	factory := build(t, ".")
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, `{"error":{"code":"unavailable","message":"%s"}}`, strings.Repeat("busy ", 30000))
	}))
	defer hs.Close()
	for _, readAfter := range []time.Duration{0, 200 * time.Millisecond} {
		cmd := exec.Command(factory, "device", "ls")
		cmd.Env = []string{"FACTORY_SERVER_URL=" + hs.URL, "FACTORY_TOKEN=t"}
		errs, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if readAfter > 0 {
			go func() { time.Sleep(500*time.Millisecond + readAfter); io.Copy(io.Discard, errs) }()
		}
		wantInterrupted(t, fmt.Sprint("read ", readAfter, " after"), interrupt(t, cmd, syscall.SIGINT))
	}
}
