//go:build linux

// The test binary plays fvrun and every fixture (rationale 11절 U1): run
// with "fvrun" first it is fvrun, with the knobs below from FVRUN_TEST_*;
// run with "fixture" first it does the steps after it.
//
// Every fixture, and everything it starts, holds descriptor 9: the write end
// of a pipe the test reads ("the report"). Fixtures write lines there ("pid
// N", "sig terminated", ...). When fvrun has exited, the report is at its
// end exactly when no process CMD started runs any more: that is how a test
// sees "nothing left", with no pid, no name and no wait on a time. Fixtures
// are known by what they report, never by name.
package main

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const reportFD = 9

// The upper bound of every wait in these tests; reaching it is a failure.
const bound = 20 * time.Second

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "fvrun":
			playFvrun(os.Args[2:])
		case "fixture":
			fixture(os.Args[2:])
			os.Exit(0)
		case "emptyproc":
			// In a user and mount namespace of its own: an empty /proc, then fvrun.
			// exe was read from /proc before.
			if err := syscall.Mount("none", "/proc", "tmpfs", 0, ""); err != nil {
				fmt.Fprintln(os.Stderr, "emptyproc:", err)
				os.Exit(99)
			}
			syscall.Exec(exe, append([]string{exe, "fvrun"}, os.Args[2:]...), os.Environ())
			os.Exit(98)
		}
	}
	os.Exit(m.Run())
}

// playFvrun sets the test knobs, then is fvrun:
//
//	FVRUN_TEST_GRACE=TERM,KILL     termGrace and killGrace
//	FVRUN_TEST_NO_GROUP=1          groupFlag 0, as on a kernel before 6.9
//	FVRUN_TEST_FAIL_TABLE=N        the first N reads of the table fail (-1: all)
//	FVRUN_TEST_MISS_TABLE=1        every read of the table finds nothing, as one taken just before a fork would
//	FVRUN_TEST_STRANGER=PID        every read of the table also lists PID as a child of fvrun, as a number that changed hands would be
//	FVRUN_TEST_CHURN=1             threads of fvrun end all the time
func playFvrun(args []string) {
	if g := os.Getenv("FVRUN_TEST_GRACE"); g != "" {
		t, k, _ := strings.Cut(g, ",")
		termGrace, _ = time.ParseDuration(t)
		killGrace, _ = time.ParseDuration(k)
	}
	if os.Getenv("FVRUN_TEST_NO_GROUP") == "1" {
		groupFlag = 0
	}
	if n, err := strconv.Atoi(os.Getenv("FVRUN_TEST_FAIL_TABLE")); err == nil {
		reads := 0
		readTable = func(root int) ([]proc, error) {
			if reads++; n < 0 || reads <= n {
				return nil, fmt.Errorf("read %d failed (test)", reads)
			}
			return descendants(root)
		}
	}
	if os.Getenv("FVRUN_TEST_MISS_TABLE") == "1" {
		readTable = func(int) ([]proc, error) { return nil, nil }
	}
	if s, err := strconv.Atoi(os.Getenv("FVRUN_TEST_STRANGER")); err == nil {
		read := readTable
		readTable = func(root int) ([]proc, error) {
			ds, err := read(root)
			return append(ds, proc{s, root, s}), err
		}
	}
	if os.Getenv("FVRUN_TEST_CHURN") == "1" {
		// A goroutine that locks its thread and returns ends that thread.
		for i := 0; i < 2*runtime.GOMAXPROCS(0); i++ {
			go func() {
				for {
					gone := make(chan struct{})
					go func() { runtime.LockOSThread(); close(gone) }()
					<-gone
				}
			}()
		}
		// The main goroutine blocks a few times before it starts CMD: were it
		// not locked to the main thread, it would come back on another one,
		// one that the churn ends.
		for i := 0; i < 20; i++ {
			time.Sleep(time.Millisecond)
		}
	}
	os.Args = append([]string{"fvrun"}, args...)
	main()
}

// fixture does its steps in order:
//
//	pid                 report "pid N"
//	me LABEL            report "LABEL N" (N its pid)
//	fd3                 report "fd3 " and what descriptor 3 is
//	stdio               report "stdio" and device:inode of descriptors 0, 1, 2
//	needbin DIR         report "nobin" if DIR/bin is not there
//	catch               from now on report "sig NAME" for each INT, TERM, HUP, QUIT, and go on
//	termexit            on TERM: report "sig terminated" and exit 0
//	ignterm             ignore TERM
//	out TEXT, err TEXT  a line to stdout or stderr
//	spawn MODE { ... }  start a fixture with the steps in braces: MODE same, group (its own), session (its own), session-stderr (and our stderr)
//	many N              start N `sh` that ignore TERM and sleep 60s, every second one in a group of its own
//	stopkid             start a `sleep 60` and stop it
//	sleep D             sleep for the duration D
//	hang                sleep 2 minutes
//	mainexit            only the main thread exits; another lives 2 minutes, then exits 0
//	exit N              exit with N
//	forkchain STOP N    fork and exit at once, the child the same, N generations (then report "done") or until the file STOP exists
func fixture(steps []string) {
	rep := os.NewFile(reportFD, "report")
	report := func(format string, a ...any) { fmt.Fprintf(rep, format+"\n", a...) }
	arg := func() string {
		a := steps[0]
		steps = steps[1:]
		return a
	}
	// A fixture started by spawn has descriptor 10 from its parent, which
	// waits until it is closed: here, before the first step that blocks or
	// starts something else.
	fd3 = os.NewFile(3, "fd3")
	spawned := os.Getenv("FVRUN_FIXTURE_READY") == "1"
	release := func() {
		if spawned {
			syscall.Close(10)
			spawned = false
		}
	}
	defer release()
	ignoreTERM := false
	for len(steps) > 0 {
		op := arg()
		switch op {
		case "many", "stopkid", "sleep", "hang", "mainexit", "exit", "forkchain":
			release()
		}
		switch op {
		case "pid":
			report("pid %d", os.Getpid())
		case "me":
			report("%s %d", arg(), os.Getpid())
		case "fd3":
			l, err := os.Readlink("/proc/self/fd/3")
			if err != nil {
				l = "none"
			}
			report("fd3 %s", l)
		case "stdio":
			var ids []string
			for fd := 0; fd < 3; fd++ {
				var st syscall.Stat_t
				syscall.Fstat(fd, &st)
				ids = append(ids, fmt.Sprintf("%d:%d", st.Dev, st.Ino))
			}
			report("stdio %s", strings.Join(ids, " "))
		case "needbin":
			if _, err := os.Stat(arg() + "/bin"); err != nil {
				report("nobin")
			}
		case "catch":
			c := make(chan os.Signal, 16)
			signal.Notify(c, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
			go func() {
				for s := range c {
					report("sig %v", s)
				}
			}()
		case "termexit":
			c := make(chan os.Signal, 1)
			signal.Notify(c, syscall.SIGTERM)
			go func() {
				report("sig %v", <-c)
				os.Exit(0)
			}()
		case "ignterm":
			signal.Ignore(syscall.SIGTERM)
			ignoreTERM = true
		case "forkchain":
			stop, _ := syscall.BytePtrFromString(arg())
			n, _ := strconv.Atoi(arg())
			forkChain(stop, n, ignoreTERM)
		case "out":
			fmt.Println(arg())
		case "err":
			fmt.Fprintln(os.Stderr, arg())
		case "spawn":
			mode := arg()
			if arg() != "{" {
				panic("spawn: no {")
			}
			var body []string
			for depth := 1; ; {
				s := arg()
				depth += map[string]int{"{": 1, "}": -1}[s]
				if depth == 0 {
					break
				}
				body = append(body, s)
			}
			c := exec.Command(exe, append([]string{"fixture"}, body...)...)
			switch mode {
			case "group":
				c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			case "session":
				c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			case "session-stderr":
				c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				c.Stderr = os.Stderr
			}
			// The child gets 3 (the run's lock, when there is one) and 9 as
			// they are, and 10, whose end says the child runs.
			r, w, err := os.Pipe()
			if err != nil {
				panic(err)
			}
			c.ExtraFiles = make([]*os.File, 8)
			if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, 3, syscall.F_GETFD, 0); e == 0 {
				c.ExtraFiles[0] = fd3
			}
			c.ExtraFiles[reportFD-3], c.ExtraFiles[7] = rep, w
			c.Env = append(os.Environ(), "FVRUN_FIXTURE_READY=1")
			err = c.Start()
			w.Close()
			if err != nil {
				report("spawn: %v", err)
			}
			io.ReadAll(r)
			r.Close()
		case "many":
			n, _ := strconv.Atoi(arg())
			for i := 0; i < n; i++ {
				c := exec.Command("/bin/sh", "-c", "trap '' TERM; exec sleep 60")
				c.SysProcAttr = &syscall.SysProcAttr{Setpgid: i%2 == 1}
				if err := c.Start(); err != nil {
					report("many: %v", err)
				}
			}
		case "stopkid":
			c := exec.Command("sleep", "60")
			if err := c.Start(); err != nil {
				report("stopkid: %v", err)
			} else {
				c.Process.Signal(syscall.SIGSTOP)
			}
		case "sleep":
			d, _ := time.ParseDuration(arg())
			time.Sleep(d)
		case "hang":
			time.Sleep(2 * time.Minute)
		case "mainexit":
			// TestMain runs on the main thread (init locks it there).
			go func() {
				time.Sleep(2 * time.Minute)
				os.Exit(0)
			}()
			syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
		case "exit":
			n, _ := strconv.Atoi(arg())
			os.Exit(n)
		default:
			panic("fixture: no step " + op)
		}
	}
}

