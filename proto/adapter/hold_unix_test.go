//go:build unix

package adapter_test

import (
	"bufio"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
)

// A holder started by hand (P1a, rationale 9 P1a 3): this test binary
// with the holder's argument, its line and why as its descriptors 3 and 4,
// and a life pipe as 5 (descriptors from 5 on go to the adapter and what it
// starts).
type byHand struct {
	t      *testing.T
	cmd    *exec.Cmd
	line   *net.UnixConn // this test's end of the holder's line
	whyR   *os.File
	words  chan string
	lifeR  *os.File
	waited chan error
}

func holdByHand(t *testing.T, leads bool, argv ...string) *byHand {
	t.Helper()
	pipe := func() (*os.File, *os.File) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close(); w.Close() })
		return r, w
	}
	syscall.ForkLock.RLock() // no fork of a parallel test between the pair and its close-on-exec
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	mine, theirs := os.NewFile(uintptr(fds[0]), "line"), os.NewFile(uintptr(fds[1]), "line")
	conn, err := net.FileConn(mine)
	mine.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); theirs.Close() })
	whyR, whyW := pipe()
	lifeR, lifeW := pipe()
	h := &byHand{t: t, line: conn.(*net.UnixConn), whyR: whyR, words: make(chan string, 8), lifeR: lifeR, waited: make(chan error, 1)}
	h.cmd = exec.Command(hold[0], append(slices.Clone(hold[1:]), argv...)...)
	h.cmd.ExtraFiles = []*os.File{theirs, whyW, lifeW}
	if leads {
		h.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	theirs.Close()
	whyW.Close()
	lifeW.Close()
	go func() {
		sc := bufio.NewScanner(h.line)
		for sc.Scan() {
			h.words <- sc.Text()
		}
		close(h.words)
	}()
	go func() { h.waited <- h.cmd.Wait() }()
	t.Cleanup(func() {
		h.end()
		select {
		case <-h.waited:
		case <-time.After(10 * time.Second):
			h.cmd.Process.Kill()
		}
	})
	return h
}

// say: the holder's next word is want (within 10 s).
func (h *byHand) say(want string) {
	h.t.Helper()
	select {
	case w, ok := <-h.words:
		if !ok || w != want {
			h.t.Fatalf("the holder said %q (%v), want %q", w, ok, want)
		}
	case <-time.After(10 * time.Second):
		h.t.Fatalf("the holder did not say %q in 10 s", want)
	}
}

// end ends this test's writing on the line: the control's end.
func (h *byHand) end() { h.line.CloseWrite() }

// started: the holder says joined, and the why ends with no word (the
// adapter's program runs), within 10 s.
func (h *byHand) started() {
	h.t.Helper()
	h.say("joined")
	h.whyR.SetReadDeadline(time.Now().Add(10 * time.Second))
	if why, err := io.ReadAll(h.whyR); err != nil || len(why) > 0 {
		h.t.Fatalf("the why: %q, %v; want its end with no word", why, err)
	}
}

// exit: the holder's end, within 10 s: its exit code, or -1 for a signal.
func (h *byHand) exit() int {
	h.t.Helper()
	select {
	case err := <-h.waited:
		h.waited <- err
		var ee *exec.ExitError
		switch {
		case err == nil:
			return 0
		case errors.As(err, &ee) && ee.ExitCode() >= 0:
			return ee.ExitCode()
		default:
			return -1
		}
	case <-time.After(10 * time.Second):
		h.t.Fatal("the holder still runs 10 s later")
		return 0
	}
}

// alive: the holder has not exited.
func (h *byHand) alive() bool {
	select {
	case err := <-h.waited:
		h.waited <- err
		return false
	default:
		return true
	}
}

// lives: something that has the life pipe (the adapter, its child) still
// runs d later.
func (h *byHand) lives(d time.Duration) bool {
	h.lifeR.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, h.lifeR)
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// The adapter command of the holder tests: it marks that it ran, starts a
// child and waits for ever (its stdin is not read).
func marking(mark string) []string {
	return []string{"sh", "-c", `echo ran >"$0"; sleep 300 & exec sleep 300`, mark}
}

func ran(mark string) bool {
	_, err := os.Stat(mark)
	return err == nil
}

