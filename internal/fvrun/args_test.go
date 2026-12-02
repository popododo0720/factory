//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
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
func TestArgsTestsKeepToTheirEnvironment(t *testing.T) {
	if os.Getenv(padEnv) != "" {
		t.Skip("the run with the pad")
	}
	skip := "TestArgsTooLongForTheKernel|TestArgsTestsKeepToTheirEnvironment"
	// The pad is the run's own (TestMain): it starts with no more than
	// coverage's directory, as fvrun does under only.
	limit := padLimit(t.Deadline())
	out, verdict := padRun(limit, append(coverEnv(), padEnv+"=1"), nil, "-test.run", "^TestArgs", "-test.skip", "^("+skip+")$", "-test.count=1")
	if verdict != "" {
		t.Errorf("the -args tests, in a test process with 7 MB more of environment: %s\n%s", verdict, out)
	}
}

// padShares: the time go test has left is cut in so many shares, one for
// the padded run, one for the wait for what still holds its output after
// its KILL (padRun), and the rest for the words on it and the test's end
// (review #155 r1; #174 r1: halves for the first two left none, and go
// test's timeout ended the test before it said why).
const padShares = 3

// padLimit: the padded run's own limit, under go test's: bound, or one
// share of the time go test has left (t.Deadline's).
func padLimit(deadline time.Time, ok bool) time.Duration {
	if share := time.Until(deadline) / padShares; ok && share < bound {
		return share
	}
	return bound
}

// padRun runs the test binary with args, the environment env (only it) and
// files from descriptor 3 on, for at most limit; then it is sent KILL, and
// what still holds its output is waited for at most limit more
// (WaitDelay): with padLimit's limit, two of the padShares. out: what it
// wrote; verdict: padVerdict's.
func padRun(limit time.Duration, env []string, files []*os.File, args ...string) (out []byte, verdict string) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	run := exec.CommandContext(ctx, exe, args...)
	run.Env = append([]string{}, env...) // not nil: nil is the test's environment
	run.ExtraFiles = files
	run.WaitDelay = limit
	out, err := run.CombinedOutput()
	return out, padVerdict(err, ctx.Err() != nil, limit)
}

// padVerdict: what the end of the padded run says, "" if it passed. A pass
// stays a pass when the limit came after it (review #150 r3: "killed
// (<nil>)" beside the run's PASS).
func padVerdict(err error, late bool, limit time.Duration) string {
	switch {
	case err == nil:
		return ""
	case late:
		return fmt.Sprintf("did not end within %v (%v)", limit, err)
	default:
		return err.Error()
	}
}

func TestPadVerdictKeepsAPass(t *testing.T) {
	failed := exec.Command("/bin/sh", "-c", "exit 1").Run()
	for _, c := range []struct {
		err  error
		late bool
		want string
	}{
		{nil, false, ""},
		{nil, true, ""}, // passed, and the limit came after
		{failed, false, "exit status 1"},
		{failed, true, "did not end within 1s (exit status 1)"},
	} {
		if got := padVerdict(c.err, c.late, time.Second); got != c.want {
			t.Errorf("padVerdict(%v, %v) = %q, want %q", c.err, c.late, got, c.want)
		}
	}
}

// Review #155 r1: the padded run's limit is its own, under go test's; #174
// r1: the run and the wait for its output (padRun: twice the limit) leave
// go test's last share for the words and the test's end.
func TestPadLimit(t *testing.T) {
	if padShares < 3 {
		t.Fatalf("padShares %d: the run and the wait for its output take two shares, and the test's end needs one more", padShares)
	}
	now := time.Now()
	for _, c := range []struct {
		name     string
		deadline time.Time
		ok       bool
		lo, hi   time.Duration
	}{
		{"no -timeout", time.Time{}, false, bound, bound},
		{"go test ends in 9s", now.Add(9 * time.Second), true, 2 * time.Second, 3 * time.Second},
		{"go test ends long after", now.Add(10 * bound), true, bound, bound},
		{"go test is past its end", now.Add(-time.Second), true, -time.Hour, 0},
	} {
		if got := padLimit(c.deadline, c.ok); got < c.lo || got > c.hi {
			t.Errorf("%s: padLimit = %v, want %v to %v", c.name, got, c.lo, c.hi)
		}
	}
}

// Review #155 r1: a padded run that does not end is ended at its limit,
// and said to be so.
func TestPadRunEndsAtItsLimit(t *testing.T) {
	const limit = 300 * time.Millisecond
	type result struct {
		verdict string
		took    time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		_, v := padRun(limit, coverEnv(), nil, "fixture", "hang")
		done <- result{v, time.Since(start)}
	}()
	select {
	case r := <-done:
		if want := fmt.Sprintf("did not end within %v (signal: killed)", limit); r.verdict != want {
			t.Errorf("a run that hangs: %q after %v, want %q", r.verdict, r.took, want)
		}
	case <-time.After(bound):
		t.Fatalf("a run that hangs, with a limit of %v: not ended after %v", limit, bound)
	}
}

// Review #174 r1: a process below the padded run, in a session of its own,
// holds the run's output after the run's KILL. padRun says so after its
// wait for the output (the limit again), not at the end of go test.
//
// The run and that process say their stdio on descriptor 9, a pipe of the
// test's: the process's stderr is the run's output, which the run's stdout
// and stderr both are (review #174 r2). Each ends by itself within bound
// (sleep, waitfor), even if this test process is gone. And before the
// temporary directory goes, on a failure too, the process's file is made
// and the pipe is read to its end: everything that held it has ended
// (review #174 r2).
func TestPadRunEndsWhenItsOutputIsHeld(t *testing.T) {
	const limit = 300 * time.Millisecond
	file := filepath.Join(t.TempDir(), "go")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	files := make([]*os.File, reportFD-2)
	files[reportFD-3] = w
	var once sync.Once
	var said string
	ended := func() string {
		once.Do(func() {
			w.Close()
			defer r.Close()
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Error(err)
			}
			r.SetReadDeadline(time.Now().Add(bound))
			b, err := io.ReadAll(r)
			if said = string(b); err != nil {
				t.Errorf("what the run started holds descriptor 9 %v after its file (%v); it said %q", bound, err, b)
			}
		})
		return said
	}
	t.Cleanup(func() { ended() })
	done := make(chan string, 1)
	go func() {
		_, v := padRun(limit, coverEnv(), files, "fixture", "stdio", "spawn", "session-stderr", "{", "stdio", "waitfor", file, bound.String(), "}", "sleep", bound.String())
		done <- v
	}()
	select {
	case v := <-done:
		if want := fmt.Sprintf("did not end within %v (signal: killed)", limit); v != want {
			t.Errorf("a run whose output is held: %q, want %q", v, want)
		}
	case <-time.After(bound):
		t.Fatalf("a run whose output is held, with a limit of %v: no verdict after %v", limit, bound)
	}
	// stdio 0 1 2 of the run, then of what it started, each dev:ino.
	var run, held []string
	for _, l := range strings.Split(ended(), "\n") {
		switch f := strings.Fields(l); {
		case len(f) != 4 || f[0] != "stdio":
		case run == nil:
			run = f[1:]
		default:
			held = f[1:]
		}
	}
	if run == nil || held == nil || run[1] != run[2] || held[2] != run[2] {
		t.Errorf("stdio of the run %q, of what it started %q: want the latter's stderr to be the run's output, its stdout and stderr", run, held)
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