// forkChain: this process forks and exits at once, its child the same, n
// generations, or until the file stop exists; the last reports "done". Each
// generation lives for a fork. In raw system calls only: a forked copy of a
// Go process has one thread and must run no Go code that allocates or
// takes a signal, so every signal goes back to the default first (TERM to
// ignored, if it was).
//
//go:nosplit
//go:norace
func forkChain(stop *byte, n int, ignoreTERM bool) {
	var act [4]uintptr // struct sigaction: the handler first, SIG_DFL is 0
	for sig := uintptr(1); sig <= 64; sig++ {
		act[0] = 0
		if ignoreTERM && sig == uintptr(syscall.SIGTERM) {
			act[0] = 1 // SIG_IGN
		}
		syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, sig, uintptr(unsafe.Pointer(&act)), 0, 8, 0, 0)
	}
	fdcwd := -100
	done := [5]byte{'d', 'o', 'n', 'e', '\n'}
	for i := 0; i < n; i++ {
		if _, _, e := syscall.RawSyscall6(syscall.SYS_FACCESSAT, uintptr(fdcwd), uintptr(unsafe.Pointer(stop)), 0, 0, 0, 0); e == 0 {
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
		}
		if pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0); e != 0 || pid != 0 {
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
		}
	}
	syscall.RawSyscall(syscall.SYS_WRITE, reportFD, uintptr(unsafe.Pointer(&done)), uintptr(len(done)))
	syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
}

// fd3 is descriptor 3 as a fixture got it: a package variable, so that the
// collector never closes it.
var fd3 *os.File

// fv is one fvrun, started by a test.
type fv struct {
	t       *testing.T
	cmd     *exec.Cmd
	rep     int      // the report's read end, non-blocking
	buf     []byte   // read, not yet a whole line
	lines   []string // read, not yet taken by next
	all     []string // every line read
	out     *os.File // fvrun's stdout and stderr, files: a leftover holding them must not hold the test up
	errf    *os.File
	began   time.Time
	exited  bool
	code    int            // fvrun's exit code; -1 if a signal ended it
	sig     syscall.Signal // that signal
	elapsed time.Duration
}

// exe is the test binary ("" under an empty /proc, where only fvrun runs).
var exe, _ = os.Executable()

// fixtureArgv is the command line of a fixture with these steps.
func fixtureArgv(steps ...string) []string { return append([]string{exe, "fixture"}, steps...) }

// fvrunArgs: fvrun's own arguments, then -- and CMD.
func fvrunArgs(opts []string, cmd ...string) []string {
	return append(append(append([]string(nil), opts...), "--"), cmd...)
}

type setup struct {
	env    []string // FVRUN_TEST_* and others for fvrun
	stdin  *os.File
	stdout *os.File // nil: a file of the test's
	stderr *os.File
	sys    *syscall.SysProcAttr
	role   string // "" is fvrun
}

func startFv(t *testing.T, s setup, args []string) *fv {
	t.Helper()
	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	if err := syscall.SetNonblock(p[0], true); err != nil {
		t.Fatal(err)
	}
	w := os.NewFile(uintptr(p[1]), "report")
	f := &fv{t: t, rep: p[0]}
	t.Cleanup(func() { f.cleanup() })
	f.out, f.errf = s.stdout, s.stderr
	if f.out == nil {
		f.out = tempFile(t)
	}
	if f.errf == nil {
		f.errf = tempFile(t)
	}
	role := s.role
	if role == "" {
		role = "fvrun"
	}
	f.cmd = exec.Command(exe, append([]string{role}, args...)...)
	f.cmd.Env = append(os.Environ(), s.env...)
	f.cmd.Stdin, f.cmd.Stdout, f.cmd.Stderr = s.stdin, f.out, f.errf
	f.cmd.ExtraFiles = make([]*os.File, reportFD-2)
	f.cmd.ExtraFiles[reportFD-3] = w
	// fvrun leads a group of its own: whatever goes wrong in it, a signal
	// to its group does not reach go test.
	f.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if s.sys != nil {
		f.cmd.SysProcAttr = s.sys
	}
	f.began = time.Now()
	err := f.cmd.Start()
	w.Close()
	if err != nil {
		f.exited = true
		syscall.Close(f.rep)
		f.rep = -1
		t.Fatal(err)
	}
	return f
}