// P1a 3: the holder alone. Nothing runs before go; after go, the control's
// end ends the adapter's group, and that group only.
func TestHolderByHand(t *testing.T) {
	t.Run("the control ends with no byte", func(t *testing.T) {
		t.Parallel()
		mark := filepath.Join(t.TempDir(), "mark")
		h := holdByHand(t, false, marking(mark)...)
		h.say("held")
		h.end()
		if code := h.exit(); code != 0 || ran(mark) {
			t.Errorf("exit %d, adapter ran %v; want 0, false", code, ran(mark))
		}
	})
	t.Run("a byte that is not go", func(t *testing.T) {
		t.Parallel()
		mark := filepath.Join(t.TempDir(), "mark")
		h := holdByHand(t, false, marking(mark)...)
		h.say("held")
		h.line.Write([]byte("x"))
		if code := h.exit(); code != 0 || ran(mark) {
			t.Errorf("exit %d, adapter ran %v; want 0, false", code, ran(mark))
		}
	})
	t.Run("go, then the control ends", func(t *testing.T) {
		t.Parallel()
		mark := filepath.Join(t.TempDir(), "mark")
		h := holdByHand(t, false, marking(mark)...)
		h.say("held")
		h.line.Write([]byte("g"))
		h.started()
		h.end()
		if h.lives(10 * time.Second) {
			t.Error("the adapter's group is left 10 s after the control ended")
		}
		if code := h.exit(); code != -1 {
			t.Errorf("the holder exited %d, want ended by its own SIGKILL", code)
		}
	})
	t.Run("a holder that led a group of its own", func(t *testing.T) {
		t.Parallel()
		mark := filepath.Join(t.TempDir(), "mark")
		h := holdByHand(t, true, marking(mark)...)
		h.say("held")
		bystander := exec.Command("sleep", "300")
		bystander.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: h.cmd.Process.Pid}
		if err := bystander.Start(); err != nil {
			t.Fatal(err)
		}
		defer bystander.Process.Kill()
		waited := make(chan struct{})
		go func() { bystander.Wait(); close(waited) }()
		h.line.Write([]byte("g"))
		h.started()
		h.end()
		if h.lives(10 * time.Second) {
			t.Error("the adapter's group is left 10 s after the control ended")
		}
		h.exit()
		select {
		case <-waited:
			t.Error("a process of the group the holder led was ended")
		case <-time.After(500 * time.Millisecond):
		}
	})
	t.Run("no descriptors 3 and 4", func(t *testing.T) {
		t.Parallel()
		mark := filepath.Join(t.TempDir(), "mark")
		cmd := exec.Command(hold[0], append(slices.Clone(hold[1:]), marking(mark)...)...)
		if err := cmd.Run(); err != nil || ran(mark) {
			t.Errorf("%v, adapter ran %v; want exit 0, false", err, ran(mark))
		}
	})
	t.Run("the process that becomes the adapter, its go ends with no byte", func(t *testing.T) {
		t.Parallel()
		mark := filepath.Join(t.TempDir(), "mark")
		goR, goW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		whyR, whyW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer whyR.Close()
		cmd := exec.Command(hold[0], append(slices.Clone(hold[1:]), append([]string{"--become-the-adapter"}, marking(mark)...)...)...)
		cmd.ExtraFiles = []*os.File{goR, whyW}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		goR.Close()
		whyW.Close()
		goW.Close()
		if err := cmd.Wait(); err != nil || ran(mark) {
			t.Errorf("%v, adapter ran %v; want exit 0, false", err, ran(mark))
		}
	})
}

// P1a 4: after started, the holder takes and drops the signals that can be
// taken: it and its adapter go on.
func TestHolderDropsSignals(t *testing.T) {
	t.Parallel()
	mark := filepath.Join(t.TempDir(), "mark")
	h := holdByHand(t, false, marking(mark)...)
	h.say("held")
	h.line.Write([]byte("g"))
	h.started()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGPIPE, syscall.SIGTSTP} {
		if err := h.cmd.Process.Signal(sig); err != nil {
			t.Fatalf("%v: %v", sig, err)
		}
	}
	if !h.lives(500*time.Millisecond) || !h.alive() {
		t.Errorf("after the signals: the holder runs %v, the adapter's group runs %v; want both", h.alive(), h.lives(0))
	}
	h.end()
	if h.lives(10 * time.Second) {
		t.Error("the adapter's group is left 10 s after the control ended")
	}
}

