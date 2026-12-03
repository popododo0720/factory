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

// Review #157 r1, r2, #187 r1-r3: what of a group's output is judged once
// the adapter exits (SPEC 1), by what happened, not by time. Each
// fixture's adapter is the shell ($$, the group's leader) around the fake
// adapter ($0), and $1 a path of the test's.
//
//   - The adapter writes a bad line before it exits: judged, line.json.
//   - A child writes one after the checker has seen the adapter's exit
//     (SetExitSeen makes the mark seen), twice ExitGrace later, and before
//     the group ends (the holder ends it only once the child made the mark
//     wrote): judged (review #157 r2: SPEC said it was not; #187 r1: a
//     grace from the exit ended the reading first). Only the first process
//     has the child. The order is the marks'; the wait is only the gap
//     past the old grace. Not parallel: the hook is the package's.
//   - The same child, writing after the exit timeout has passed (after
//     stdin closed): the group still ran then, and that is process.exit;
//     its line is not judged (review #187 r2: an exit timeout with the
//     group still running returned success).
//   - A child closes stdout before the adapter exits and outlives the
//     exit timeout while holding holdExitedArg open: stdout hits EOF first,
//     and the checker still catches the running group as process.exit
//     (review #187 r3: gotStop waited for p.exited, not p.gone).
//   - A child that would write only once the test lets it, after the run:
//     it holds the FIFO $1 open for reading (<>: open now, on Linux and the
//     BSDs) and waits on it; the adapter exits only once the child made the
//     mark $2 after that open (review #187 r1: with no such mark, a child
//     not yet there passed too). The group ended before, so it writes
//     nothing, and nothing reads $1 any more.
func TestLinesOnceTheAdapterExits(t *testing.T) {
	t.Run("the adapter's line", func(t *testing.T) {
		t.Parallel()
		vs := adapter.Conformance([]string{"sh", "-c", `"$0"; echo '{bad'`, fakeBin}, testOptions(t))
		if !hasRule(vs, adapter.RuleLineJSON) {
			t.Errorf("violations %v, want a %s one", vs, adapter.RuleLineJSON)
		}
	})
	childLine := func(t *testing.T, opt adapter.Options, gap time.Duration) []adapter.Violation {
		dir := t.TempDir()
		seen, wrote := filepath.Join(dir, "seen"), filepath.Join(dir, "wrote")
		defer adapter.SetExitSeen(func() { os.WriteFile(seen, nil, 0o600) })()
		opt.Hold = []string{hold[0], holdExitedArg + dir}
		script := `if [ -e "$1/first" ]; then exec "$0"; fi; : >"$1/first"
"$0"; (while [ ! -e "$1/seen" ]; do :; done; sleep "$2"; echo '{bad'; : >"$1/wrote") & exit 0`
		s := strconv.FormatFloat(gap.Seconds(), 'f', 3, 64)
		vs := adapter.Conformance([]string{"sh", "-c", script, fakeBin, dir, s}, opt)
		if _, err := os.Stat(seen); err != nil {
			t.Fatalf("the checker did not record exitSeen: %v (violations %v)", err, vs)
		}
		if _, err := os.Stat(wrote); err != nil {
			t.Fatalf("the child did not write its line: %v (violations %v)", err, vs)
		}
		return vs
	}
	t.Run("a child's line once the exit is seen", func(t *testing.T) {
		opt := testOptions(t)
		vs := childLine(t, opt, 2*adapter.ExitGrace)
		if !hasRule(vs, adapter.RuleLineJSON) {
			t.Errorf("the child's line was on the pipe before the group ended, and violations are %v, want a %s one", vs, adapter.RuleLineJSON)
		}
	})
	t.Run("a child's line after the exit timeout", func(t *testing.T) {
		opt := testOptions(t)
		opt.ExitTimeout = time.Second
		vs := childLine(t, opt, opt.ExitTimeout+800*time.Millisecond)
		if !slices.ContainsFunc(vs, func(v adapter.Violation) bool {
			return v.Rule == adapter.RuleProcessExit && strings.Contains(v.Detail, "its process group had not ended")
		}) {
			t.Errorf("the group still ran at the exit timeout, and violations are %v, want a %s one: its process group had not ended", vs, adapter.RuleProcessExit)
		}
		if hasRule(vs, adapter.RuleLineJSON) {
			t.Errorf("violations %v: the line written after the exit timeout was judged", vs)
		}
	})
	t.Run("a child's group outlives stdout EOF", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		opt := testOptions(t)
		opt.ExitTimeout = 400 * time.Millisecond
		opt.Hold = []string{hold[0], holdExitedArg + dir}
		script := `if [ -e "$1/first" ]; then exec "$0"; fi; : >"$1/first"
"$0"; (sleep 1; : >"$1/wrote") </dev/null >/dev/null 2>&1 & exit 0`
		vs := adapter.Conformance([]string{"sh", "-c", script, fakeBin, dir}, opt)
		if _, err := os.Stat(filepath.Join(dir, "wrote")); err != nil {
			t.Fatalf("the child did not reach its end mark: %v (violations %v)", err, vs)
		}
		if !slices.ContainsFunc(vs, func(v adapter.Violation) bool {
			return v.Rule == adapter.RuleProcessExit && strings.Contains(v.Detail, "its process group had not ended")
		}) {
			t.Errorf("stdout hit EOF while the child's group outlived ExitTimeout, and violations are %v, want a %s one: its process group had not ended", vs, adapter.RuleProcessExit)
		}
	})
	t.Run("a child's line after the run", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		gate, ready := filepath.Join(dir, "gate"), filepath.Join(dir, "ready")
		mkfifo(t, gate)
		script := `"$0"; (exec 3<>"$1"; : >"$2"; read x <&3; echo '{bad') &
while [ ! -e "$2" ]; do :; done; exit 0`
		vs := adapter.Conformance([]string{"sh", "-c", script, fakeBin, gate, ready}, testOptions(t))
		if len(vs) > 0 {
			t.Errorf("violations %v, want none", vs)
		}
		if _, err := os.Stat(ready); err != nil {
			t.Fatalf("the child did not hold the FIFO before the adapter exited: %v", err)
		}
		// A reader takes a writer; none: ENXIO.
		w, err := os.OpenFile(gate, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			w.Write([]byte("\n")) // lets it go
			w.Close()
			t.Fatal("the child still waits after the run: the group was not ended")
		}
		if !errors.Is(err, syscall.ENXIO) {
			t.Fatalf("open %s for writing: %v, want ENXIO (no reader)", gate, err)
		}
	})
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

