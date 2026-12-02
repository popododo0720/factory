//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// -args N: fvrun's arguments in a file on a descriptor (the U2 design,
// u2-argv-transport.md).

// nulled: each argument ended by a NUL, the bytes fv's printf '%s\0' writes.
func nulled(args []string) []byte {
	var b []byte
	for _, a := range args {
		b = append(append(b, a...), 0)
	}
	return b
}

// argsFile: a file with these bytes.
func argsFile(t *testing.T, b []byte) *os.File {
	t.Helper()
	f := tempFile(t)
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	return f
}

// echoArgv: a CMD that writes its arguments to its stdout, each ended by a
// NUL.
func echoArgv(args ...string) []string {
	return append([]string{"/bin/sh", "-c", `printf '%s\0' "$@"`, "sh"}, args...)
}

// tricky: arguments a shell, a flag parser or a split could change. No
// long ones: these must fit next to a large environment; long arguments are
// TestArgsTooLongForTheKernel's (review #147 r1).
var tricky = []string{"", " ", "a b", "-max", "1", "--", "-args", "5", "\n", "x\n", "\t", `'"$HOME` + "`*?", "\xff\xfe", "é", `\`, "%s", "-", "a=b", ""}

// viaFile: fvrun run with -args 5, these arguments in the file on 5.
func viaFile(t *testing.T, s setup, args []string) *fv {
	t.Helper()
	s.files = map[int]*os.File{5: argsFile(t, nulled(args))}
	return runFv(t, s, []string{"-args", "5"})
}

func TestArgsFromAFile(t *testing.T) {
	t.Run("parse", func(t *testing.T) {
		began := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
		for _, opts := range [][]string{nil, {"-max", "1.5"}, {"-run", "d", "-note", "cli g: x", "-tail", "stdout", "-max", "30"}} {
			args := fvrunArgs(opts, tricky...)
			want, err := parse(args, began)
			if err != nil {
				t.Fatal(err)
			}
			fd, err := syscall.Dup(int(argsFile(t, nulled(args)).Fd()))
			if err != nil {
				t.Fatal(err)
			}
			got, err := parse([]string{"-args", strconv.Itoa(fd)}, began)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%q: -args gave %+v, %v; want %+v", opts, got, err, want)
			}
		}
	})
	t.Run("CMD gets the same bytes", func(t *testing.T) {
		t.Parallel()
		direct := runFv(t, setup{only: true}, fvrunArgs(nil, echoArgv(tricky...)...))
		direct.wantCode(0)
		f := viaFile(t, setup{only: true}, fvrunArgs(nil, echoArgv(tricky...)...))
		f.wantCode(0)
		f.nothingLeft()
		if want := string(nulled(tricky)); direct.stdout() != want || f.stdout() != want {
			t.Errorf("CMD got %q with -args, %q without; want %q", f.stdout(), direct.stdout(), want)
		}
	})
	t.Run("with -run and -note", func(t *testing.T) {
		t.Parallel()
		dir := runDir(t)
		f := viaFile(t, setup{only: true}, fvrunArgs([]string{"-run", dir, "-note", "cli x", "-tail", "stderr"}, echoArgv(tricky...)...))
		f.wantCode(0)
		if f.stdout() != string(nulled(tricky)) {
			t.Errorf("CMD got %q", f.stdout())
		}
		if b, err := os.ReadFile(dir + "/evidence/transcript.md"); err != nil || !strings.Contains(string(b), " cli x -> exit 0\n") {
			t.Errorf("transcript: %q, %v", b, err)
		}
	})
	// CMD does not get descriptor 5: fvrun closed it. Without -args, the
	// same file on 5 reaches CMD (the check sees it when it is there).
	has5 := []string{"/bin/sh", "-c", "test -e /proc/self/fd/5 && echo has5; exit 0"}
	t.Run("CMD does not get N", func(t *testing.T) {
		t.Parallel()
		f := viaFile(t, setup{only: true}, fvrunArgs(nil, has5...))
		f.wantCode(0)
		if f.stdout() != "" {
			t.Errorf("CMD got descriptor 5: %q", f.stdout())
		}
		other := runFv(t, setup{only: true, files: map[int]*os.File{5: argsFile(t, nil)}}, fvrunArgs(nil, has5...))
		other.wantCode(0)
		if other.stdout() != "has5\n" {
			t.Errorf("the check does not see a descriptor 5 CMD has: %q", other.stdout())
		}
	})
	// Review #145 r1: the file on N is also CMD's stdin (one open file, one
	// offset): CMD reads all of it, as it does without -args.
	t.Run("the offset is not moved", func(t *testing.T) {
		t.Parallel()
		b := nulled(fvrunArgs(nil, "/bin/cat"))
		for _, via := range []bool{false, true} {
			in := argsFile(t, b)
			if _, err := in.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			s, args := setup{only: true, stdin: in}, fvrunArgs(nil, "/bin/cat")
			if via {
				s.files, args = map[int]*os.File{5: in}, []string{"-args", "5"}
			}
			f := runFv(t, s, args)
			f.wantCode(0)
			if f.stdout() != string(b) {
				t.Errorf("-args %v: CMD read %q from its stdin, want %q", via, f.stdout(), b)
			}
		}
	})
}

// Review #145 r1: N not blocking, under each descriptor limit from 3: the
// same answer as without -args (125 for too few descriptors, or CMD runs),
// never the Go runtime's death for a poller opened before prep's look.
func TestArgsUnderEveryDescriptorLimit(t *testing.T) {
	parallelRuns(t, 10, func(t *testing.T, k int) {
		limit := []string{"FVRUN_TEST_NOFILE=" + strconv.Itoa(k+3)}
		direct := runFv(t, setup{only: true, env: limit}, fvrunArgs(nil, fixtureArgv("pid")...))
		direct.nothingLeft()
		f := viaFile(t, setup{only: true, env: append(limit, "FVRUN_TEST_NONBLOCK=5")}, fvrunArgs(nil, fixtureArgv("pid")...))
		f.nothingLeft()
		if f.code != direct.code || len(f.all) != len(direct.all) {
			t.Fatalf("limit %d: %d %q with -args, %d %q without; stderr: %s", k+3, f.code, f.all, direct.code, direct.all, f.stderr())
		}
		switch f.code {
		case exitNotRun:
			if !strings.Contains(f.stderr(), "too few descriptors") {
				t.Errorf("limit %d: 125 for another reason: %s", k+3, f.stderr())
			}
		case 0:
		default:
			t.Errorf("limit %d: exit %d, want 125 or 0; stderr: %s", k+3, f.code, f.stderr())
		}
	})
}

// fits: whether the kernel takes this command line from this process: the
// environment fvrun gives CMD is this process's. The command runs (its
// output goes nowhere).
func fits(t *testing.T, argv []string) bool {
	err := exec.Command(argv[0], argv[1:]...).Run()
	if errors.Is(err, syscall.E2BIG) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// most: the largest n from 0 up to max with which line(n) fits (fatal if
// line(0) does not, or line(max) does).
func most(t *testing.T, max int, line func(n int) []string) int {
	lo, hi := 0, max
	if !fits(t, line(lo)) || fits(t, line(hi)) {
		t.Fatalf("the kernel's limit is not between 0 and %d", max)
	}
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; fits(t, line(mid)) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// zs: total bytes of z, in arguments of 100,000 bytes and one for the rest.
func zs(total int) []string {
	piece := strings.Repeat("z", 100000)
	var out []string
	for ; total > len(piece); total -= len(piece) {
		out = append(out, piece)
	}
	return append(out, piece[:total])
}

// A CMD too long for the kernel: fvrun starts (its own command line is
// small), the fork's exec says E2BIG, and fvrun ends with 125, ran nothing.
// Each edge is measured here, for the command line that runs (review #145
// r1, r2: the limits are the stack limit's and move with the environment):
// the most that fits runs through -args with every byte, one byte more is
// 125; fvrun with that CMD on its own command line cannot be started at
// all, which is what -args is for.
func TestArgsTooLongForTheKernel(t *testing.T) {
	t.Parallel()
	true_ := func(n int) []string { return append([]string{"/bin/true"}, zs(n)...) }
	echo := func(n int) []string { return echoArgv(zs(n)...) }
	one := func(n int) []string { return []string{"/bin/true", strings.Repeat("z", n)} }
	lo := most(t, 7_000_000, true_)
	t.Logf("the most bytes of arguments /bin/true takes here: %d", lo)
	err := exec.Command(exe, append([]string{"fvrun", "--"}, true_(lo)...)...).Run()
	if !errors.Is(err, syscall.E2BIG) {
		t.Fatalf("fvrun with CMD on its own command line: %v, want E2BIG", err)
	}
	t.Run("the most", func(t *testing.T) {
		t.Parallel()
		viaFile(t, setup{}, fvrunArgs(nil, true_(lo)...)).wantCode(0)
	})
	t.Run("one byte more", func(t *testing.T) {
		t.Parallel()
		viaFile(t, setup{}, fvrunArgs(nil, true_(lo+1)...)).notRun("argument list too long: ran nothing")
	})
	t.Run("the most, every byte", func(t *testing.T) {
		t.Parallel()
		n := most(t, 7_000_000, echo)
		f := viaFile(t, setup{}, fvrunArgs(nil, echo(n)...))
		f.wantCode(0)
		f.nothingLeft()
		if want := nulled(zs(n)); f.stdout() != string(want) {
			t.Errorf("CMD got %d bytes, want %d", len(f.stdout()), len(want))
		}
		viaFile(t, setup{}, fvrunArgs(nil, echo(n+1)...)).notRun("argument list too long: ran nothing")
	})
	// One argument: the kernel's limit is 32 pages with its NUL, or less
	// when the whole is less (a small stack).
	t.Run("the longest argument", func(t *testing.T) {
		t.Parallel()
		pages := os.Getpagesize() * 32
		n := most(t, pages, one)
		t.Logf("the longest argument here: %d bytes (32 pages: %d)", n, pages)
		viaFile(t, setup{}, fvrunArgs(nil, one(n)...)).wantCode(0)
		viaFile(t, setup{}, fvrunArgs(nil, one(n+1)...)).notRun("argument list too long: ran nothing")
		viaFile(t, setup{}, fvrunArgs(nil, one(pages)...)).notRun("argument list too long: ran nothing")
	})
	// Over 6 MiB, over any stack's limit, under fvrun's: the kernel's 125.
	t.Run("7 MB", func(t *testing.T) {
		t.Parallel()
		viaFile(t, setup{}, fvrunArgs(nil, true_(7_000_000)...)).notRun("argument list too long: ran nothing")
	})
}

// The -args tests (all but the kernel's edges) do not depend on the
// environment go test was given: run again in a test process whose
// environment is more than any command line takes (padEnv), they pass. One
// that gives fvrun the test's environment fails there with E2BIG (reviews
// #148 r1-r3; #150 r1: TestArgsRefused did).
//
// That run has a limit of its own, under go test's: bound, or half the time
// go test has left. It runs under subreap, so at the limit, or if this test
// process ends first, it and every process below it end, also an fvrun in
// a group of its own (review #150 r2, r3; #155 r1).
func TestArgsTestsKeepToTheirEnvironment(t *testing.T) {
	if os.Getenv(padEnv) != "" {
		t.Skip("the run with the pad")
	}
	skip := "TestArgsTooLongForTheKernel|TestArgsTestsKeepToTheirEnvironment"
	if testing.CoverMode() != "" {
		// Under go test -cover the descriptor limits fail on main too: a
		// covered fvrun at limit 5 exits 2 (too few descriptors).
		skip += "|TestArgsUnderEveryDescriptorLimit"
	}
	limit := bound
	if end, ok := t.Deadline(); ok && time.Until(end)/2 < limit {
		limit = time.Until(end) / 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	// The pad is the run's own (TestMain): it starts with no more than
	// coverage's directory, as fvrun does under only.
	run := reaped(ctx, append(coverEnv(), padEnv+"=1"), exe, "-test.run", "^TestArgs", "-test.skip", "^("+skip+")$", "-test.count=1")
	out, err := run.CombinedOutput()
	if v := padVerdict(err, ctx.Err() != nil, limit); v != "" {
		t.Errorf("the -args tests, in a test process with 7 MB more of environment: %s\n%s", v, out)
	}
}

// padVerdict: what the end of the padded run says, "" if it passed. A pass
// stays a pass when the limit came after it (review #150 r3: "killed
// (<nil>)" beside the run's PASS). Past the limit, all below it were ended
// only when subreap says so (subreapTERM; review #160 r2: its exit 4 was
// told as all ended).
func padVerdict(err error, late bool, limit time.Duration) string {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return ""
	case late && errors.As(err, &ee) && ee.ExitCode() == subreapTERM:
		return fmt.Sprintf("did not end within %v: it and all below it were ended (%v)", limit, err)
	case late:
		return fmt.Sprintf("did not end within %v, and not all below it are known to be ended (%v)", limit, err)
	default:
		return err.Error()
	}
}

func TestPadVerdictKeepsAPass(t *testing.T) {
	exit := func(code int) error {
		return exec.Command("/bin/sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	}
	termed, left, failed := exit(subreapTERM), exit(subreapLeft), exit(1)
	for _, c := range []struct {
		err  error
		late bool
		want string
	}{
		{nil, false, ""},
		{nil, true, ""}, // passed, and the limit came after
		{failed, false, "exit status 1"},
		{termed, true, "did not end within 1s: it and all below it were ended (exit status 3)"},
		{left, true, "did not end within 1s, and not all below it are known to be ended (exit status 4)"},
		{failed, true, "did not end within 1s, and not all below it are known to be ended (exit status 1)"},
	} {
		if got := padVerdict(c.err, c.late, time.Second); got != c.want {
			t.Errorf("padVerdict(%v, %v) = %q, want %q", c.err, c.late, got, c.want)
		}
	}
}

// Review #150 r3: at its limit a run under subreap ends with every process
// below it, one stopped in a session of its own too (as the fvrun of a
// padded run was), and nothing is left. They ignore HUP, as under nohup:
// the kernel's HUP and CONT to an orphaned group with a stopped process
// (one whose parent is gone) does not end them, nor would it where a
// subreaper of the same session takes them in. Each of them holds the write
// end of a pipe of this test's (descriptor 9, as a fixture's report): when
// the read end sees its end, all of them have ended.
func TestSubreapEndsEverythingBelow(t *testing.T) {
	r, w := reportPipe(t)
	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ctx, limit := context.WithCancel(context.Background())
	defer limit()
	run := reaped(ctx, stopkidEnv(), stopkidArgv()...)
	run.Stdout, run.Stderr = out, out
	run.ExtraFiles = make([]*os.File, reportFD-2)
	run.ExtraFiles[reportFD-3] = w
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := kidStopped(r); err != nil {
		limit()
		run.Wait()
		t.Fatal(err)
	}
	limit()
	err = run.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != subreapTERM {
		t.Errorf("subreap ended %v, want exit %d (TERM)", err, subreapTERM)
	}
	allGone(t, r)
}

// Review #160 r1: the test that runs subreap ends first: by SIGKILL, and
// nobody reads subreap's stderr any more (it died writing there, SIGPIPE);
// or by a Ctrl-C to the test's process group (it was in that group). The
// test here is "outer": ARGV under reaped, as the padded run is, with its
// stderr and report pipe. subreap still ends everything below it.
func TestSubreapOutlivesItsTest(t *testing.T) {
	for _, end := range []string{"KILL, its stderr unread", "INT to its group"} {
		t.Run(end, func(t *testing.T) {
			r, w := reportPipe(t)
			er, ew, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer er.Close()
			defer ew.Close()
			outer := exec.Command(exe, append([]string{"outer"}, stopkidArgv()...)...)
			outer.Env = stopkidEnv()
			outer.Stdout, outer.Stderr = ew, ew
			outer.ExtraFiles = make([]*os.File, reportFD-2)
			outer.ExtraFiles[reportFD-3] = w
			outer.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := outer.Start(); err != nil {
				t.Fatal(err)
			}
			w.Close()
			ew.Close()
			if err := kidStopped(r); err != nil {
				outer.Process.Signal(syscall.SIGTERM)
				outer.Wait()
				t.Fatal(err)
			}
			if end == "INT to its group" {
				// Its group's number: outer's, not waited for yet.
				syscall.Kill(-outer.Process.Pid, syscall.SIGINT)
			} else {
				er.Close()
				outer.Process.Kill()
			}
			outer.Wait()
			allGone(t, r)
		})
	}
}

// Review #160 r1, r2: subreap says it ended them only when it did. A
// process it cannot open (pidfd_open) or signal (KILL) is not ended: the
// fault is made before the call, which is not made, so the process is
// there. subreap then ends with subreapLeft and what failed, at once; and
// the others are ended, also one that comes to it when another ends (r2: a
// failed one stopped the sweep, and the stopped grandchild was left). The
// run is one of them (r2: its KILL's error was dropped, and subreap waited
// for it with no end). Its children it cannot list: it starts nothing
// (subreapNoList).
//
// The run: "run" in a group of its own; "a", a child in a group of its own
// that waits for a file; and, but where the run is the one that fails, "b",
// a child that stops a sleep ("kid") and hangs. The one that fails is
// alive after subreap ended, and the others gone. Then the test makes the
// file and waits for all to be gone (the pipe's end), before its
// directory goes.
func TestSubreapSaysWhatItCouldNotEnd(t *testing.T) {
	for _, c := range []struct {
		name, fail, who string // who: the one that fails
		code            int
		says            string
	}{
		{"open", "open", "a", subreapLeft, "pidfd_open: operation not permitted"},
		{"kill", "kill", "a", subreapLeft, "KILL: operation not permitted"},
		{"the run's kill", "kill", "run", subreapLeft, "(the run): KILL: operation not permitted"},
		{"list", "list", "", subreapNoList, "cannot be listed, so nothing is started"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			file, target := filepath.Join(dir, "go"), filepath.Join(dir, "target")
			r, w := reportPipe(t)
			t.Cleanup(func() { // before the directory's: what is left ends
				w.Close()
				os.WriteFile(file, nil, 0o600)
				allGone(t, r)
			})
			// A file, not a pipe: a run that is left holds it, and Wait would
			// wait for its end.
			outf, err := os.Create(filepath.Join(dir, "out"))
			if err != nil {
				t.Fatal(err)
			}
			defer outf.Close()
			ctx, limit := context.WithTimeout(context.Background(), bound)
			defer limit()
			// HUP ignored, as under nohup: a stopped one that is left is not
			// ended by the kernel's HUP to its orphaned group.
			steps := []string{"ignhup", "me", "run", "spawn", "group", "{", "me", "a", "waitfile", file, "}"}
			labels := []string{"run", "a"}
			if c.who != "run" {
				steps = append(steps, "spawn", "group", "{", "me", "b", "stopkid", "hang", "}")
				labels = append(labels, "b", "kid")
			}
			fail := "-fail=" + c.fail + ":" + target
			if c.fail == "list" {
				fail, labels = "-fail=list", nil
			}
			run := reaped(ctx, stopkidEnv(), append([]string{fail}, fixtureArgv(append(steps, "waitfile", file)...)...)...)
			run.Stdout, run.Stderr = outf, outf
			run.ExtraFiles = make([]*os.File, reportFD-2)
			run.ExtraFiles[reportFD-3] = w
			if err := run.Start(); err != nil {
				t.Fatal(err)
			}
			w.Close()
			br := bufio.NewReader(r)
			r.SetReadDeadline(time.Now().Add(bound))
			pids := map[string]int{}
			for len(pids) < len(labels) {
				l, err := br.ReadString('\n')
				label, n, _ := strings.Cut(strings.TrimSpace(l), " ")
				pid, aerr := strconv.Atoi(n)
				if err != nil || aerr != nil || !slices.Contains(labels, label) {
					limit()
					run.Wait()
					t.Fatalf("got %q (%v), want one of %q and its pid", l, err, labels)
				}
				pids[label] = pid
			}
			if c.who != "" {
				if err := os.WriteFile(target, []byte(strconv.Itoa(pids[c.who])), 0o600); err != nil {
					t.Fatal(err)
				}
				limit()
			}
			start := time.Now()
			err = run.Wait()
			said := fileText(t, outf)
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != c.code {
				t.Errorf("subreap ended %v after %v, want exit %d; it said:\n%s", err, time.Since(start), c.code, said)
			}
			if !strings.Contains(said, c.says) || strings.Contains(said, "ended\n") {
				t.Errorf("subreap said:\n%s\nwant %q, and no word of all ended", said, c.says)
			}
			for label, pid := range pids {
				// The one that failed, and what it holds: the run holds a.
				want := label == c.who || c.who == "run" && label == "a"
				if live := alive(pid); live != want {
					t.Errorf("%s (%d) alive after subreap: %v, want %v", label, pid, live, want)
				}
			}
			if c.fail == "list" {
				if b, _ := br.Peek(1); len(b) > 0 {
					t.Errorf("the run started: it reported %q", b)
				}
			}
		})
	}
}

// alive: pid is there and has not ended (no zombie).
func alive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	i := strings.LastIndexByte(string(b), ')')
	return err == nil && i > 0 && len(b) > i+2 && b[i+2] != 'Z' && b[i+2] != 'X'
}

// reportPipe: a pipe for descriptor 9 of what the test starts.
func reportPipe(t *testing.T) (r, w *os.File) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	return r, w
}

// stopkidArgv: a fixture that ignores HUP and starts one in a session of
// its own that starts a sleep and stops it (it reports "kid PID"); then
// they hang. stopkidEnv: PATH for that sleep, the same on every machine,
// no part of this test's environment.
func stopkidArgv() []string {
	return fixtureArgv("ignhup", "spawn", "session", "{", "stopkid", "hang", "}", "hang")
}

func stopkidEnv() []string { return append(coverEnv(), "PATH=/usr/bin:/bin") }

// kidStopped reads the report until "kid PID", then waits for that process
// to be stopped (its state T, read, not signaled), at most bound.
func kidStopped(r *os.File) error {
	r.SetReadDeadline(time.Now().Add(bound))
	var got []byte
	kid := 0
	for kid == 0 {
		b := make([]byte, 512)
		n, err := r.Read(b)
		got = append(got, b[:n]...)
		if err != nil {
			return fmt.Errorf("no kid reported (%v): %q", err, got)
		}
		lines := strings.Split(string(got), "\n")
		for _, l := range lines[:len(lines)-1] { // whole lines only
			if v, ok := strings.CutPrefix(l, "kid "); ok {
				kid, _ = strconv.Atoi(v)
			}
		}
	}
	stopped := func() bool {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", kid))
		i := strings.LastIndexByte(string(b), ')')
		return err == nil && i > 0 && len(b) > i+2 && b[i+2] == 'T'
	}
	for until := time.Now().Add(bound); !stopped(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			return fmt.Errorf("%d is not stopped after %v", kid, bound)
		}
	}
	return nil
}

// allGone: the report's read end sees its end within bound: no process
// below holds the write end any more.
func allGone(t *testing.T, r *os.File) {
	t.Helper()
	r.SetReadDeadline(time.Now().Add(bound))
	if b, err := io.ReadAll(r); err != nil {
		t.Errorf("%v after subreap ended, a process below it still holds the pipe (%v; %q)", bound, err, b)
	}
}

// Review #145 r2: a read of the file that a signal cuts short (EINTR) is
// made again, however many times: CMD runs as with no EINTR.
func TestArgsReadAgainAfterEINTR(t *testing.T) {
	// N,K: K bytes read first, then N reads fail; each read again must be at
	// the offset where the last one ended (review #147 r1). The file is over
	// 100 bytes on any path of the test binary, so K < 100 is a short read
	// (review #148 r1), and each of the N is said on stderr.
	label := strings.Repeat("read-again-", 10)
	args := fvrunArgs(nil, fixtureArgv("me", label)...)
	for _, c := range []struct{ n, k int }{{1, 0}, {3, 0}, {1000, 0}, {1, 4}, {3, 4}, {3, 1}, {1000, 99}} {
		t.Run(fmt.Sprintf("%d,%d", c.n, c.k), func(t *testing.T) {
			t.Parallel()
			if size := len(nulled(args)); size <= c.k || size < 100 {
				t.Fatalf("the file is %d bytes: no short read of %d", size, c.k)
			}
			f := viaFile(t, setup{only: true, env: []string{fmt.Sprintf("FVRUN_TEST_EINTR=%d,%d", c.n, c.k)}}, args)
			f.wantCode(0)
			f.nothingLeft()
			if len(f.all) != 1 || !strings.HasPrefix(f.all[0], label+" ") {
				t.Errorf("CMD did not run: %q; stderr: %s", f.all, f.stderr())
			}
			if want := strings.Repeat(fmt.Sprintf("test: EINTR at %d\n", c.k), c.n); f.stderr() != want {
				t.Errorf("stderr %q, want %d EINTRs at %d", f.stderr(), c.n, c.k)
			}
		})
	}
}

// Each refusal: exit 2, CMD not run, nothing left; and the same with the
// one thing that is wrong put right runs CMD.
func TestArgsRefused(t *testing.T) {
	good := nulled(fvrunArgs(nil, fixtureArgv("pid")...))
	at5 := func(b []byte) func(t *testing.T) map[int]*os.File {
		return func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, b)} }
	}
	pipe := func(t *testing.T) map[int]*os.File {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		if _, err := w.Write(good); err != nil {
			t.Fatal(err)
		}
		w.Close()
		return map[int]*os.File{5: r}
	}
	// A file of this size that has no blocks: refused before it is held.
	// In the test's directory, or else in /dev/shm (tmpfs has files of
	// 2^56 bytes).
	sparse := func(size int64) func(t *testing.T) map[int]*os.File {
		return func(t *testing.T) map[int]*os.File {
			var errs []error
			for _, dir := range []string{t.TempDir(), "/dev/shm"} {
				f, err := os.CreateTemp(dir, "sparse")
				if err == nil {
					t.Cleanup(func() { f.Close(); os.Remove(f.Name()) })
					if err = f.Truncate(size); err == nil {
						return map[int]*os.File{5: f}
					}
				}
				errs = append(errs, err)
			}
			t.Skipf("no file system here has a file of %d bytes: %v", size, errs)
			return nil
		}
	}
	cut := len(good) / 2
	if good[cut-1] == 0 {
		cut++
	}
	// maxArgs arguments, and one more.
	most := append(nulled([]string{"--", "/bin/true"}), make([]byte, maxArgs-2)...)
	tooMany := append(most[:len(most):len(most)], 0)
	// maxArgsFile bytes, the last a NUL.
	biggest := nulled([]string{"--", "/bin/true"})
	for _, a := range zs(maxArgsFile) {
		biggest = append(append(biggest, a...), 0)
	}
	biggest = append(biggest[:maxArgsFile-1:maxArgsFile-1], 0)
	for _, c := range []struct {
		name  string
		args  []string
		files func(t *testing.T) map[int]*os.File
		stdin func(t *testing.T) *os.File
		say   string
	}{
		{name: "the file is empty", args: []string{"-args", "5"}, files: at5(nil), say: "-args 5: the file is empty or does not end with a NUL"},
		{name: "no NUL at the end", args: []string{"-args", "5"}, files: at5(good[:len(good)-1]), say: "-args 5: the file is empty or does not end with a NUL"},
		{name: "the file cut short", args: []string{"-args", "5"}, files: at5(good[:cut]), say: "-args 5: the file is empty or does not end with a NUL"},
		{name: "N not open", args: []string{"-args", "5"}, say: "-args 5: bad file descriptor"},
		{name: "N a pipe", args: []string{"-args", "5"}, files: pipe, say: "-args 5: not a plain file"},
		{name: "N empty", args: []string{"-args", ""}, files: at5(good), say: `-args "": N is a descriptor, from 3 to 1048576`},
		{name: "N under 3", args: []string{"-args", "0"}, stdin: func(t *testing.T) *os.File { return argsFile(t, good) }, say: `-args "0": N is a descriptor, from 3 to 1048576`},
		{name: "N not a number", args: []string{"-args", "5x"}, files: at5(good), say: `-args "5x": N is a descriptor, from 3 to 1048576`},
		{name: "N over 2^20", args: []string{"-args", "1048577"}, files: at5(good), say: `-args "1048577": N is a descriptor, from 3 to 1048576`},
		{name: "N far over", args: []string{"-args", "99999999999999999999"}, files: at5(good), say: `N is a descriptor, from 3 to 1048576`},
		{name: "N 2^64+5, 5 in 64 bits", args: []string{"-args", "18446744073709551621"}, files: at5(good), say: `N is a descriptor, from 3 to 1048576`},
		{name: "N 2^20, not open", args: []string{"-args", "1048576"}, files: at5(good), say: "-args 1048576: bad file descriptor"},
		{name: "-args in the file", args: []string{"-args", "5"}, say: "flag provided but not defined: -args",
			files: func(t *testing.T) map[int]*os.File {
				return map[int]*os.File{5: argsFile(t, nulled([]string{"-args", "6"})), 6: argsFile(t, good)}
			}},
		{name: "more after -args N", args: []string{"-args", "5", "--", "/bin/true"}, files: at5(good), say: "flag provided but not defined: -args"},
		{name: "one byte over 8 MiB", args: []string{"-args", "5"}, files: sparse(maxArgsFile + 1), say: "-args 5: 8388609 bytes, over 8388608: no command that long can run"},
		{name: "2^56 bytes", args: []string{"-args", "5"}, files: sparse(1 << 56), say: "bytes, over 8388608: no command that long can run"},
		{name: "one argument over 2^20", args: []string{"-args", "5"}, files: at5(tooMany), say: "-args 5: 1048577 arguments, over 1048576: no command with that many can run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := setup{only: true}
			if c.files != nil {
				s.files = c.files(t)
			}
			if c.stdin != nil {
				s.stdin = c.stdin(t)
			}
			f := runFv(t, s, c.args)
			f.wantCode(exitUsage)
			f.nothingLeft()
			if len(f.all) != 0 {
				t.Errorf("CMD ran: %q", f.all)
			}
			if !strings.Contains(f.stderr(), c.say) {
				t.Errorf("fvrun said %q, want %q in it", f.stderr(), c.say)
			}
		})
	}
	// Put right: the whole file, on 5, as a file.
	t.Run("the same, right", func(t *testing.T) {
		t.Parallel()
		f := viaFile(t, setup{only: true}, fvrunArgs(nil, fixtureArgv("pid")...))
		f.wantCode(0)
		f.nothingLeft()
		if len(f.all) != 1 || !strings.HasPrefix(f.all[0], "pid ") {
			t.Errorf("CMD did not run: %q", f.all)
		}
	})
	// At the limits, read: the kernel says no to the command (125), not
	// fvrun to the file.
	for name, b := range map[string][]byte{"8 MiB": biggest, "2^20 arguments": most} {
		t.Run(name+", the kernel's no", func(t *testing.T) {
			t.Parallel()
			f := runFv(t, setup{only: true, files: at5(b)(t)}, []string{"-args", "5"})
			f.notRun("argument list too long: ran nothing")
		})
	}
}