// P1a 4: adapters that signal their own process group (the holder is in
// it) pass, as they do with no holder.
func TestAdaptersThatSignalTheirGroupPass(t *testing.T) {
	for _, script := range []string{
		`trap : USR1; kill -USR1 0; exec "$0"`,
		`trap : HUP; kill -HUP 0; exec "$0"`,
		`trap '' TSTP; kill -TSTP 0; exec "$0"`,
		`trap '' TERM; "$0"; kill -TERM 0`,
	} {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			wantPass(t, []string{"sh", "-c", script, fakeBin}, testOptions(t))
		})
	}
}

// Review #157 r1, r2: what of a group's output is judged once the adapter
// exits (SPEC 1), by what happened, not by time. Each fixture's adapter is
// the shell ($$, the group's leader) around the fake adapter ($0), and $1
// a path of the test's.
//
//   - The adapter writes a bad line before it exits: judged, line.json.
//   - A child writes one once it sees the adapter gone (kill -0 fails: the
//     holder has reaped it), then makes $1. The group ends at about that
//     time; a line already on the pipe is judged. So a child that made $1
//     wrote a line that is judged (review #157 r2: the line was judged 12
//     times in 12; SPEC said it was not).
//   - A child that would write only once the test lets it, after the run
//     (it waits to open the FIFO $1 for reading): the group ended before,
//     so it writes nothing, and nothing reads $1 any more.
func TestLinesOnceTheAdapterExits(t *testing.T) {
	t.Run("the adapter's line", func(t *testing.T) {
		t.Parallel()
		vs := adapter.Conformance([]string{"sh", "-c", `"$0"; echo '{bad'`, fakeBin}, testOptions(t))
		if !hasRule(vs, adapter.RuleLineJSON) {
			t.Errorf("violations %v, want a %s one", vs, adapter.RuleLineJSON)
		}
	})
	t.Run("a child's line once the adapter is gone", func(t *testing.T) {
		t.Parallel()
		wrote := filepath.Join(t.TempDir(), "wrote")
		script := `"$0"; (while kill -0 $$ 2>/dev/null; do :; done; echo '{bad'; : >"$1") & exit 0`
		vs := adapter.Conformance([]string{"sh", "-c", script, fakeBin, wrote}, testOptions(t))
		_, err := os.Stat(wrote)
		t.Logf("the child wrote its line: %v; violations %v", err == nil, vs)
		if err == nil && !hasRule(vs, adapter.RuleLineJSON) {
			t.Errorf("the child's line was on the pipe, and violations are %v, want a %s one", vs, adapter.RuleLineJSON)
		}
	})
	t.Run("a child's line after the run", func(t *testing.T) {
		t.Parallel()
		gate := filepath.Join(t.TempDir(), "gate")
		mkfifo(t, gate)
		script := `"$0"; (exec 3<"$1"; echo '{bad') & exit 0`
		vs := adapter.Conformance([]string{"sh", "-c", script, fakeBin, gate}, testOptions(t))
		if len(vs) > 0 {
			t.Errorf("violations %v, want none", vs)
		}
		// A reader, waiting in open or not, takes a writer; none: ENXIO.
		w, err := os.OpenFile(gate, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			w.Close() // lets it go
			t.Fatal("the child still waits after the run: the group was not ended")
		}
		if !errors.Is(err, syscall.ENXIO) {
			t.Fatalf("open %s for writing: %v, want ENXIO (no reader)", gate, err)
		}
	})
}

func hasRule(vs []adapter.Violation, rule string) bool {
	for _, v := range vs {
		if v.Rule == rule {
			return true
		}
	}
	return false
}

// P1a 5: the holder's line and why do not reach the adapter (its 3
// and 4 are closed). And a holder ended alone by SIGKILL (a stated limit:
// its group is left) does not make the checker hang: one violation, at
// once.
func TestHolderDescriptorsStayTheHolders(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "seen")
	wantPass(t, []string{"sh", "-c", `for n in 3 4; do if (: <&$n) 2>/dev/null; then echo $n; fi; done >>"$1"; exec "$0"`, fakeBin, seen}, testOptions(t))
	if b, err := os.ReadFile(seen); err != nil || len(b) != 0 {
		t.Errorf("the adapters had descriptors %q (%v), want none", b, err)
	}
}