func tempFile(t *testing.T) *os.File {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// runFv starts fvrun with args, waits for it, and returns it.
func runFv(t *testing.T, s setup, args []string) *fv {
	t.Helper()
	f := startFv(t, s, args)
	f.wait()
	return f
}

// wait waits for fvrun to exit (bound is the failure).
func (f *fv) wait() {
	f.t.Helper()
	done := make(chan error, 1)
	go func() { done <- f.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(bound):
		f.cmd.Process.Kill()
		<-done
		f.t.Fatalf("fvrun did not exit in %v", bound)
	}
	f.exited = true
	f.elapsed = time.Since(f.began)
	ws := f.cmd.ProcessState.Sys().(syscall.WaitStatus)
	f.code = ws.ExitStatus()
	if ws.Signaled() {
		f.code, f.sig = -1, ws.Signal()
	}
}

// read takes what the report has now. It returns true when the report is
// at its end: no process holds its write end any more.
func (f *fv) read() (atEnd bool) {
	b := make([]byte, 4096)
	for {
		n, err := syscall.Read(f.rep, b)
		switch {
		case err == syscall.EINTR:
			continue
		case err == syscall.EAGAIN:
			return false
		case err != nil:
			f.t.Fatalf("report: %v", err)
		case n == 0:
			return true
		}
		f.buf = append(f.buf, b[:n]...)
		for {
			i := bytes.IndexByte(f.buf, '\n')
			if i < 0 {
				break
			}
			f.lines = append(f.lines, string(f.buf[:i]))
			f.all = append(f.all, string(f.buf[:i]))
			f.buf = f.buf[i+1:]
		}
	}
}

// next waits for the report's next line with this prefix (bound is the
// failure) and returns the rest of it.
func (f *fv) next(prefix string) string {
	f.t.Helper()
	until := time.Now().Add(bound)
	for seen := 0; ; {
		for ; seen < len(f.lines); seen++ {
			if rest, ok := strings.CutPrefix(f.lines[seen], prefix); ok {
				f.lines = slices.Delete(f.lines, seen, seen+1)
				return rest
			}
		}
		atEnd := f.read()
		switch {
		case seen < len(f.lines):
			continue
		case atEnd:
			f.t.Fatalf("the report ended without %q (lines %q; fvrun: %s)", prefix, f.lines, f.stderr())
		case !readable(f.rep, time.Until(until)):
			f.t.Fatalf("no %q in the report in %v (lines %q)", prefix, bound, f.lines)
		}
	}
}

// pid waits for the next "pid N" and returns N.
func (f *fv) pid() int {
	f.t.Helper()
	n, err := strconv.Atoi(f.next("pid "))
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// nothingLeft: fvrun has exited and nothing CMD started still runs. A
// process another test forks holds every descriptor of the test binary
// until it execs, so the end of the report may come a moment later; a
// fixture that is left runs for minutes.
func (f *fv) nothingLeft() {
	f.t.Helper()
	if !f.endsWithin(5 * time.Second) {
		f.t.Errorf("something CMD started still runs after fvrun exited %d (report %q; fvrun: %s)", f.code, f.lines, f.stderr())
	}
}

// endsWithin: the report ends within d (the processes holding it end).
func (f *fv) endsWithin(d time.Duration) bool {
	until := time.Now().Add(d)
	for !f.read() {
		if !readable(f.rep, time.Until(until)) {
			return false
		}
	}
	return true
}

// lineCount: the report's lines that are exactly s.
func (f *fv) lineCount(s string) int {
	n := 0
	for _, l := range f.lines {
		if l == s {
			n++
		}
	}
	return n
}

func (f *fv) stderr() string { return fileText(f.t, f.errf) }
func (f *fv) stdout() string { return fileText(f.t, f.out) }

func fileText(t *testing.T, f *os.File) string {
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// cleanup ends what a failed test left, by the pids reported, and fvrun.
func (f *fv) cleanup() {
	if !f.exited {
		f.cmd.Process.Kill()
		f.cmd.Wait()
	}
	if f.rep < 0 {
		return
	}
	f.read()
	for _, l := range f.all {
		if p, err := strconv.Atoi(l[strings.LastIndexByte(l, ' ')+1:]); err == nil {
			signalPid(p, syscall.SIGKILL)
		}
	}
	syscall.Close(f.rep)
}

func (f *fv) wantCode(code int) {
	f.t.Helper()
	if f.code != code {
		f.t.Errorf("fvrun exit %d (signal %v), want %d; stderr: %s", f.code, f.sig, code, f.stderr())
	}
}

// readable: fd can be read within d (POLLIN; for a pidfd: the process ended).
func readable(fd int, d time.Duration) bool {
	if d < 0 {
		d = 0
	}
	type pollFd struct {
		fd             int32
		events, revent int16
	}
	pfd := pollFd{fd: int32(fd), events: 1 /* POLLIN */}
	ts := syscall.NsecToTimespec(int64(d))
	for {
		n, _, e := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&pfd)), 1, uintptr(unsafe.Pointer(&ts)), 0, 0, 0)
		if e == syscall.EINTR {
			continue
		}
		return e == 0 && n == 1
	}
}

// gone: pid has ended. Opened by number: only for pids a fixture reported
// that are still in the test's sight.
func gone(t *testing.T, pid int) bool {
	fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if e == syscall.ESRCH {
		return true
	}
	if e != 0 {
		t.Fatalf("pidfd_open %d: %v", pid, e)
	}
	defer syscall.Close(int(fd))
	return readable(int(fd), 0)
}

// waitGone waits for pid to end (bound is the failure).
func waitGone(t *testing.T, pid int) {
	t.Helper()
	fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if e == syscall.ESRCH {
		return
	}
	if e != 0 {
		t.Fatalf("pidfd_open %d: %v", pid, e)
	}
	defer syscall.Close(int(fd))
	if !readable(int(fd), bound) {
		t.Fatalf("%d still runs after %v", pid, bound)
	}
}

func signalPid(pid int, sig syscall.Signal) {
	fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if e == 0 {
		syscall.RawSyscall6(sysPidfdSendSignal, fd, uintptr(sig), 0, 0, 0, 0)
		syscall.Close(int(fd))
	}
}

// opened: process pid has path open (it is waiting for that lock).
func opened(pid int, path string) bool {
	ents, _ := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	for _, e := range ents {
		if l, _ := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, e.Name())); l == path {
			return true
		}
	}
	return false
}

func waitOpened(t *testing.T, pid int, path string) {
	t.Helper()
	for until := time.Now().Add(bound); !opened(pid, path); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("fvrun did not open %s in %v", path, bound)
		}
	}
}

// runDir: a run's directory as fv up leaves it: bin/ and tmp/.
func runDir(t *testing.T) string {
	d, err := filepath.EvalSymlinks(t.TempDir()) // as /proc names its open files
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"bin", "tmp"} {
		if err := os.Mkdir(filepath.Join(d, s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// lockAlone takes DIR's NAME exclusively, as fv down does, and returns the
// file holding it (close it to let go).
func lockAlone(t *testing.T, dir, name string, block bool) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	how := syscall.LOCK_EX
	if !block {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// parallelRuns runs n cases, eight at a time.
func parallelRuns(t *testing.T, n int, one func(t *testing.T, k int)) {
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for k := 0; k < n; k++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			t.Run(strconv.Itoa(k), func(t *testing.T) { one(t, k) })
		}()
	}
	wg.Wait()
}

// --- 8절 first table (proof/scen.sh), rows 13-15 (the real factory) are U2's and P1's ---

func TestPassesStreamsAndCode(t *testing.T) { // row 1
	f := runFv(t, setup{}, fvrunArgs(nil, "/bin/sh", "-c", "echo out; echo err >&2; exit 7"))
	f.wantCode(7)
	if f.stdout() != "out\n" || f.stderr() != "err\n" {
		t.Errorf("stdout %q, stderr %q", f.stdout(), f.stderr())
	}
	f.nothingLeft()
}

func TestLimit(t *testing.T) { // rows 2, 3, 7, 8
	cases := []struct {
		name  string
		env   []string
		steps []string
		stop  bool // the test stops CMD (SIGSTOP) once it runs
	}{
		{"CMD", nil, []string{"pid", "hang"}, false},
		{"and one in a group of its own", nil, []string{"spawn", "group", "{", "pid", "hang", "}", "pid", "hang"}, false},
		{"CMD ignores TERM", []string{"FVRUN_TEST_GRACE=200ms,5s"}, []string{"ignterm", "pid", "hang"}, false},
		{"CMD is stopped", nil, []string{"pid", "hang"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := startFv(t, setup{env: c.env}, fvrunArgs([]string{"-max", "0.5"}, fixtureArgv(c.steps...)...))
			p := f.pid()
			if c.stop {
				signalPid(p, syscall.SIGSTOP)
			}
			f.wait()
			f.wantCode(exitLimit)
			f.nothingLeft()
		})
	}
}

// TERM goes with CONT: a stopped CMD that ends itself on TERM does so at the
// limit, long before KILL.
func TestStoppedCMDGetsTERM(t *testing.T) {
	f := startFv(t, setup{env: []string{"FVRUN_TEST_GRACE=1m,5s"}}, fvrunArgs([]string{"-max", "0.3"}, fixtureArgv("termexit", "pid", "hang")...))
	signalPid(f.pid(), syscall.SIGSTOP)
	f.wait()
	f.wantCode(exitLimit)
	if f.next("sig ") != "terminated" {
		t.Error("CMD did not handle TERM")
	}
	f.nothingLeft()
}

func TestCMDEndsItselfAndLeavesOne(t *testing.T) { // rows 4, 4b, 16, 20
	cases := []struct {
		name  string
		env   []string
		steps []string
	}{
		{"in a group of its own", nil, []string{"spawn", "group", "{", "pid", "hang", "}", "exit", "0"}},
		{"that ignores TERM", []string{"FVRUN_TEST_GRACE=200ms,5s"}, []string{"spawn", "group", "{", "ignterm", "pid", "hang", "}", "exit", "0"}},
		{"in a session of its own", nil, []string{"spawn", "session", "{", "pid", "hang", "}", "exit", "0"}},
		{"in a session of its own, holding stderr", nil, []string{"spawn", "session-stderr", "{", "pid", "hang", "}", "exit", "0"}},
		{"and exits 3", nil, []string{"spawn", "same", "{", "pid", "hang", "}", "exit", "3"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := startFv(t, setup{env: c.env}, fvrunArgs(nil, fixtureArgv(c.steps...)...))
			f.pid()
			f.wait()
			if c.steps[len(c.steps)-1] == "3" {
				f.wantCode(3)
			} else {
				f.wantCode(0)
			}
			f.nothingLeft()
		})
	}
}

func TestSignalToFvrun(t *testing.T) { // rows 5, 27
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			f := startFv(t, setup{}, fvrunArgs(nil, fixtureArgv("spawn", "group", "{", "pid", "hang", "}", "pid", "hang")...))
			f.pid()
			f.pid()
			f.cmd.Process.Signal(sig)
			f.wait()
			f.wantCode(exitStopped)
			f.nothingLeft()
		})
	}
}