func hasRule(vs []adapter.Violation, rule string) bool {
	for _, v := range vs {
		if v.Rule == rule {
			return true
		}
	}
	return false
}

// mkfifo makes a FIFO with mkfifo(1): Go's syscall has no Mkfifo on aix,
// illumos and solaris, and these tests are for every unix.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("mkfifo", "-m", "600", path).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v\n%s", err, out)
	}
}

// Each process of the run is cleaned up, whichever turn or start fails
// (review #136 r1, #192 r1). The FIFO fixture waits for ready ($3) before
// closing stdout so ENXIO after return proves the group was killed.
func TestEveryProcessIsCleanedUp(t *testing.T) {
	checkTurnFailureCleansGroup := func(t *testing.T, turnID, script, which string) {
		t.Helper()
		dir := t.TempDir()
		first, gate, ready := filepath.Join(dir, "first"), filepath.Join(dir, "gate"), filepath.Join(dir, "ready")
		mkfifo(t, gate)
		vs := adapter.Conformance([]string{"sh", "-c", script, fakeBin, first, gate, ready}, testOptions(t))
		wantDetail := turnID + ": adapter stopped during the turn"
		if !slices.ContainsFunc(vs, func(v adapter.Violation) bool {
			return v.Rule == adapter.RuleProcessExit && strings.Contains(v.Detail, wantDetail)
		}) {
			t.Fatalf("violations %v, want a %s one for %s: the %s process did not end its turn", vs, adapter.RuleProcessExit, turnID, which)
		}
		if _, err := os.Stat(ready); err != nil {
			t.Fatalf("the child did not hold the FIFO before the adapter went on: %v", err)
		}
		// A reader takes a writer; none: ENXIO.
		w, err := os.OpenFile(gate, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			w.Write([]byte("\n")) // lets it go
			w.Close()
			t.Fatalf("the %s process's child still waits after the run: its group was not ended", which)
		}
		if !errors.Is(err, syscall.ENXIO) {
			t.Fatalf("open %s for writing: %v, want ENXIO (no reader)", gate, err)
		}
	}
	t.Run("the first fails a turn", func(t *testing.T) {
		t.Parallel()
		script := `(exec >/dev/null; exec 3<>"$2"; : >"$3"; read x <&3) &
while [ ! -e "$3" ]; do :; done; exec "$0" -break close-stdout`
		checkTurnFailureCleansGroup(t, "turn-1", script, "first")
	})
	t.Run("the second does not start", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
		script := `if [ -e "$1" ]; then : >"$2"; exec "$0" -break no-ready; fi; : >"$1"; exec "$0"`
		vs := adapter.Conformance([]string{"sh", "-c", script, fakeBin, first, second}, testOptions(t))
		if _, err := os.Stat(first); err != nil {
			t.Fatalf("the first process did not start: %v (violations %v)", err, vs)
		}
		if _, err := os.Stat(second); err != nil {
			t.Fatalf("the second process did not reach its failing branch: %v (violations %v)", err, vs)
		}
		if len(vs) != 1 || vs[0].Rule != adapter.RuleReadyFirst {
			t.Errorf("violations %v, want one %s one: the second process did not say ready", vs, adapter.RuleReadyFirst)
		}
	})
	t.Run("the second fails a turn", func(t *testing.T) {
		t.Parallel()
		// The second's group has a child that holds the FIFO $2 open for
		// reading (<>, not holding stdout) and waits on it; the adapter goes
		// on only once the child made the mark $3 after that open (review
		// #187 r1), then closes its stdout in its first turn and stays: the
		// run ends there (a bad line would end it through cleanup).
		script := `if [ -e "$1" ]; then (exec >/dev/null; exec 3<>"$2"; : >"$3"; read x <&3) &
while [ ! -e "$3" ]; do :; done; exec "$0" -break close-stdout; fi; : >"$1"; exec "$0"`
		checkTurnFailureCleansGroup(t, "turn-4", script, "second")
	})
}