func TestHolderKilledAlone(t *testing.T) {
	t.Parallel()
	pids := filepath.Join(t.TempDir(), "pids")
	opt := testOptions(t)
	opt.ReadyTimeout = 60 * time.Second
	done := make(chan []adapter.Violation, 1)
	go func() {
		done <- adapter.Conformance([]string{"sh", "-c", `echo "$$ $PPID" >"$1.tmp"; mv "$1.tmp" "$1"; exec "$0" -break=no-ready`, fakeBin, pids}, opt)
	}()
	var adapterPid, holderPid int
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(pids); err == nil {
			fmt.Sscan(string(b), &adapterPid, &holderPid)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the adapter did not start in 10 s")
		}
	}
	// Left by the stated limit: this test ends it.
	defer syscall.Kill(-adapterPid, syscall.SIGKILL)
	syscall.Kill(holderPid, syscall.SIGKILL)
	select {
	case vs := <-done:
		if len(vs) != 1 || vs[0].Rule != adapter.RuleReadyFirst || !strings.Contains(vs[0].Detail, "its holder reported no exit status") {
			t.Errorf("violations %v, want one: ready.first, its holder reported no exit status", vs)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the checker still runs 10 s after the holder was killed")
	}
}

// P1a 6: Options.Hold that names no holder: an options violation, and what
// it started is ended. No Options.Hold: an options violation.
func TestHoldOptions(t *testing.T) {
	t.Run("not a holder", func(t *testing.T) {
		t.Parallel()
		pid := filepath.Join(t.TempDir(), "pid")
		opt := testOptions(t)
		opt.Hold = []string{"sh", "-c", `echo $$ >"` + pid + `"; exec sleep 300`}
		vs := adapter.Conformance([]string{fakeBin}, opt)
		if len(vs) != 1 || vs[0].Rule != adapter.RuleOptions || !strings.Contains(vs[0].Detail, "did not hold") {
			t.Errorf("violations %v, want one: options, did not hold", vs)
		}
		b, err := os.ReadFile(pid)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		for deadline := time.Now().Add(5 * time.Second); syscall.Kill(n, 0) != syscall.ESRCH; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the process Options.Hold named (%d) still runs", n)
			}
		}
	})
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		opt := testOptions(t)
		opt.Hold = nil
		vs := adapter.Conformance([]string{fakeBin}, opt)
		if len(vs) != 1 || vs[0].Rule != adapter.RuleOptions {
			t.Errorf("violations %v, want one: options", vs)
		}
	})
}

// P1a 7 (module-map rule 2): of proto/adapter's files that are not tests,
// only hold.go imports syscall or os/signal: every signal this package
// sends is there.
func TestOnlyHoldSignals(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		ast, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range ast.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == "syscall" || p == "os/signal" {
				got = append(got, f)
				break
			}
		}
	}
	if !slices.Equal(got, []string{"hold.go"}) {
		t.Errorf("files that import syscall or os/signal: %q, want hold.go only", got)
	}
}

// P1a 7g: an adapter file that cannot be run FAILs with the line the
// checker wrote when it started the adapter itself: cannot start "X":
// fork/exec X: why.
func TestAdapterFilesThatCannotRun(t *testing.T) {
	dir := t.TempDir()
	// Made by a child, not written here: a fork of another test while this
	// process held one of them open for writing would make its exec fail
	// with "text file busy" (rationale 10).
	files := `: >empty; printf '#!/no/such/interpreter\n' >nointerp; printf 'echo hi\n' >text
printf '\177ELF\002\001\001\000\000\000' >elf; mkfifo fifo; chmod +x empty nointerp text elf fifo`
	if out, err := exec.Command("sh", "-c", "cd \"$0\" && "+files, dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, name := range []string{"empty", "nointerp", "text", "elf", "fifo"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bin := filepath.Join(dir, name)
			why := exec.Command(bin).Start() // as the checker did with no holder
			if why == nil {
				t.Fatalf("%s runs", name)
			}
			want := fmt.Sprintf("cannot start %q: %v", bin, why)
			vs := adapter.Conformance([]string{bin}, testOptions(t))
			if len(vs) != 1 || vs[0].Detail != want {
				t.Errorf("violations %v, want one: %s", vs, want)
			}
		})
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

// Review #162 r1: a holder that closed its line before go. Writing go
// fails, and with Stop open that is a violation, not a stopped run. go is
// written only once the holder's line is closed (the start hook waits for
// the mark it makes after that): not parallel.
func TestAHolderThatCannotTakeGo(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "closed")
	defer adapter.SetStartHook(func(<-chan struct{}) {
		for until := time.Now().Add(10 * time.Second); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(mark); err == nil {
				return
			}
		}
		t.Error("the holder did not close its line within 10s")
	})()
	opt := testOptions(t)
	opt.Stop = make(chan struct{}) // open: no stop
	opt.Hold = []string{"sh", "-c", `echo held >&3; exec 3<&-; : >"$0"`, mark}
	vs := adapter.Conformance([]string{fakeBin}, opt)
	if !hasRule(vs, adapter.RuleProcessExit) {
		t.Errorf("violations %v, want a %s one: go could not be written", vs, adapter.RuleProcessExit)
	}
}