// A Ctrl-C reaches fvrun's group, not CMD (its own session), and CMD gets
// one TERM, however long the grace.
func TestCtrlCReachesFvrunAndCMDGetsOneTERM(t *testing.T) {
	f := startFv(t, setup{env: []string{"FVRUN_TEST_GRACE=500ms,5s"}}, fvrunArgs(nil, fixtureArgv("catch", "pid", "hang")...))
	f.pid()
	if err := syscall.Kill(-f.cmd.Process.Pid, syscall.SIGINT); err != nil { // fvrun's group, as a terminal does
		t.Fatal(err)
	}
	f.wait()
	f.wantCode(exitStopped)
	f.nothingLeft()
	var sigs []string
	for _, l := range f.lines {
		if s, ok := strings.CutPrefix(l, "sig "); ok {
			sigs = append(sigs, s)
		}
	}
	if !slices.Equal(sigs, []string{"terminated"}) {
		t.Errorf("CMD got %q, want one TERM", sigs)
	}
}

func TestKillToFvrun(t *testing.T) { // rows 6, 6b, 11
	t.Run("CMD dies and the lock is free", func(t *testing.T) {
		dir := runDir(t)
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "hang")...))
		p := f.pid()
		f.cmd.Process.Kill()
		f.wait()
		if !f.endsWithin(bound) {
			t.Fatalf("CMD %d still runs %v after fvrun was killed", p, bound)
		}
		if l, err := lockAlone(t, dir, ".fg.lock", false); err != nil {
			t.Errorf("down cannot take the lock after fvrun and CMD died: %v", err)
		} else {
			l.Close()
		}
	})
	// The case fvrun cannot cover (rationale 6절 1): CMD dies, its child in a
	// group of its own lives, and holds the lock, so down fails and says so.
	t.Run("a child of CMD's in a group of its own keeps the lock", func(t *testing.T) {
		dir := runDir(t)
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("spawn", "group", "{", "me", "child", "hang", "}", "me", "cmd", "hang")...))
		child, _ := strconv.Atoi(f.next("child "))
		cmd, _ := strconv.Atoi(f.next("cmd "))
		f.cmd.Process.Kill()
		f.wait()
		waitGone(t, cmd)
		if gone(t, child) {
			t.Fatal("the child ended: the case is not what this test is about")
		}
		if l, err := lockAlone(t, dir, ".fg.lock", false); err == nil {
			l.Close()
			t.Error("down took the lock while CMD's child holds it")
		}
		signalPid(child, syscall.SIGKILL)
		if !f.endsWithin(bound) {
			t.Fatal("the child did not end")
		}
		if l, err := lockAlone(t, dir, ".fg.lock", false); err != nil {
			t.Errorf("the lock is not free once the child ended: %v", err)
		} else {
			l.Close()
		}
	})
}

// CMD gets the run's lock as descriptor 3.
func TestCMDHoldsTheLock(t *testing.T) { // row 10
	dir := runDir(t)
	f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-max", "0.5"}, fixtureArgv("fd3", "pid", "hang")...))
	if got, want := f.next("fd3 "), filepath.Join(dir, ".fg.lock"); got != want {
		t.Errorf("CMD's descriptor 3 is %q, want %q", got, want)
	}
	f.pid()
	if l, err := lockAlone(t, dir, ".fg.lock", false); err == nil {
		l.Close()
		t.Error("down took the lock while CMD runs")
	}
	f.wait()
	f.wantCode(exitLimit)
	if l, err := lockAlone(t, dir, ".fg.lock", false); err != nil {
		t.Errorf("down cannot take the lock after CMD ended: %v", err)
	} else {
		l.Close()
	}
}

// CMD lives as long as fvrun does, while fvrun's other threads come and go:
// the kernel's parent-death signal is tied to the thread that started CMD,
// so that is fvrun's main thread (whose children the kernel lists).
func TestCMDOutlivesFvrunsThreads(t *testing.T) { // row 12, rationale 6절 5
	f := startFv(t, setup{env: []string{"FVRUN_TEST_CHURN=1"}}, fvrunArgs([]string{"-max", "1.5"}, fixtureArgv("pid", "hang")...))
	p := f.pid()
	fvrunPid := f.cmd.Process.Pid
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", fvrunPid, fvrunPid)); err != nil {
		t.Logf("which thread started CMD is not checked: %v", err)
	} else if !slices.Contains(strings.Fields(string(b)), strconv.Itoa(p)) {
		t.Errorf("CMD %d is not a child of fvrun's main thread (its children: %q)", p, b)
	}
	f.wait()
	f.wantCode(exitLimit)
	f.nothingLeft()
}

