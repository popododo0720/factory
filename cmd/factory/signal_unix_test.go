//go:build unix

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	mkfifo(t, fifo)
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

// P1b (fv-foreground rationale 8, holder design 9): SIGINT (a terminal's
// Ctrl-C, sent to adapter-test's process group) and SIGTERM end
// adapter-test with 130, nothing on stdout, and no adapter process left.
// The adapter is in a process group of its own with a child, and does not
// end when its stdin closes:
//
//   - it never says ready;
//   - it says ready, and its child ends it while the run is held on its
//     output (-v, a stderr pipe the test has filled and nobody reads): the
//     holder ends the group with its leader, before any signal (review #136
//     r1).
//
// Each process of the fixture holds the "held" FIFO open (read-write: that
// open never waits); the test's read end sees EOF once none is left. The
// child says "up" on it itself, after its fork (review #136 r1), with one
// word: no number to read (r1). Each reads the "life" FIFO, by its path
// (descriptors 3 and 4 do not reach an adapter: holder design 8, limit 7),
// which the test holds open read-write, so their open does not wait; they
// end when the test closes it. The cleanups are registered as soon as there
// is something to clean: the reader's before the process starts (review
// #136 r3), and a reader or a fixture still waiting in an open is let go
// (r2).
func TestCtrlCDuringAdapterTest(t *testing.T) {
	factory := build(t, ".")
	adapters := []struct {
		name         string
		flags        []string
		script       string // $0 the held FIFO, $1 the life FIFO
		blocked      bool   // adapter-test's stderr is a full pipe nobody reads
		goneByItself bool   // the group is gone before the signal
	}{
		{"never ready", nil, `exec 4<>"$0" 5<"$1"
( echo up >&4; exec cat <&5 >/dev/null ) &
wait`, false, false},
		{"leader ended by its child, run held on its output", []string{"-v"}, `exec 4<>"$0" 5<"$1"
echo '{"type":"ready","protocol":1}'
sh -c 'echo up >&4; kill "$1"; exec cat <&5 >/dev/null' child $$ &
wait`, true, true},
	}
	for _, a := range adapters {
		for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
			t.Run(a.name+"/"+sig.String(), func(t *testing.T) {
				dir := t.TempDir()
				held, life := filepath.Join(dir, "held"), filepath.Join(dir, "life")
				for _, f := range []string{held, life} {
					mkfifo(t, f)
				}
				lifeW, err := os.OpenFile(life, os.O_RDWR, 0) // never waits
				if err != nil {
					t.Fatal(err)
				}
				up, gone := make(chan error, 1), make(chan struct{})
				go func() {
					defer close(gone)
					f, err := os.Open(held) // until a writer opens it
					if err != nil {
						up <- err
						return
					}
					defer f.Close()
					r := bufio.NewReader(f)
					if line, err := r.ReadString('\n'); line != "up\n" {
						up <- fmt.Errorf("the fixture said %q (%v), want up", line, err)
						return
					}
					up <- nil
					io.Copy(io.Discard, r)
				}()
				t.Cleanup(func() { // runs last: after the process's
					lifeW.Close()
					// Whoever still waits in an open of a FIFO: a writer
					// lets it go, and is gone at once.
					for _, f := range []string{held, life} {
						if w, err := os.OpenFile(f, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
							w.Close()
						}
					}
					select {
					case <-gone:
					case <-time.After(signalBound):
						t.Errorf("the fixture's processes were left: not gone %v after the test", signalBound)
					}
				})
				args := append(append([]string{"adapter-test", "-ready-timeout=1h"}, a.flags...), "--", "sh", "-c", a.script, held, life)
				cmd := exec.Command(factory, args...)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				var stdout, stderr syncBuf
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				if a.blocked {
					r, w, err := os.Pipe()
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { r.Close() })
					defer w.Close()
					fill(t, w)
					cmd.Stderr = w
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				ended := make(chan error, 1)
				go func() { ended <- cmd.Wait() }()
				t.Cleanup(func() { // however the test ends: adapter-test ended
					select {
					case err := <-ended:
						ended <- err
					default:
						cmd.Process.Kill() // its handle: the holder then ends the group
						ended <- <-ended
					}
				})
				select {
				case err := <-up:
					if err != nil {
						t.Fatal(err)
					}
				case err := <-ended:
					ended <- err
					t.Fatalf("adapter-test ended (%v) before the adapter's child said up; stderr:\n%s", err, stderr.String())
				case <-time.After(signalBound):
					t.Fatalf("the adapter's child did not say up in %v", signalBound)
				}
				if a.goneByItself {
					select {
					case <-gone:
					case <-time.After(signalBound):
						t.Fatalf("the adapter's group outlived its leader: not gone %v after up, no signal sent", signalBound)
					}
				}
				if sig == syscall.SIGINT {
					// As a terminal's Ctrl-C, to adapter-test's group (not
					// reaped yet: ended has not been read), which the adapter's
					// group is not.
					syscall.Kill(-cmd.Process.Pid, sig)
				} else {
					cmd.Process.Signal(sig)
				}
				select {
				case err := <-ended:
					ended <- err // for the cleanup
					wantInterrupted(t, sig.String(), err)
				case <-time.After(signalBound):
					t.Fatalf("adapter-test still runs %v after %v", signalBound, sig)
				}
				select {
				case <-gone:
				case <-time.After(signalBound):
					t.Fatalf("the adapter's processes were left: not gone %v after adapter-test ended (stderr:\n%s)", signalBound, stderr.String())
				}
				if stdout.Len() > 0 {
					t.Errorf("stdout %q, want nothing: a stopped run says nothing about the adapter", stdout.String())
				}
			})
		}
	}
}

// syncBuf is a strings.Builder that exec's copy and the test may use at
// once (review #136 r2).
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuf) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Len()
}

// fill writes to w until the pipe holds no more, and leaves it blocking.
func fill(t *testing.T, w *os.File) {
	fd := int(w.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	defer syscall.SetNonblock(fd, false)
	buf := make([]byte, 4096)
	for {
		if _, err := syscall.Write(fd, buf); err == syscall.EAGAIN {
			return
		} else if err != nil {
			t.Fatal(err)
		}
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

// mkfifo makes a FIFO with mkfifo(1): Go's syscall has no Mkfifo on aix,
// illumos and solaris, and these tests are for every unix.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("mkfifo", "-m", "600", path).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v\n%s", err, out)
	}
}