// Review #162 r1: Stop closes before the holder said held. What runs is not
// known to be a holder, so it is ended through its handle, as one that
// never says held is: here a shell that waits to open a FIFO.
func TestStopBeforeHeldEndsWhatRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mark, fifo := filepath.Join(dir, "mark"), filepath.Join(dir, "fifo")
	mkfifo(t, fifo)
	t.Cleanup(func() { // one that still waits in its open is let go
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
	})
	stop := make(chan struct{})
	opt := testOptions(t)
	opt.Stop = stop
	opt.Hold = []string{"sh", "-c", `: >"$0"; exec 3<"$1"`, mark, fifo}
	done := make(chan []adapter.Violation, 1)
	go func() { done <- adapter.Conformance([]string{fakeBin}, opt) }()
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(until) {
			close(stop)
			<-done
			t.Fatal("the shell did not start")
		}
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Conformance did not return 5s after Stop")
	}
	// A reader, waiting in open or not, takes a writer; none: ENXIO.
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.ENXIO) {
			return
		}
		if err == nil {
			w.Close()
		}
		if time.Now().After(until) {
			t.Fatalf("the shell started as the holder still runs 5s after Conformance returned (open: %v)", err)
		}
	}
}

// Review #162 r1: Stop ends the adapter's group by itself (endOnStop),
// while the run is held elsewhere: here in its Log, as a caller's writer
// can hold it. The group is gone before the Log lets go. The adapter's
// child holds the FIFO held; the test's read end sees EOF when no process
// of the group is left.
func TestStopEndsTheGroupWhileTheRunIsHeld(t *testing.T) {
	t.Parallel()
	held := filepath.Join(t.TempDir(), "held")
	mkfifo(t, held)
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
			up <- fmt.Errorf("the child said %q (%v), want up", line, err)
			return
		}
		up <- nil
		io.Copy(io.Discard, r)
	}()
	gate, waiting, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	opt := testOptions(t)
	opt.Stop = stop
	// The Log waits outside the once: a cleanup that comes while it waits
	// does not wait in the once behind it (review #162 r2).
	opt.Log = stopAt{testLog{t}, func(line string) {
		if strings.HasPrefix(line, "> ") {
			once.Do(func() { close(waiting) })
			<-gate
		}
	}}
	script := `exec 4<>"$1"; (echo up >&4; exec sleep 600) & exec "$0"`
	done, returned := make(chan []adapter.Violation, 1), make(chan struct{})
	go func() {
		defer close(returned)
		done <- adapter.Conformance([]string{"sh", "-c", script, fakeBin, held}, opt)
	}()
	// However the test ends: Stop, the Log let go, and the run returned.
	t.Cleanup(func() {
		for _, c := range []chan struct{}{stop, gate} {
			select {
			case <-c:
			default:
				close(c)
			}
		}
		once.Do(func() { close(waiting) })
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Error("Conformance did not return 5s after Stop and its Log let go")
		}
		if w, err := os.OpenFile(held, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
	})
	for _, c := range []struct {
		what string
		ch   <-chan struct{}
	}{{"the child said up", nil}, {"the run's Log was held", waiting}} {
		if c.ch == nil {
			select {
			case err := <-up:
				if err != nil {
					t.Fatal(err)
				}
				continue
			case <-time.After(5 * time.Second):
			}
		} else {
			select {
			case <-c.ch:
				continue
			case <-time.After(5 * time.Second):
			}
		}
		t.Fatalf("not within 5s: %s", c.what)
	}
	close(stop)
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Errorf("the adapter's group still runs 5s after Stop, while the run's Log is held")
	}
	select {
	case <-done:
		t.Errorf("Conformance returned while its Log was held")
	default:
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Conformance did not return 5s after its Log let go")
	}
}