func TestLockOrder(t *testing.T) { // rows 9, 9b, 10; second table H1, H4, H6
	t.Run("down first", func(t *testing.T) {
		dir := runDir(t)
		down, _ := lockAlone(t, dir, ".fg.lock", true)
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "hang")...))
		waitOpened(t, f.cmd.Process.Pid, filepath.Join(dir, ".fg.lock"))
		os.RemoveAll(filepath.Join(dir, "bin"))
		down.Close()
		f.wait()
		f.wantCode(exitNotRun)
		f.nothingLeft()
		if len(f.lines) != 0 {
			t.Errorf("CMD ran: %q", f.lines)
		}
	})
	t.Run("bin is gone", func(t *testing.T) {
		dir := runDir(t)
		os.RemoveAll(filepath.Join(dir, "bin"))
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "x"}, fixtureArgv("pid", "hang")...))
		f.wantCode(exitNotRun)
		f.nothingLeft()
		if len(f.lines) != 0 {
			t.Errorf("CMD ran: %q", f.lines)
		}
		if _, err := os.Stat(filepath.Join(dir, "evidence")); err == nil {
			t.Error("evidence/ was made for a CMD that did not run")
		}
	})
	t.Run("the lock is held past the limit", func(t *testing.T) {
		dir := runDir(t)
		down, _ := lockAlone(t, dir, ".fg.lock", true)
		defer down.Close()
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-max", "0.3", "-note", "x"}, fixtureArgv("pid", "hang")...))
		f.wantCode(exitNotRun)
		if len(f.lines) != 0 {
			t.Errorf("CMD ran: %q", f.lines)
		}
		if _, err := os.Stat(filepath.Join(dir, "evidence")); err == nil {
			t.Error("evidence/ was made for a CMD that did not run")
		}
	})
	t.Run("the run's directory is not there", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "none")
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "x"}, fixtureArgv("pid", "hang")...))
		f.wantCode(exitNotRun)
		if _, err := os.Stat(dir); err == nil {
			t.Error("fvrun made the run's directory")
		}
	})
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		t.Run("a signal while waiting for the lock: "+sig.String(), func(t *testing.T) {
			dir := runDir(t)
			down, _ := lockAlone(t, dir, ".fg.lock", true)
			defer down.Close()
			f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "hang")...))
			waitOpened(t, f.cmd.Process.Pid, filepath.Join(dir, ".fg.lock"))
			f.cmd.Process.Signal(sig)
			f.wait()
			f.wantCode(exitStopped)
			f.nothingLeft()
			if len(f.lines) != 0 {
				t.Errorf("CMD ran: %q", f.lines)
			}
		})
	}
	t.Run("KILL while waiting for the lock", func(t *testing.T) {
		dir := runDir(t)
		down, _ := lockAlone(t, dir, ".fg.lock", true)
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "hang")...))
		waitOpened(t, f.cmd.Process.Pid, filepath.Join(dir, ".fg.lock"))
		f.cmd.Process.Kill()
		f.wait()
		down.Close()
		if l, err := lockAlone(t, dir, ".fg.lock", false); err != nil {
			t.Errorf("the lock is held after fvrun was killed: %v", err)
		} else {
			l.Close()
		}
		f.nothingLeft()
	})
	t.Run("twenty wait while down takes bin away", func(t *testing.T) {
		dir := runDir(t)
		down, _ := lockAlone(t, dir, ".fg.lock", true)
		var fs []*fv
		for i := 0; i < 20; i++ {
			f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "hang")...))
			waitOpened(t, f.cmd.Process.Pid, filepath.Join(dir, ".fg.lock"))
			fs = append(fs, f)
		}
		os.RemoveAll(filepath.Join(dir, "bin"))
		down.Close()
		for _, f := range fs {
			f.wait()
			f.wantCode(exitNotRun)
			f.nothingLeft()
			if len(f.lines) != 0 {
				t.Errorf("CMD ran: %q", f.lines)
			}
		}
	})
}

// down takes the gate, then the lock, as fv down does, while commands keep
// coming, each starting while the one before still holds the lock. down
// gets the lock, and after it took bin away no command starts.
func TestDownIsNotStarved(t *testing.T) { // row 21
	dir := runDir(t)
	ran := make(chan struct{}, 1024)
	stop := make(chan struct{})
	gen := make(chan []string)
	go func() {
		// Up to eight at a time: each next one starts once the one before
		// runs its CMD (or was refused), the oldest is waited for.
		var live []*fv
		var lines []string
		defer func() {
			for _, f := range live {
				f.wait()
				lines = append(lines, f.all...)
			}
			gen <- lines
		}()
		for {
			select {
			case <-stop:
				return
			default:
			}
			f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-max", "20"}, fixtureArgv("needbin", dir, "pid", "sleep", "300ms")...))
			for !f.read() && len(f.lines) == 0 {
				readable(f.rep, bound)
			}
			if len(f.lines) > 0 {
				ran <- struct{}{}
			}
			if live = append(live, f); len(live) == 8 {
				live[0].wait()
				lines = append(lines, live[0].all...)
				live = live[1:]
			}
		}
	}()
	var lines []string
	stopped := false
	finish := func() {
		if !stopped {
			stopped = true
			close(stop)
			lines = <-gen
		}
	}
	defer finish()
	for i := 0; i < 3; i++ {
		select {
		case <-ran:
		case <-time.After(bound):
			t.Fatal("the commands do not run")
		}
	}
	began := time.Now()
	took := make(chan error, 1)
	var gate, lock *os.File
	go func() {
		var err error
		if gate, err = lockAlone(t, dir, ".fg.gate", true); err == nil {
			lock, err = lockAlone(t, dir, ".fg.lock", true)
		}
		took <- err
	}()
	select {
	case err := <-took:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(bound):
		t.Fatalf("down did not get the lock in %v while commands kept coming", bound)
	}
	t.Logf("down got the lock in %v", time.Since(began))
	os.RemoveAll(filepath.Join(dir, "bin"))
	lock.Close()
	gate.Close()
	finish()
	if slices.Contains(lines, "nobin") {
		t.Error("a command started without bin/")
	}
}

// down racing a start: once down holds the lock, no CMD runs, and a CMD
// never starts without bin/.
func TestDownRacingAStart(t *testing.T) { // second table H5
	parallelRuns(t, 60, func(t *testing.T, k int) {
		dir := runDir(t)
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-max", "5"}, fixtureArgv("needbin", dir, "pid", "sleep", "300ms")...))
		time.Sleep(time.Duration(k%10) * time.Millisecond) // a spread of moments, not an order
		gate, _ := lockAlone(t, dir, ".fg.gate", true)
		lock, _ := lockAlone(t, dir, ".fg.lock", true)
		f.read()
		for _, l := range f.lines {
			if p, err := strconv.Atoi(strings.TrimPrefix(l, "pid ")); err == nil && !gone(t, p) {
				t.Errorf("CMD %d runs while down holds the lock", p)
			}
		}
		os.RemoveAll(filepath.Join(dir, "bin"))
		lock.Close()
		gate.Close()
		f.wait()
		f.nothingLeft()
		if f.lineCount("nobin") != 0 {
			t.Error("CMD started without bin/")
		}
		if f.code != 0 && f.code != exitNotRun {
			t.Errorf("fvrun exit %d: %s", f.code, f.stderr())
		}
	})
}

// Whatever read of the table fails, the answer is the same.
func TestTableReadFails(t *testing.T) { // rows 18, 18n
	for _, n := range []string{"1", "2", "3"} {
		t.Run("limit, read "+n, func(t *testing.T) {
			t.Parallel()
			f := startFv(t, setup{env: []string{"FVRUN_TEST_FAIL_TABLE=" + n}}, fvrunArgs([]string{"-max", "0.5"}, fixtureArgv("spawn", "group", "{", "pid", "hang", "}", "pid", "hang")...))
			f.pid()
			f.pid()
			f.wait()
			f.wantCode(exitLimit)
			f.nothingLeft()
		})
	}
	t.Run("ends itself, read 1", func(t *testing.T) {
		t.Parallel()
		f := runFv(t, setup{env: []string{"FVRUN_TEST_FAIL_TABLE=1"}}, fvrunArgs(nil, fixtureArgv("spawn", "group", "{", "pid", "hang", "}", "exit", "0")...))
		f.wantCode(0)
		f.nothingLeft()
	})
	// A table that misses what runs does not make "nothing left": the
	// kernel's answer decides, and fvrun says what it could not end.
	t.Run("a table that misses the child", func(t *testing.T) {
		t.Parallel()
		f := runFv(t, setup{env: []string{"FVRUN_TEST_MISS_TABLE=1", "FVRUN_TEST_GRACE=100ms,100ms"}}, fvrunArgs(nil, fixtureArgv("spawn", "group", "{", "pid", "hang", "}", "exit", "0")...))
		f.wantCode(exitLeft)
	})
	// Not ended and not known is not "nothing left": with no group signal and
	// no table, the child in a group of its own cannot be reached: 123.
	t.Run("every read, no group signal", func(t *testing.T) {
		t.Parallel()
		f := runFv(t, setup{env: []string{"FVRUN_TEST_FAIL_TABLE=-1", "FVRUN_TEST_NO_GROUP=1", "FVRUN_TEST_GRACE=100ms,100ms"}}, fvrunArgs(nil, fixtureArgv("spawn", "group", "{", "pid", "hang", "}", "exit", "0")...))
		f.wantCode(exitLeft)
		if !strings.Contains(f.stderr(), "cannot be read") {
			t.Errorf("stderr %q does not say the table cannot be read", f.stderr())
		}
	})
}

