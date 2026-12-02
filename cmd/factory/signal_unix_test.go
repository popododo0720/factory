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
	"sync/atomic"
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
// group after a while (SIGINT as a terminal's Ctrl-C does), runs after (if
// any) right then, and returns how cmd ended.
func interrupt(t *testing.T, cmd *exec.Cmd, sig syscall.Signal, after ...func()) error {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	time.Sleep(500 * time.Millisecond)
	syscall.Kill(-cmd.Process.Pid, sig)
	for _, f := range after {
		f()
	}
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
// of its own, so the terminal's SIGINT does not reach it; it ends with
// adapter-test: its holder kills the group when adapter-test ends (P1a),
// and its stdin closes, as the adapter protocol says an adapter ends.
// Either may come first, so the test waits for the adapter to be gone,
// not for one of the two: the adapter holds the write end of a pipe of the
// test's (descriptor 5, which reaches it), and that end closes when the
// last process that has it, the adapter, ends.
func TestCtrlCDuringAdapterTest(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	gone, alive, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer gone.Close()
	cmd := exec.Command(build(t, "."), "adapter-test", "-ready-timeout=60s", "--",
		"sh", "-c", `echo $$ > "$0"; read x`, pidFile)
	cmd.ExtraFiles = []*os.File{nil, nil, alive} // descriptor 5
	start := time.Now()
	err = interrupt(t, cmd, syscall.SIGINT)
	alive.Close()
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
	gone.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := io.Copy(io.Discard, gone); err != nil || n != 0 {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the adapter did not end with adapter-test: %d bytes, %v", n, err)
	}
}

// devices is a server whose device list is large: device ls writes far
// more than a pipe holds.
func devices(t *testing.T) string {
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
	t.Cleanup(hs.Close)
	return hs.URL
}

// unavailable is a server whose every answer is a 503 with a message far
// larger than a pipe holds: the error blocks on stderr.
func unavailable(t *testing.T) string {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, `{"error":{"code":"unavailable","message":"%s"}}`, strings.Repeat("busy ", 30000))
	}))
	t.Cleanup(hs.Close)
	return hs.URL
}

// blocked runs device ls with its stdout or stderr a pipe nobody reads
// until the signal; then reader does what it does with that pipe. The
// exit must be 130, whatever the reader does: read it all at once (review
// #73 r1: GOMAXPROCS=1, the command ended before the signal reached it),
// read it a while after (review #61 r3, #62 r1), or close it (review #73
// r1: SIGPIPE ended the process with 141).
func blocked(t *testing.T, factory, server string, stderr bool, sig syscall.Signal, reader func(io.ReadCloser)) error {
	cmd := exec.Command(factory, "device", "ls")
	cmd.Env = []string{"FACTORY_SERVER_URL=" + server, "FACTORY_TOKEN=t", "GOMAXPROCS=1"}
	pipe := cmd.StdoutPipe
	if stderr {
		pipe = cmd.StderrPipe
	}
	r, err := pipe()
	if err != nil {
		t.Fatal(err)
	}
	return interrupt(t, cmd, sig, func() { go reader(r) })
}

// Review #73 r2: a second signal in the grace (SIGTERM after Ctrl-C) does
// not end the process as the OS would: still 130.
func TestASecondSignalInTheGrace(t *testing.T) {
	factory := build(t, ".")
	cmd := exec.Command(factory, "device", "ls")
	cmd.Env = []string{"FACTORY_SERVER_URL=" + devices(t), "FACTORY_TOKEN=t"}
	if _, err := cmd.StdoutPipe(); err != nil { // never read
		t.Fatal(err)
	}
	err := interrupt(t, cmd, syscall.SIGINT, func() {
		time.Sleep(200 * time.Millisecond)
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	})
	wantInterrupted(t, "SIGINT, then SIGTERM", err)
}

func TestCtrlCWithOutputBlocked(t *testing.T) {
	factory := build(t, ".")
	servers := map[bool]string{false: devices(t), true: unavailable(t)}
	readers := map[string]func(io.ReadCloser){
		"read at once":        func(r io.ReadCloser) { io.Copy(io.Discard, r) },
		"read 200 ms after":   func(r io.ReadCloser) { time.Sleep(200 * time.Millisecond); io.Copy(io.Discard, r) },
		"closed 120 ms after": func(r io.ReadCloser) { time.Sleep(120 * time.Millisecond); r.Close() },
	}
	for _, stderr := range []bool{false, true} {
		for what, reader := range readers {
			for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
				runs := 1
				if what == "read at once" {
					runs = 10
				}
				for range runs {
					err := blocked(t, factory, servers[stderr], stderr, sig, reader)
					wantInterrupted(t, fmt.Sprintf("stderr %v, %s, %v", stderr, what, sig), err)
				}
			}
		}
	}
}

// Ctrl-C (and SIGTERM) while ask follows its turn, on the real binary: 130,
// no answer on stdout, stderr names the turn's log and abort commands, and
// nothing asks the server to stop the turn: it goes on. Here rather than in
// verify-factory's selftest, whose shell ran the CLI in the background
// (#76–#79, nine review rounds of races in that shell code); TestAskInterrupted
// is the same in process.
func TestCtrlCWhileAskFollows(t *testing.T) {
	factory := build(t, ".")
	var aborts atomic.Int32
	hold := make(chan struct{})
	streamed := make(chan struct{}, 1) // the stream's first record was sent
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/turns/tu_1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: record\nid: 1\ndata: %s\n\n", aTurn("")[0])
			w.(http.Flusher).Flush()
			select {
			case streamed <- struct{}{}:
			default:
			}
			select {
			case <-hold:
			case <-r.Context().Done():
			}
			return
		case strings.HasSuffix(r.URL.Path, "/abort"):
			aborts.Add(1)
		}
		a := askRoutes[r.Method+" "+r.URL.Path]
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	}))
	defer hs.Close()
	defer close(hold)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		cmd := exec.Command(factory, "ask", "ag_1", "hi")
		cmd.Env = []string{"FACTORY_SERVER_URL=" + hs.URL, "FACTORY_TOKEN=tok", "FACTORY_CONFIG=" + filepath.Join(t.TempDir(), "c.json")}
		var out, errs strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errs
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		// The signal only once ask follows the stream (review #80 r1).
		select {
		case <-streamed:
		case err := <-done:
			t.Fatalf("%v: ended before it followed the stream: %v; stderr:\n%s", sig, err, errs.String())
		case <-time.After(10 * time.Second):
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			t.Fatalf("%v: no stream in 10 s", sig)
		}
		time.Sleep(100 * time.Millisecond) // its first record printed
		syscall.Kill(-cmd.Process.Pid, sig)
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			t.Fatalf("%v: still running 10 s after it", sig)
		}
		wantInterrupted(t, sig.String(), err)
		if out.String() != "" || !strings.Contains(errs.String(), "factory log tu_1") || !strings.Contains(errs.String(), "factory abort tu_1") {
			t.Errorf("%v: stdout %q; stderr:\n%s", sig, out.String(), errs.String())
		}
	}
	if n := aborts.Load(); n != 0 {
		t.Errorf("%d abort requests, want none", n)
	}
}