// upThenEOF reads the FIFO path: "up" from the adapter, then its end, when
// no process of the adapter's group holds it any more. up gets nil or why
// not; gone closes at the end.
func upThenEOF(path string) (up chan error, gone chan struct{}) {
	up, gone = make(chan error, 1), make(chan struct{})
	go func() {
		defer close(gone)
		f, err := os.Open(path) // until a writer opens it
		if err != nil {
			up <- err
			return
		}
		defer f.Close()
		r := bufio.NewReader(f)
		if line, err := r.ReadString('\n'); line != "up\n" {
			up <- fmt.Errorf("the adapter said %q (%v), want up", line, err)
			return
		}
		up <- nil
		io.Copy(io.Discard, r)
	}()
	return up, gone
}

// within: ch closes, or a test error with what, d later.
func within(t *testing.T, d time.Duration, ch <-chan struct{}, what string) bool {
	t.Helper()
	select {
	case <-ch:
		return true
	case <-time.After(d):
		t.Errorf("not within %v: %s", d, what)
		return false
	}
}

// Review #180 r1 and r2: the adapter's group stopped after the holder was
// woken, before it found the writing on its line ended: after Stop's wake
// (r1), and after cleanup's first one too (r2). Cleanup wakes it until the
// holder is gone, and the group ends. Here the first two wakes do nothing,
// with the group stopped before them: that is the group stopped right
// after them. Not parallel: wake is the package's.
func TestCleanupWakesAHolderStoppedAfterStop(t *testing.T) {
	dir := t.TempDir()
	held, pidf := filepath.Join(dir, "held"), filepath.Join(dir, "pid")
	mkfifo(t, held)
	up, gone := upThenEOF(held)
	var wakes atomic.Int32
	defer adapter.SetWake(func(h *os.Process, wake func(*os.Process)) {
		if wakes.Add(1) > 2 {
			wake(h)
		}
	})()
	stop := make(chan struct{})
	opt := testOptions(t)
	opt.Stop = stop
	// The run's own wait for ready ends it, and its cleanup: with the
	// group stopped, nothing else does (no line, no end of stdout).
	opt.ReadyTimeout = 2 * time.Second
	script := `exec 4<>"$1"; echo $$ >"$2.new"; mv "$2.new" "$2"; echo up >&4; exec sleep 600`
	done := make(chan struct{})
	go func() {
		defer close(done)
		adapter.Conformance([]string{"sh", "-c", script, "adapter", held, pidf}, opt)
	}()
	defer func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		within(t, 10*time.Second, done, "Conformance returned")
	}()
	select {
	case err := <-up:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the adapter did not say up in 10s")
	}
	b, err := os.ReadFile(pidf)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("the adapter's pid: %q, %v", b, err)
	}
	// Left by a cleanup that stopped waking: this test ends it, by the
	// number it read, only while the group is known to be there: its
	// leader still holds the FIFO (gone is not closed), and it is stopped,
	// so it does not end on its own. Once gone closed, no signal (review
	// #180 r2: the number was signalled after the group had ended).
	defer func() {
		select {
		case <-gone:
		default:
			syscall.Kill(-pid, syscall.SIGKILL)
			syscall.Kill(-pid, syscall.SIGCONT)
		}
	}()
	if err := syscall.Kill(-pid, syscall.SIGSTOP); err != nil { // the group, its holder with it
		t.Fatal(err)
	}
	close(stop)
	within(t, 10*time.Second, gone, "the adapter's group ended after Stop (its holder was stopped after two wakes)")
	within(t, 10*time.Second, done, "Conformance returned after Stop")
	if n := wakes.Load(); n < 3 {
		t.Errorf("the holder was woken %d times, want 3 or more: Stop's, and cleanup's until it is gone", n)
	}
}