// A process that is not fvrun's is never signaled: not a `sleep` of the
// same name, and not one the table lists below fvrun as a number that
// changed hands would be (the parents are read again first).
func TestOthersAreLeftAlone(t *testing.T) { // row 17
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("listed %v", listed), func(t *testing.T) {
			t.Parallel()
			var stranger int
			c := exec.Command("sleep", "60")
			c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, PidFD: &stranger}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { c.Process.Kill(); c.Wait() }()
			var env []string
			if listed {
				env = []string{"FVRUN_TEST_STRANGER=" + strconv.Itoa(c.Process.Pid)}
			}
			f := runFv(t, setup{env: env}, fvrunArgs([]string{"-max", "0.3"}, "sleep", "60"))
			f.wantCode(exitLimit)
			defer syscall.Close(stranger)
			if readable(stranger, 0) {
				t.Error("fvrun ended a process that is not its own")
			}
		})
	}
}

func TestTranscript(t *testing.T) { // rows 19, 19b
	dir := runDir(t)
	stamp := `- \d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ `
	var want []string
	t.Run("stderr kept", func(t *testing.T) {
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: factory x", "-tail", "stderr"},
			"/bin/sh", "-c", `echo "code: SECRET-CODE"; echo "factory: refused/agent_deleted: the agent is deleted" >&2; exit 1`))
		f.wantCode(1)
		if f.stdout() != "code: SECRET-CODE\n" || f.stderr() != "factory: refused/agent_deleted: the agent is deleted\n" {
			t.Errorf("stdout %q, stderr %q", f.stdout(), f.stderr())
		}
		want = append(want, `cli g: factory x -> exit 1: factory: refused/agent_deleted: the agent is deleted`)
	})
	t.Run("stdout kept", func(t *testing.T) {
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "factory adapter-test -- fakeadapter", "-tail", "stdout"},
			"/bin/sh", "-c", `echo "PASS fakeadapter conforms to adapter protocol 1"; echo`))
		f.wantCode(0)
		want = append(want, `factory adapter-test -- fakeadapter -> exit 0: PASS fakeadapter conforms to adapter protocol 1`)
	})
	t.Run("FV_NOTE=0", func(t *testing.T) {
		f := runFv(t, setup{env: []string{"FV_NOTE=0"}}, fvrunArgs([]string{"-run", dir, "-note", "cli g: quiet"}, "/bin/true"))
		f.wantCode(0)
	})
	t.Run("no output", func(t *testing.T) {
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: silent", "-tail", "stderr"}, "/bin/true"))
		f.wantCode(0)
		want = append(want, `cli g: silent -> exit 0`)
	})
	t.Run("the limit", func(t *testing.T) {
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-max", "0.5", "-note", "cli g: slow", "-tail", "stderr"},
			"/bin/sh", "-c", `echo "still waiting" >&2; exec sleep 30`))
		f.wantCode(exitLimit)
		if f.stderr() != "still waiting\n" {
			t.Errorf("stderr %q", f.stderr())
		}
		want = append(want, `cli g: slow -> exit 124: still waiting`)
	})
	t.Run("a long last line", func(t *testing.T) {
		long := strings.Repeat("x", 1000)
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: long", "-tail", "stderr"}, "/bin/sh", "-c", "echo first >&2; echo "+long+" >&2"))
		f.wantCode(0)
		want = append(want, `cli g: long -> exit 0: `+long[:400])
	})
	t.Run("CMD cannot start", func(t *testing.T) {
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: never ran", "-tail", "stderr"}, "/nonexistent/x"))
		f.wantCode(exitNotRun)
	})
	b, err := os.ReadFile(filepath.Join(dir, "evidence", "transcript.md"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("transcript:\n%s\nwant %d lines", b, len(want))
	}
	for i, l := range lines {
		if !regexp.MustCompile("^" + stamp + regexp.QuoteMeta(want[i]) + "$").MatchString(l) {
			t.Errorf("transcript line %d: %q, want %q", i+1, l, want[i])
		}
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(ents) != 0 {
		t.Errorf("files left in tmp/: %v", ents)
	}
}

func TestNotRun(t *testing.T) { // rows 19b, 26; second table: -max, exit codes
	for _, c := range []struct {
		name string
		args []string
		code int
	}{
		{"not found", fvrunArgs(nil, "/nonexistent/x"), exitNotRun},
		{"a directory", fvrunArgs(nil, os.TempDir()), exitNotRun},
		{"no command", nil, exitUsage},
		{"-note without -run", fvrunArgs([]string{"-note", "x"}, "/bin/true"), exitUsage},
		{"-tail without -note", fvrunArgs([]string{"-run", "/", "-tail", "stderr"}, "/bin/true"), exitUsage},
		{"-tail stdin", fvrunArgs([]string{"-run", "/", "-note", "x", "-tail", "stdin"}, "/bin/true"), exitUsage},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := runFv(t, setup{}, c.args)
			f.wantCode(c.code)
		})
	}
	for _, m := range []string{"9e9", "1e10", "1e300", "inf", "+Inf", "NaN", "9223372037", "0", "-1", "abc", "", "86400.001"} {
		t.Run("-max "+m, func(t *testing.T) {
			f := runFv(t, setup{}, fvrunArgs([]string{"-max", m}, fixtureArgv("pid")...))
			f.wantCode(exitUsage)
			if len(f.lines) != 0 {
				t.Errorf("CMD ran: %q", f.lines)
			}
		})
	}
	f := runFv(t, setup{}, fvrunArgs([]string{"-max", "86400"}, "/bin/true"))
	f.wantCode(0)
}

func TestParse(t *testing.T) {
	began := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	o, err := parse([]string{"-max", "1.5", "--", "a", "-b"}, began)
	if err != nil || !o.deadline.Equal(began.Add(1500*time.Millisecond)) || !slices.Equal(o.argv, []string{"a", "-b"}) {
		t.Errorf("parse: %+v, %v", o, err)
	}
	o, err = parse([]string{"a"}, began)
	if err != nil || !o.deadline.Equal(began.Add(time.Minute)) {
		t.Errorf("the default limit: %+v, %v", o, err)
	}
	if _, err := parse([]string{"-max", fmt.Sprint(math.Inf(1)), "a"}, began); err == nil {
		t.Error("-max inf was taken")
	}
}

// fvrun in fvrun: the outer limit ends the inner fvrun and its CMD; a TERM
// to the outer one, the same.
func TestFvrunInFvrun(t *testing.T) { // the last row
	inner := append([]string{exe, "fvrun", "-max", "30", "--"}, fixtureArgv("spawn", "group", "{", "pid", "hang", "}", "pid", "hang")...)
	t.Run("the outer limit", func(t *testing.T) {
		t.Parallel()
		f := runFv(t, setup{}, fvrunArgs([]string{"-max", "1"}, inner...))
		f.wantCode(exitLimit)
		f.nothingLeft()
	})
	t.Run("TERM to the outer one", func(t *testing.T) {
		t.Parallel()
		f := startFv(t, setup{}, fvrunArgs(nil, inner...))
		f.pid()
		f.pid()
		f.cmd.Process.Signal(syscall.SIGTERM)
		f.wait()
		f.wantCode(exitStopped)
		f.nothingLeft()
	})
}