// Review #180 r1: Conformance does not return before the Log write of the
// adapter's stderr has: a caller may close its writer once it returned.
// The write is held until the adapter's group is gone and 2 s more, the
// time a cleanup that does not wait for it takes to return.
func TestCleanupWaitsForTheLastStderrLog(t *testing.T) {
	t.Parallel()
	held := filepath.Join(t.TempDir(), "held")
	mkfifo(t, held)
	up, gone := upThenEOF(held)
	gate, entered, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	opt := testOptions(t)
	opt.Stop = stop
	opt.ReadyTimeout = time.Minute
	opt.Log = stopAt{testLog{t}, func(line string) {
		if strings.HasPrefix(line, "! ") {
			once.Do(func() { close(entered) })
			<-gate
		}
	}}
	script := `exec 4<>"$1"; echo up >&4; echo oops >&2; exec sleep 600`
	done := make(chan struct{})
	go func() {
		defer close(done)
		adapter.Conformance([]string{"sh", "-c", script, "adapter", held}, opt)
	}()
	t.Cleanup(func() {
		for _, c := range []chan struct{}{stop, gate} {
			select {
			case <-c:
			default:
				close(c)
			}
		}
		within(t, 10*time.Second, done, "Conformance returned after Stop and its Log let go")
		if w, err := os.OpenFile(held, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
	})
	select {
	case err := <-up:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the adapter did not say up in 10s")
	}
	if !within(t, 10*time.Second, entered, "the Log write of the adapter's stderr began") {
		return
	}
	close(stop)
	if !within(t, 10*time.Second, gone, "the adapter's group ended after Stop") {
		return
	}
	select {
	case <-done:
		t.Error("Conformance returned while the Log write of the adapter's stderr was held")
	case <-time.After(2 * time.Second):
	}
	close(gate)
	within(t, 10*time.Second, done, "Conformance returned once its Log let go")
}

// Review #180 r2: Stop ends the wait for the why (the adapter's exec), and
// the run returns. The holder here says joined and keeps the why open in a
// process of its own (cat, until the FIFO is opened for writing): without
// Stop, the why is waited for holdWait (10s).
func TestStopEndsTheWaitForTheWhy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mark, fifo := filepath.Join(dir, "joined"), filepath.Join(dir, "fifo")
	mkfifo(t, fifo)
	t.Cleanup(func() { // the cat that keeps the why is let go
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
	})
	stop := make(chan struct{})
	opt := testOptions(t)
	opt.Stop = stop
	opt.Hold = []string{"sh", "-c", `echo held >&3; head -c 1 <&3 >/dev/null; echo joined >&3
		(exec 3>&-; exec cat "$1" >/dev/null) &
		: >"$0"; head -c 1 <&3 >/dev/null`, mark, fifo}
	done := make(chan []adapter.Violation, 1)
	go func() { done <- adapter.Conformance([]string{fakeBin}, opt) }()
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("the holder did not say joined within 5s")
		}
	}
	close(stop)
	select {
	case vs := <-done:
		if len(vs) != 0 {
			t.Errorf("violations %v after Stop, want none: the start was stopped", vs)
		}
	case <-time.After(5 * time.Second):
		t.Error("Conformance did not return 5s after Stop, while it waited for the why")
		<-done
	}
}

// Review #180 r1: a holder that says it failed with the word "stopped",
// with Stop open, is a holder that failed, not a run that was stopped.
func TestAHolderThatSaysStoppedFailed(t *testing.T) {
	for _, c := range []struct{ name, hold string }{
		{"instead of held", `echo "failed stopped" >&3`},
		{"after go", `echo held >&3; head -c 1 <&3 >/dev/null; echo "failed stopped" >&3`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			opt := testOptions(t)
			opt.Stop = make(chan struct{}) // open: no stop
			opt.Hold = []string{"sh", "-c", c.hold}
			vs := adapter.Conformance([]string{fakeBin}, opt)
			if len(vs) != 1 || !strings.Contains(vs[0].Detail, "stopped") {
				t.Errorf("violations %v, want one that says the holder's \"stopped\"", vs)
			}
		})
	}
}

// stopAt is a transcript writer that also hands each line to see.
type stopAt struct {
	testLog
	see func(string)
}

func (s stopAt) Write(p []byte) (int, error) {
	s.see(string(p))
	return s.testLog.Write(p)
}