// --- 8절 second table (proof/adversary) ---

// A child of CMD forks late, after CMD has ended, and exits: the grandchild
// is ended too (it was fvrun's to wait for).
func TestLateFork(t *testing.T) {
	parallelRuns(t, 200, func(t *testing.T, k int) {
		d := fmt.Sprintf("%dms", k%21)
		f := runFv(t, setup{}, fvrunArgs(nil, fixtureArgv("spawn", "same", "{", "sleep", d, "spawn", "same", "{", "pid", "hang", "}", "exit", "0", "}", "exit", "0")...))
		f.wantCode(0)
		f.nothingLeft()
	})
}

// A process whose main thread has exited while another thread lives.
func TestMainThreadExited(t *testing.T) {
	cases := []struct {
		name  string
		max   string
		steps []string
		code  int
	}{
		{"a child, CMD exits 7", "20", []string{"spawn", "same", "{", "pid", "mainexit", "}", "sleep", "200ms", "exit", "7"}, 7},
		{"a child, the limit", "0.5", []string{"spawn", "same", "{", "pid", "mainexit", "}", "hang"}, exitLimit},
		{"CMD itself, the limit", "0.5", []string{"pid", "mainexit"}, exitLimit},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := runFv(t, setup{}, fvrunArgs([]string{"-max", c.max}, fixtureArgv(c.steps...)...))
			f.wantCode(c.code)
			f.nothingLeft()
		})
	}
}

// fvrun's stdout or stderr is a pipe nobody reads any more: CMD dies of its
// own SIGPIPE (it starts with the default), fvrun does not, nothing is left.
func TestClosedOutput(t *testing.T) {
	broken := func(t *testing.T) *os.File {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		t.Cleanup(func() { w.Close() })
		return w
	}
	t.Run("CMD writes", func(t *testing.T) {
		// sh, not a Go fixture: Go takes SIGPIPE back to the default for
		// its standard streams even when it started with it ignored.
		f := runFv(t, setup{stderr: broken(t)}, fvrunArgs(nil, "/bin/sh", "-c", `sleep 60 </dev/null >/dev/null 2>&1 & while echo x >&2; do :; done; exit 3`))
		f.wantCode(128 + int(syscall.SIGPIPE))
		f.nothingLeft()
	})
	t.Run("fvrun writes", func(t *testing.T) {
		f := runFv(t, setup{stderr: broken(t)}, fvrunArgs(nil, "/nonexistent/x"))
		f.wantCode(exitNotRun)
	})
	t.Run("fvrun shows the kept stream", func(t *testing.T) {
		dir := runDir(t)
		f := runFv(t, setup{stdout: broken(t)}, fvrunArgs([]string{"-run", dir, "-note", "x", "-tail", "stdout"}, "/bin/sh", "-c", "echo one; exit 4"))
		f.wantCode(4)
	})
}

// /proc that is not this process's: nothing runs.
func TestProcIsNotOurs(t *testing.T) {
	uid := []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}
	gid := []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}
	for _, c := range []struct {
		name  string
		role  string
		flags uintptr
	}{
		{"empty", "emptyproc", syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS},
		{"another pid namespace's", "", syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID},
	} {
		t.Run(c.name, func(t *testing.T) {
			sys := &syscall.SysProcAttr{Cloneflags: c.flags, UidMappings: uid, GidMappings: gid, Setpgid: true}
			f := startFvOrSkip(t, setup{role: c.role, sys: sys}, fvrunArgs([]string{"-max", "10"}, fixtureArgv("pid", "hang")...))
			f.wait()
			f.wantCode(exitNotRun)
			f.nothingLeft()
			if len(f.lines) != 0 {
				t.Errorf("CMD ran: %q", f.lines)
			}
		})
	}
}

func startFvOrSkip(t *testing.T, s setup, args []string) *fv {
	// The same namespaces around the role, with nothing to run: a kernel or
	// a security module that refuses them fails here, not in the test.
	c := exec.Command(exe, s.role, "-max", "1", "--", "/bin/true")
	if s.role == "" {
		c = exec.Command("/bin/true")
	}
	c.SysProcAttr = s.sys
	if err := c.Run(); err != nil && (c.ProcessState == nil || c.ProcessState.ExitCode() == 99) {
		t.Skipf("namespaces are not allowed here (%v): not checked", err)
	}
	return startFv(t, s, args)
}

// chain: the steps of a fork chain (forkChain) and its STOP file, which the
// test's end makes.
func chain(t *testing.T) (steps []string, stop string) {
	stop = filepath.Join(t.TempDir(), "STOP")
	t.Cleanup(func() { os.WriteFile(stop, nil, 0o600) })
	return []string{"forkchain", stop, "100000"}, stop
}

func groupSignalWorks() bool {
	fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(os.Getpid()), 0, 0)
	if e != 0 {
		return false
	}
	defer syscall.Close(int(fd))
	// This process leads no group, so a kernel that knows the flag says
	// ESRCH, one that does not EINVAL.
	_, _, e = syscall.RawSyscall6(sysPidfdSendSignal, fd, 0, 0, groupFlag, 0, 0)
	return e != syscall.EINVAL
}

// A chain that forks and exits at once, generation after generation, in
// CMD's group, is ended, not left to run out.
func TestForkChain(t *testing.T) {
	if !groupSignalWorks() {
		t.Skip("this kernel cannot signal a group through a handle (Linux 6.9): the fast chain is not checked")
	}
	for _, c := range []struct {
		name string
		max  string
		pre  []string // steps before the chain
		post []string // CMD's own steps after it ("": CMD is the chain's first)
		code int
	}{
		{"CMD ends itself", "20", nil, nil, 0},
		{"ignoring TERM", "20", []string{"ignterm"}, nil, 0},
		{"CMD stays, the limit", "0.5", nil, []string{"hang"}, exitLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for k := 0; k < 7; k++ {
				steps, _ := chain(t)
				steps = append(append([]string(nil), c.pre...), steps...)
				if c.post != nil {
					steps = append(append([]string{"spawn", "same", "{"}, steps...), append([]string{"}"}, c.post...)...)
				}
				f := runFv(t, setup{env: []string{"FVRUN_TEST_GRACE=300ms,5s"}}, fvrunArgs([]string{"-max", c.max}, fixtureArgv(steps...)...))
				f.wantCode(c.code)
				f.nothingLeft()
				if f.lineCount("done") != 0 {
					t.Error("the chain was not ended: it ran out by itself")
				}
			}
		})
	}
}

// As on a kernel before 6.9 (no group signal): the chain may be missed, and
// then fvrun says so (123). Never 0 with the chain alive.
func TestForkChainWithoutGroupSignal(t *testing.T) {
	for k := 0; k < 3; k++ {
		steps, stop := chain(t)
		f := runFv(t, setup{env: []string{"FVRUN_TEST_NO_GROUP=1", "FVRUN_TEST_GRACE=200ms,300ms"}}, fvrunArgs(nil, fixtureArgv(steps...)...))
		switch f.code {
		case exitLeft:
			os.WriteFile(stop, nil, 0o600)
			if !f.endsWithin(bound) {
				t.Error("the chain did not stop")
			}
		case 0:
			f.nothingLeft()
		default:
			t.Errorf("fvrun exit %d: %s", f.code, f.stderr())
		}
		t.Logf("run %d: exit %d", k, f.code)
	}
}

// TERM, INT or HUP to fvrun in its first 30ms: 130 with nothing left, or,
// before fvrun took the signal, the signal's own end with nothing started.
func TestEarlySignal(t *testing.T) {
	sigs := []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP}
	parallelRuns(t, 90, func(t *testing.T, k int) {
		sig := sigs[k%3]
		f := startFv(t, setup{}, fvrunArgs(nil, fixtureArgv("spawn", "group", "{", "pid", "hang", "}", "pid", "hang")...))
		time.Sleep(time.Duration(k%30) * time.Millisecond) // a spread of moments, not an order
		f.cmd.Process.Signal(sig)
		f.wait()
		f.nothingLeft()
		if f.code != exitStopped && !(f.sig == sig && len(f.lines) == 0) {
			t.Errorf("%v at %dms: exit %d (signal %v), report %q", sig, k%30, f.code, f.sig, f.lines)
		}
	})
	// The same, at the moments after CMD has started.
	parallelRuns(t, 30, func(t *testing.T, k int) {
		f := startFv(t, setup{}, fvrunArgs(nil, fixtureArgv("pid", "hang")...))
		f.pid()
		time.Sleep(time.Duration(k) * time.Millisecond)
		f.cmd.Process.Signal(sigs[k%3])
		f.wait()
		f.wantCode(exitStopped)
		f.nothingLeft()
	})
}

// KILL to fvrun in its first 20ms: CMD never outlives it.
func TestEarlyKill(t *testing.T) {
	parallelRuns(t, 60, func(t *testing.T, k int) {
		f := startFv(t, setup{}, fvrunArgs(nil, fixtureArgv("pid", "hang")...))
		time.Sleep(time.Duration(k%20) * time.Millisecond) // a spread of moments, not an order
		f.cmd.Process.Kill()
		f.wait()
		if !f.endsWithin(bound) {
			t.Errorf("CMD still runs %v after fvrun was killed at %dms", bound, k%20)
		}
	})
}

// Signals during the grace: still 130, nothing left.
func TestSignalsDuringTheGrace(t *testing.T) {
	f := startFv(t, setup{env: []string{"FVRUN_TEST_GRACE=1s,5s"}}, fvrunArgs(nil, fixtureArgv("ignterm", "pid", "hang")...))
	f.pid()
	for _, s := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGTERM} {
		f.cmd.Process.Signal(s)
	}
	f.wait()
	f.wantCode(exitStopped)
	f.nothingLeft()
}

func TestExitCodes(t *testing.T) {
	for _, c := range []struct {
		script string
		code   int
	}{
		{"exit 0", 0}, {"exit 255", 255}, {"kill -SEGV $$", 139}, {"kill -KILL $$", 137},
		{"kill -TERM $$", 143}, {"kill -INT $$", 130}, {"exit 124", 124}, {"kill -STOP $$; exit 9", exitLimit},
	} {
		t.Run(c.script, func(t *testing.T) {
			t.Parallel()
			f := runFv(t, setup{env: []string{"FVRUN_TEST_GRACE=300ms,5s"}}, fvrunArgs([]string{"-max", "1"}, "/bin/sh", "-c", c.script))
			f.wantCode(c.code)
			f.nothingLeft()
		})
	}
}

// The limit counts from fvrun's start: a CMD as long as the limit is ended by it.
func TestTheLimitCountsFromFvrunsStart(t *testing.T) {
	parallelRuns(t, 40, func(t *testing.T, k int) {
		f := runFv(t, setup{}, fvrunArgs([]string{"-max", "0.3"}, fixtureArgv("sleep", "300ms")...))
		f.wantCode(exitLimit)
	})
}

// stdin, stdout and stderr are fvrun's own: the same files, every byte, in order.
func TestStdio(t *testing.T) {
	t.Run("the same files", func(t *testing.T) {
		in, out, errf := tempFile(t), tempFile(t), tempFile(t)
		f := runFv(t, setup{stdin: in, stdout: out, stderr: errf}, fvrunArgs(nil, fixtureArgv("stdio")...))
		f.wantCode(0)
		var ids []string
		for _, x := range []*os.File{in, out, errf} {
			st, _ := x.Stat()
			s := st.Sys().(*syscall.Stat_t)
			ids = append(ids, fmt.Sprintf("%d:%d", s.Dev, s.Ino))
		}
		if got := f.next("stdio "); got != strings.Join(ids, " ") {
			t.Errorf("CMD's 0, 1, 2 are %s, want %s", got, strings.Join(ids, " "))
		}
	})
	t.Run("3MB in and out, 2MB err", func(t *testing.T) {
		in := tempFile(t)
		data := make([]byte, 3_000_000)
		rand.Read(data)
		in.Write(data)
		in.Seek(0, 0)
		f := runFv(t, setup{stdin: in}, fvrunArgs(nil, "/bin/sh", "-c", "cat; head -c 2000000 /dev/zero >&2"))
		f.wantCode(0)
		if !bytes.Equal([]byte(f.stdout()), data) || len(f.stderr()) != 2_000_000 {
			t.Errorf("stdout %d bytes (same: %v), stderr %d", len(f.stdout()), bytes.Equal([]byte(f.stdout()), data), len(f.stderr()))
		}
	})
	t.Run("one file for both, in order", func(t *testing.T) {
		parallelRuns(t, 200, func(t *testing.T, k int) {
			both := tempFile(t)
			f := runFv(t, setup{stdout: both, stderr: both}, fvrunArgs(nil, "/bin/sh", "-c", "echo 1 >&2; echo 2; echo 3 >&2; echo 4"))
			f.wantCode(0)
			if got := strings.ReplaceAll(f.stdout(), "\n", ""); got != "1234" {
				t.Errorf("order %q", got)
			}
		})
	})
}

// A stopped child, 300 children that ignore TERM (half in groups of their
// own) and a stopped one: all ended.
func TestManyLeft(t *testing.T) {
	for _, c := range []struct {
		name  string
		max   string
		steps []string
		code  int
	}{
		{"CMD exits 5", "20", []string{"many", "300", "stopkid", "exit", "5"}, 5},
		{"CMD stays, the limit", "1", []string{"many", "300", "stopkid", "hang"}, exitLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := runFv(t, setup{env: []string{"FVRUN_TEST_GRACE=300ms,5s"}}, fvrunArgs([]string{"-max", c.max}, fixtureArgv(c.steps...)...))
			f.wantCode(c.code)
			f.nothingLeft()
		})
	}
}

// --- module-map.md rule 4, rationale 9절: read from the source ---

// One wait (Wait4) and no other; signals only through handles; one
// environment variable, FV_NOTE.
func TestTheSourceKeepsItsRules(t *testing.T) {
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	wait4 := 0
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			where := fset.Position(call.Pos())
			pkg := ""
			if x, ok := sel.X.(*ast.Ident); ok {
				pkg = x.Name
			}
			switch name := sel.Sel.Name; {
			case pkg == "syscall" && name == "Wait4":
				wait4++
			case name == "Wait" || name == "Wait4" || name == "Waitid":
				t.Errorf("%v: %s: reap's Wait4 is the only wait", where, name)
			case name == "Kill" || name == "Tgkill" || name == "Signal" && len(call.Args) > 0:
				t.Errorf("%v: %s: signals go through a handle (tell)", where, name)
			case pkg == "os" && (name == "Getenv" || name == "LookupEnv"):
				if lit, ok := call.Args[0].(*ast.BasicLit); !ok || lit.Value != `"FV_NOTE"` {
					t.Errorf("%v: os.%s: fvrun reads FV_NOTE only (the tests set package variables)", where, name)
				}
			case pkg == "os" && name == "Environ":
				t.Errorf("%v: os.Environ: fvrun reads FV_NOTE only", where)
			}
			return true
		})
	}
	if wait4 != 1 {
		t.Errorf("%d calls of syscall.Wait4, want 1 (reap)", wait4)
	}
}
