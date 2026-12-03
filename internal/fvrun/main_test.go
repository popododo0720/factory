//go:build linux && !mips && !mipsle && !mips64 && !mips64le

// The test binary plays fvrun and every fixture: run with "fvrun" first it
// is fvrun, with the knobs below from FVRUN_TEST_*; run with "fixture"
// first it does the steps after it.
//
// Every fixture, and everything it starts, holds descriptor 9: the write end
// of a pipe the test reads ("the report"). Fixtures write lines there ("pid
// N", "sig terminated N", ...). When fvrun has exited, the report is at its
// end exactly when no process CMD started runs any more: that is how a test
// sees "nothing left", with no pid, no name and no wait on a time. Fixtures
// are known by what they report, never by name. A test signals a fixture
// only through a handle it got while making sure the process holds that
// pipe's write end (own), never by a number alone.
package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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

// padEnv, set: see TestMain.
const padEnv = "FVRUN_TEST_PAD"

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
		case "closed":
			// fvrun started with one standard descriptor closed.
			n, _ := strconv.Atoi(os.Getenv("FVRUN_TEST_CLOSED"))
			syscall.Close(n)
			syscall.Exec(exe, append([]string{exe, "fvrun"}, os.Args[2:]...), os.Environ())
			os.Exit(98)
		case "hardnofile":
			// fvrun started with RLIMIT_NOFILE FVRUN_TEST_HARDNOFILE, soft and
			// hard (a hard limit lowered is not raised again: the test
			// process's own stays), and no descriptor from 10 on: one it was
			// given, or that go test was (a shell's exec 42</dev/null), is
			// not closed by a lower limit, and fvrun would count it as open
			// (review #176 r1).
			n, _ := strconv.ParseUint(os.Getenv("FVRUN_TEST_HARDNOFILE"), 10, 64)
			fds, err := os.ReadDir("/proc/self/fd")
			if err != nil {
				fmt.Fprintln(os.Stderr, "hardnofile:", err)
				os.Exit(99)
			}
			for _, e := range fds {
				if fd, err := strconv.Atoi(e.Name()); err == nil && fd >= 10 {
					syscall.Close(fd) // the list's own is closed already: EBADF
				}
			}
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: n, Max: n}); err != nil {
				fmt.Fprintln(os.Stderr, "hardnofile:", err)
				os.Exit(99)
			}
			syscall.Exec(exe, append([]string{exe, "fvrun"}, os.Args[2:]...), os.Environ())
			os.Exit(98)
		case "limitrun":
			// Re-exec the test binary under RLIMIT_NOFILE 42 with only 0..2 and
			// the descriptors given up to FVRUN_TEST_GIVEN_LAST kept open: any
			// leaked descriptor from the outer shell above that is closed first.
			last, _ := strconv.Atoi(os.Getenv("FVRUN_TEST_GIVEN_LAST"))
			var r syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
				fmt.Fprintln(os.Stderr, "limitrun:", err)
				os.Exit(99)
			}
			if r.Cur < 42 {
				r.Cur = 42
				if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
					fmt.Fprintln(os.Stderr, "limitrun:", err)
					os.Exit(99)
				}
			}
			fds, err := os.ReadDir("/proc/self/fd")
			if err != nil {
				fmt.Fprintln(os.Stderr, "limitrun:", err)
				os.Exit(99)
			}
			for _, e := range fds {
				if fd, err := strconv.Atoi(e.Name()); err == nil && fd > last {
					syscall.Close(fd)
				}
			}
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 42, Max: 42}); err != nil {
				fmt.Fprintln(os.Stderr, "limitrun:", err)
				os.Exit(99)
			}
			syscall.Exec(exe, append([]string{exe}, os.Args[2:]...), os.Environ())
			os.Exit(98)
		case "rlimit":
			// Re-exec the test binary with inherited descriptors >= 3 closed and
			// RLIMIT_NOFILE set to (cur, max).
			cur, err1 := strconv.ParseUint(os.Args[2], 10, 64)
			mx, err2 := strconv.ParseUint(os.Args[3], 10, 64)
			if err1 != nil || err2 != nil {
				fmt.Fprintln(os.Stderr, "rlimit: bad limits")
				os.Exit(99)
			}
			fds, err := os.ReadDir("/proc/self/fd")
			if err != nil {
				fmt.Fprintln(os.Stderr, "rlimit:", err)
				os.Exit(99)
			}
			for _, e := range fds {
				if fd, err := strconv.Atoi(e.Name()); err == nil && fd >= 3 {
					syscall.Close(fd)
				}
			}
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: cur, Max: mx}); err != nil {
				fmt.Fprintln(os.Stderr, "rlimit:", err)
				os.Exit(99)
			}
			syscall.Exec(exe, append([]string{exe}, os.Args[4:]...), os.Environ())
			os.Exit(98)
		case "coverexit":
			// See coverExit.
			n, _ := strconv.Atoi(os.Args[2])
			setNofile(limitFor(n, -1))
			os.Exit(0)
		case "pid1":
			// Process 1 of a pid namespace of its own, with that namespace's
			// /proc: fvrun runs as 1.
			if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
				fmt.Fprintln(os.Stderr, "pid1:", err)
				os.Exit(99)
			}
			syscall.Exec(exe, append([]string{exe, "fvrun"}, os.Args[2:]...), os.Environ())
			os.Exit(98)
		}
	}
	if testing.CoverMode() != "" {
		need, err := coverExit()
		if err != nil {
			panic(err)
		}
		os.Setenv(coverExitEnv, strconv.Itoa(need))
	}
	// padEnv: this test process's environment gets 7 MB more, more than the
	// kernel takes for any command line (TestArgsTestsKeepToTheirEnvironment):
	// a command given it does not start.
	if os.Getenv(padEnv) != "" {
		os.Setenv("FVRUN_TEST_PADDING", strings.Repeat("z", 7_000_000))
		if err := exec.Command("/bin/true").Run(); !errors.Is(err, syscall.E2BIG) {
			fmt.Fprintf(os.Stderr, "%s: /bin/true with this environment: %v, not E2BIG\n", padEnv, err)
			os.Exit(3)
		}
	}
	// A signal ignored here is ignored in every fvrun the tests start, until
	// its Notify: under nohup, a HUP sent in fvrun's first milliseconds was
	// lost and the run never ended. Caught instead of ignored, it comes to the
	// tests' processes with the default, as it does from a shell.
	for _, s := range []os.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT} {
		if signal.Ignored(s) {
			signal.Notify(make(chan os.Signal, 1), s)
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
//	FVRUN_TEST_FLAKY_TABLE=1       each read leaves out every other process, another half each time
//	FVRUN_TEST_STRANGER=PID        every read of the table also lists PID (its own start time) as a child of fvrun, as a number that changed hands would be
//	FVRUN_TEST_NOFILE=N            fvrun's soft RLIMIT_NOFILE is N from its start (the hard limit stays: the fixtures, Go, raise theirs to it); with GOCOVERDIR and FVRUN_TEST_COVEREXIT set (coverExit), the limit leaves free the descriptors N would and those the coverage writer takes at exit
//	FVRUN_TEST_CHURN=1             threads of fvrun end all the time
//	FVRUN_TEST_NONBLOCK=N          descriptor N is made non-blocking (O_NONBLOCK) before fvrun starts
//	FVRUN_TEST_EINTR=N[,K]         reads of the -args file give at most K bytes in all (default 0), then N fail with EINTR, each said on stderr ("test: EINTR at OFFSET"); a read at any offset but where the last ended fails
func playFvrun(args []string) {
	if n, err := strconv.Atoi(os.Getenv("FVRUN_TEST_NOFILE")); err == nil {
		if need, err := strconv.Atoi(os.Getenv(coverExitEnv)); err == nil && os.Getenv("GOCOVERDIR") != "" {
			// -args N: fvrun closes N once it has read it, so N counts as free.
			closes := -1
			if len(args) > 1 && args[0] == "-args" {
				closes, _ = strconv.Atoi(args[1])
			}
			l := limitFor(freeBelow(n, closes)+need, closes)
			var r syscall.Rlimit
			syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r)
			if uint64(l) > r.Max {
				fmt.Fprintf(os.Stderr, "test: FVRUN_TEST_NOFILE=%d and the %d free descriptors the coverage writer takes at exit need a soft limit of %d, over the hard limit %d\n", n, need, l, r.Max)
				os.Exit(nofileOverHard)
			}
			n = l
		}
		setNofile(n)
	}
	if g := os.Getenv("FVRUN_TEST_GRACE"); g != "" {
		t, k, _ := strings.Cut(g, ",")
		termGrace, _ = time.ParseDuration(t)
		killGrace, _ = time.ParseDuration(k)
	}
	if os.Getenv("FVRUN_TEST_NO_GROUP") == "1" {
		groupFlag = 0
	}
	if n, err := strconv.Atoi(os.Getenv("FVRUN_TEST_FAIL_TABLE")); err == nil {
		read, reads := table, 0
		table = func(root int) ([]proc, error) {
			if reads++; n < 0 || reads <= n {
				return nil, fmt.Errorf("read %d failed (test)", reads)
			}
			return read(root)
		}
	}
	if os.Getenv("FVRUN_TEST_FLAKY_TABLE") == "1" {
		read, reads := table, 0
		table = func(root int) ([]proc, error) {
			ds, err := read(root)
			reads++
			return slices.DeleteFunc(ds, func(p proc) bool { return (p.pid+reads)%2 == 1 }), err
		}
	}
	if os.Getenv("FVRUN_TEST_MISS_TABLE") == "1" {
		table = func(int) ([]proc, error) { return nil, nil }
	}
	if s, err := strconv.Atoi(os.Getenv("FVRUN_TEST_STRANGER")); err == nil {
		read := table
		table = func(root int) ([]proc, error) {
			ds, err := read(root)
			if p, ok := statOf(s); ok {
				ds = append(ds, proc{p.id, root, s})
			}
			return ds, err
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
	if n, err := strconv.Atoi(os.Getenv("FVRUN_TEST_NONBLOCK")); err == nil {
		if err := syscall.SetNonblock(n, true); err != nil {
			panic(err)
		}
	}
	if v, ok := os.LookupEnv("FVRUN_TEST_EINTR"); ok {
		ns, ks, _ := strings.Cut(v, ",")
		n, _ := strconv.Atoi(ns)
		k, _ := strconv.Atoi(ks)
		read, at, fails := pread, 0, 0
		pread = func(fd int, p []byte, off int64) (int, error) {
			if off != int64(at) {
				return 0, fmt.Errorf("read at %d, where the last read ended: %d", off, at)
			}
			if at < k {
				m, err := read(fd, p[:min(len(p), k-at)], off)
				at += m
				return m, err
			}
			if fails < n {
				fails++
				fmt.Fprintf(os.Stderr, "test: EINTR at %d\n", off)
				return 0, syscall.EINTR
			}
			m, err := read(fd, p, off)
			at += m
			return m, err
		}
	}
	os.Args = append([]string{"fvrun"}, args...)
	main()
}

// nofileOverHard: fvrun's exit when the limit FVRUN_TEST_NOFILE asks for,
// with what the coverage writer takes, is over the hard limit (said on
// stderr: a soft limit cannot be raised over it).
const nofileOverHard = 97

// coverExitEnv: the free descriptors that the coverage writer takes when a
// process of the test binary exits (coverExit), set by the test process
// under -cover for the fvruns it starts.
const coverExitEnv = "FVRUN_TEST_COVEREXIT"

// coverExit: the free descriptors that the coverage writer of a binary built
// with -cover takes when the process exits (os.Exit runs it; with
// GOCOVERDIR set, it writes there). It is not fvrun's: it takes them from
// those that a lowered limit leaves fvrun, and when they are not there the
// exit fails, 125 with "coverage meta-data emit failed" on stderr, or 2,
// "netpollinit failed". Found by trying: the test binary as "coverexit N"
// lowers its limit to leave N free and exits; the lowest N whose exit is 0
// with nothing said. A new process has no poller open, so the poller's
// descriptors are counted in (fvrun opens its poller with its first timer,
// from the same free ones). The probe's environment is its directory only:
// the test's could make it say more (GODEBUG=inittrace=1), or not start
// (E2BIG) (review #171 r1).
func coverExit() (int, error) {
	dir, err := os.MkdirTemp("", "fvrun-coverexit")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	var last []byte
	for n := 0; n < 64; n++ {
		c := exec.Command(exe, "coverexit", strconv.Itoa(n))
		c.Env = []string{"GOCOVERDIR=" + dir}
		out, err := c.CombinedOutput()
		if err == nil && len(out) == 0 {
			return n, nil
		}
		last = fmt.Appendf(out, "(%v)", err)
	}
	return 0, fmt.Errorf("the coverage writer fails with 63 descriptors free: %s", last)
}

// freeBelow: the descriptors below n that are not open now, or are closes
// (a soft limit of n leaves them free). Asked with fcntl: no descriptor is
// opened, nor the poller.
func freeBelow(n, closes int) int {
	free := 0
	for fd := 0; fd < n; fd++ {
		if isFree(fd, closes) {
			free++
		}
	}
	return free
}

// limitFor: the lowest soft limit that leaves free descriptors free
// (freeBelow).
func limitFor(free, closes int) int {
	fd := 0
	for ; free > 0; fd++ {
		if isFree(fd, closes) {
			free--
		}
	}
	return fd
}

func isFree(fd, closes int) bool {
	_, _, en := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	return en == syscall.EBADF || fd == closes
}

func setNofile(n int) {
	var l syscall.Rlimit
	syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l)
	l.Cur = uint64(n)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &l); err != nil {
		panic(err)
	}
}

// fixture does its steps in order:
//
//	pid                 report "pid N"
//	me LABEL            report "LABEL N" (N its pid)
//	stdio               report "stdio" and device:inode of descriptors 0, 1, 2
//	catch               from now on report "sig NAME N" (N its pid) for each INT, TERM, HUP, QUIT, and go on
//	catchleave          the same, and after each, leave its group for one of its own
//	termexit            on TERM: report "sig terminated N" and exit 0
//	waitfile PATH       wait until the file PATH is there
//	waitfor PATH D      wait until the file PATH is there, or for the duration D
//	ignterm             ignore TERM
//	out TEXT, err TEXT  a line to stdout or stderr
//	spawn MODE { ... }  start a fixture with the steps in braces: MODE same, group (its own), session (its own), session-stderr (and our stderr)
//	many N              start N `sh` that ignore TERM and sleep 60s, every second one in a group of its own; report "started N" for each, and "kid N" once it is ready (kids)
//	stopkid             start a `sleep 60` and stop it; report "started N", and "kid N" once it is stopped
//	unready             from now on no child of many or stopkid is ready: each is a failed start
//	width N             from now on many and stopkid report each pid N digits wide, zeros first (the report as long as with pids that long)
//	sleep D             sleep for the duration D
//	hang                sleep 2 minutes
//	mainexit            only the main thread exits; another lives 2 minutes, then exits 0
//	exit N              exit with N
//	forkchain STOP N    fork and exit at once, the child the same, N generations (then report "done") or until the file STOP exists; the first child reports "chain", a failed fork "clonefail"
//
// Every process a fixture starts reports its pid ("kid N", or the steps of
// a spawned fixture), but forkchain's, which end by themselves: the test
// owns, and cleans up, only what is reported, and its cleanup fails when
// something still holds the report after that (review #95 r2).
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
		case "many", "stopkid", "sleep", "hang", "mainexit", "exit", "forkchain", "waitfile", "waitfor":
			release()
		}
		switch op {
		case "pid":
			report("pid %d", os.Getpid())
		case "me":
			report("%s %d", arg(), os.Getpid())
		case "stdio":
			var ids []string
			for fd := 0; fd < 3; fd++ {
				var st syscall.Stat_t
				syscall.Fstat(fd, &st)
				ids = append(ids, fmt.Sprintf("%d:%d", st.Dev, st.Ino))
			}
			report("stdio %s", strings.Join(ids, " "))
		case "catch", "catchleave":
			leave := op == "catchleave"
			c := make(chan os.Signal, 16)
			signal.Notify(c, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
			go func() {
				for s := range c {
					report("sig %v %d", s, os.Getpid())
					if leave {
						syscall.Setpgid(0, 0)
					}
				}
			}()
		case "termexit":
			c := make(chan os.Signal, 1)
			signal.Notify(c, syscall.SIGTERM)
			go func() {
				report("sig %v %d", <-c, os.Getpid())
				os.Exit(0)
			}()
		case "waitfile":
			for name := arg(); ; time.Sleep(2 * time.Millisecond) {
				if _, err := os.Stat(name); err == nil {
					break
				}
			}
		case "waitfor":
			name := arg()
			d, _ := time.ParseDuration(arg())
			for until := time.Now().Add(d); time.Now().Before(until); time.Sleep(2 * time.Millisecond) {
				if _, err := os.Stat(name); err == nil {
					break
				}
			}
		case "ignterm":
			signal.Ignore(syscall.SIGTERM)
			ignoreTERM = true
		case "unready":
			neverReady = true
		case "width":
			pidWidth, _ = strconv.Atoi(arg())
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
			spawn(rep, mode, body)
		case "many":
			// Each is reported when it starts ("started N": the test owns it
			// from then on), and as a kid once it is ready (kids): past its
			// sh -c, TERM ignored, and still there after all were. One that
			// is not is said as a failed start (review #151 r1-r3).
			n, _ := strconv.Atoi(arg())
			argv := []string{"/bin/sh", "-c", "trap '' TERM; exec sleep 60"}
			var pids []int
			for i := 0; i < n; i++ {
				c := exec.Command(argv[0], argv[1:]...)
				c.SysProcAttr = &syscall.SysProcAttr{Setpgid: i%2 == 1}
				if err := c.Start(); err != nil {
					report("many: %v", err)
					continue
				}
				report("started %0*d", pidWidth, c.Process.Pid)
				pids = append(pids, c.Process.Pid)
			}
			kids(report, "many", pids, strings.Join(argv, "\x00")+"\x00", 0, 1<<(syscall.SIGTERM-1))
		case "stopkid":
			// Reported when it starts, and as a kid once it is stopped.
			c := exec.Command("sleep", "60")
			if err := c.Start(); err != nil {
				report("stopkid: %v", err)
				break
			}
			report("started %0*d", pidWidth, c.Process.Pid)
			if err := c.Process.Signal(syscall.SIGSTOP); err != nil {
				report("stopkid: %v", err)
				break
			}
			kids(report, "stopkid", []int{c.Process.Pid}, "", 'T', 0)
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

// spawn starts a fixture with the steps body (mode: same, group, session,
// session-stderr) and returns once it runs its first step that blocks.
func spawn(rep *os.File, mode string, body []string) {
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
	// The child gets 9 as it is, and 10, whose end says the child runs.
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	c.ExtraFiles = make([]*os.File, 8)
	c.ExtraFiles[reportFD-3], c.ExtraFiles[7] = rep, w
	c.Env = append(os.Environ(), "FVRUN_FIXTURE_READY=1")
	err = c.Start()
	w.Close()
	if err != nil {
		fmt.Fprintf(rep, "spawn: %v\n", err)
	}
	b := make([]byte, 1)
	for {
		if _, err := r.Read(b); err != nil {
			break
		}
	}
	r.Close()
}

// forkChain: this process forks and exits at once, its child the same, n
// generations, or until the file stop exists; the first child reports
// "chain", the last "done", a fork that fails "clonefail" (and exits 1).
// Each generation lives for a fork. In raw system calls only: a forked copy
// of a Go process has one thread and must run no Go code that allocates or
// takes a signal, so every signal goes back to the default first (TERM to
// ignored, if it was). clone's first two arguments are the other way round
// on s390x.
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
	started := [6]byte{'c', 'h', 'a', 'i', 'n', '\n'}
	failed := [10]byte{'c', 'l', 'o', 'n', 'e', 'f', 'a', 'i', 'l', '\n'}
	a0, a1 := uintptr(syscall.SIGCHLD), uintptr(0)
	if runtime.GOARCH == "s390x" {
		a0, a1 = 0, uintptr(syscall.SIGCHLD)
	}
	for i := 0; i < n; i++ {
		if _, _, e := syscall.RawSyscall6(syscall.SYS_FACCESSAT, uintptr(fdcwd), uintptr(unsafe.Pointer(stop)), 0, 0, 0, 0); e == 0 {
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
		}
		pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, a0, a1, 0, 0, 0, 0)
		if e != 0 {
			syscall.RawSyscall(syscall.SYS_WRITE, reportFD, uintptr(unsafe.Pointer(&failed)), uintptr(len(failed)))
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 1, 0, 0)
		}
		if pid != 0 {
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
		}
		if i == 0 {
			syscall.RawSyscall(syscall.SYS_WRITE, reportFD, uintptr(unsafe.Pointer(&started)), uintptr(len(started)))
		}
	}
	syscall.RawSyscall(syscall.SYS_WRITE, reportFD, uintptr(unsafe.Pointer(&done)), uintptr(len(done)))
	syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
}

// fv is one fvrun, started by a test.
type fv struct {
	t        *testing.T
	cmd      *exec.Cmd
	rep      int         // the report's read end, non-blocking
	pipe     string      // the report as /proc names it: pipe:[INODE]
	capacity int         // what the report's pipe holds, in bytes
	owned    map[int]int // pid -> a handle to it, got by own
	buf      []byte      // read, not yet a whole line
	lines    []string    // read, not yet taken by next
	all      []string    // every line read
	out      *os.File    // fvrun's stdout and stderr, files: a leftover holding them must not hold the test up
	errf     *os.File
	began    time.Time
	exited   bool
	code     int            // fvrun's exit code; -1 if a signal ended it
	sig      syscall.Signal // that signal
	elapsed  time.Duration
}

// exe is the test binary ("" under an empty /proc, where only fvrun runs).
var exe, _ = os.Executable()

// fixtureArgv is the command line of a fixture with these steps.
func fixtureArgv(steps ...string) []string { return append([]string{exe, "fixture"}, steps...) }

// fvrunArgs: fvrun's own arguments, then -- and CMD.
func fvrunArgs(opts []string, cmd ...string) []string {
	return append(append(append([]string(nil), opts...), "--"), cmd...)
}

// kids reports as "kid N" each of the fixture's children that is what a
// test of the cleanup needs (review #151 r1, r2: reported at once, a sleep
// that ended at once was counted). Each must be past start (its command
// line is another: the exec the test asked for is done, whatever program
// it ran: sleep or a wrapper of it; "" for none), in state (0: any), with
// every signal in ignored (a SigIgn mask) ignored, within bound; and still
// there once all were. Any other is said as "WHAT: why".
func kids(report func(string, ...any), what string, pids []int, start string, state byte, ignored uint64) {
	if neverReady {
		for _, pid := range pids {
			report("%s: pid %d: not ready (unready)", what, pid)
		}
		return
	}
	var ok []int
	for _, pid := range pids {
		if err := ready(pid, start, state, ignored); err != nil {
			report("%s: %v", what, err)
		} else {
			ok = append(ok, pid)
		}
	}
	for _, pid := range ok {
		if err := ready(pid, start, state, ignored); err != nil {
			report("%s: %v", what, err)
		} else {
			report("kid %0*d", pidWidth, pid)
		}
	}
}

// neverReady: the fixture step unready (a test of a child that is started
// and never ready).
var neverReady bool

// pidWidth: the fixture step width.
var pidWidth int

// ready: see kids. An end (a zombie) is an error at once.
func ready(pid int, start string, state byte, ignored uint64) error {
	for until := time.Now().Add(bound); ; time.Sleep(time.Millisecond) {
		why, err := notReady(pid, start, state, ignored)
		if err != nil || why == "" {
			return err
		}
		if time.Now().After(until) {
			return fmt.Errorf("pid %d: %s", pid, why)
		}
	}
}

// notReady: why pid is not ready yet ("" when it is); an error when it
// ended or cannot be read. What it reads after the stat is of the process
// it read the stat of only if that is still so after it: one that ended
// since reads as an empty command line with its SigIgn kept (review #151
// r3), and one stopped may go on (review #163 r1). So its state is looked
// at again at the end.
func notReady(pid int, start string, state byte, ignored uint64) (string, error) {
	if why, err := inState(pid, state); why != "" || err != nil {
		return why, err
	}
	if statRead != nil {
		statRead(pid)
	}
	if start != "" {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			return "", err
		}
		if string(cmdline) == start {
			return fmt.Sprintf("still %q", cmdline), nil
		}
	}
	if ignored != 0 {
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			return "", err
		}
		var ign uint64
		for _, l := range strings.Split(string(status), "\n") {
			if v, ok := strings.CutPrefix(l, "SigIgn:"); ok {
				ign, _ = strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			}
		}
		if ign&ignored != ignored {
			return fmt.Sprintf("SigIgn %x, want %x in it", ign, ignored), nil
		}
	}
	return inState(pid, state)
}

// inState: why pid is not in state yet ("" when it is, or when state is 0
// and it is there); an error when it ended or cannot be read.
func inState(pid int, state byte) (string, error) {
	st, err := procState(pid)
	if err != nil || state == 0 || st == state {
		return "", err
	}
	return fmt.Sprintf("state %c, want %c", st, state), nil
}

// statRead, when set, runs in notReady right after pid's stat was read
// (a test of what ends then).
var statRead func(pid int)

// procState: pid's state in /proc/PID/stat; an error when it ended (a
// zombie) or cannot be read.
func procState(pid int) (byte, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 || i+2 >= len(stat) {
		return 0, fmt.Errorf("pid %d: stat %q", pid, stat)
	}
	if st := stat[i+2]; st != 'Z' && st != 'X' {
		return st, nil
	}
	return 0, fmt.Errorf("pid %d ended", pid)
}

// pathEnv: PATH for fvrun, for a test whose CMD or fixture runs a program
// by its name (sleep).
var pathEnv = "PATH=" + os.Getenv("PATH")

type setup struct {
	env    []string // FVRUN_TEST_* and others for fvrun
	only   bool     // env is fvrun's whole environment, not added to the test's (but for coverage's: coverEnv)
	stdin  *os.File
	stdout *os.File // nil: a file of the test's
	stderr *os.File
	sys    *syscall.SysProcAttr
	role   string           // "" is fvrun
	files  map[int]*os.File // more descriptors for fvrun, by number from 3, not 9
	report int              // the report pipe's size (F_SETPIPE_SZ); 0: the system's
	// skipEMFILE: a start that fails for too few free descriptors in the
	// test process (it was given many) is a skip that says so, not a
	// failure (review #176 r2).
	skipEMFILE bool
	// beforeStart, when set, runs in startFv after the report pipe and
	// output files are ready and before f.cmd.Start (tests that a setup
	// exiting via FailNow/SkipNow still closes both ends of the report pipe).
	beforeStart func()
}

// coverEnv: the coverage directory of a go test -cover run and what its
// writer takes (coverExitEnv), the variables of the test's that an only
// environment keeps. The test binary is fvrun and the fixtures: without the
// directory each of them warns on stderr, where tests compare (review #148
// r3).
func coverEnv() []string {
	var env []string
	for _, k := range []string{"GOCOVERDIR", coverExitEnv} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// failed ends a test whose setup (or start) of fvrun failed: a skip
// that says why when s.skipEMFILE and the test process had too few free
// descriptors (it was given many), else a failure.
func (s setup) failed(t *testing.T, what string, err error) {
	t.Helper()
	if s.skipEMFILE && errors.Is(err, syscall.EMFILE) {
		var r syscall.Rlimit
		syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r)
		t.Skipf("the test process has too few free descriptors under its limit %d for %s: %v", r.Cur, what, err)
	}
	t.Fatalf("%s: %v", what, err)
}

// startFv starts fvrun. Every step of its setup may fail for too few
// descriptors, not the start only, and the cleanup that ends fvrun is
// there only once fvrun was started (review #176 r3: an EMFILE at the
// output file's open left a cleanup with no command, and it panicked).
// From the report pipe's making on, a setup that ends, however it ends
// (a failure, a skip), closes both its ends; f owns the read end only once
// fvrun started (review #188 r1: a temporary directory that could not be
// made ended the test before the closes, and both ends were left).
func startFv(t *testing.T, s setup, args []string) *fv {
	t.Helper()
	rp, err := reportPipe(uint(s.report))
	if err != nil {
		s.failed(t, "the report pipe", err)
	}
	w := os.NewFile(uintptr(rp.w), "report")
	started := false
	defer func() {
		w.Close() // fvrun has its own once started
		if !started {
			syscall.Close(rp.r)
		}
	}()
	f := &fv{t: t, rep: rp.r, pipe: rp.name, capacity: rp.capacity, owned: map[int]int{}}
	f.out, f.errf = s.stdout, s.stderr
	for _, out := range []**os.File{&f.out, &f.errf} {
		if *out == nil {
			if *out, err = newTempFile(t); err != nil {
				s.failed(t, "fvrun's output file", err)
			}
		}
	}
	role := s.role
	if role == "" {
		role = "fvrun"
	}
	f.cmd = exec.Command(exe, append([]string{role}, args...)...)
	f.cmd.Env = append(os.Environ(), s.env...)
	if s.only {
		f.cmd.Env = append(append([]string{}, coverEnv()...), s.env...) // not nil: nil is the test's environment
	}
	f.cmd.Stdin, f.cmd.Stdout, f.cmd.Stderr = s.stdin, f.out, f.errf
	f.cmd.ExtraFiles = make([]*os.File, max(reportFD, slices.Max(append(slices.Collect(maps.Keys(s.files)), 0)))-2)
	f.cmd.ExtraFiles[reportFD-3] = w
	for n, file := range s.files {
		f.cmd.ExtraFiles[n-3] = file
	}
	// fvrun leads a group of its own: whatever goes wrong in it, a signal
	// to its group does not reach go test.
	f.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if s.sys != nil {
		f.cmd.SysProcAttr = s.sys
	}
	if s.beforeStart != nil {
		s.beforeStart()
	}
	f.began = time.Now()
	if err := f.cmd.Start(); err != nil {
		s.failed(t, fmt.Sprintf("the start of fvrun given %d descriptors", len(f.cmd.ExtraFiles)+3), err)
	}
	started = true
	t.Cleanup(func() { f.cleanup() })
	return f
}

// pipe is a report pipe: its read end (non-blocking), its write end, its
// name in /proc, and what it holds.
type pipe struct {
	r, w     int
	name     string // pipe:[INODE]
	capacity int    // bytes, as the kernel made it
}

// reportPipe makes a report pipe of size bytes (F_SETPIPE_SZ; 0: the
// system's). The kernel may round size up: capacity is what it says it made
// (review #165 r1: a page bigger than 8 KiB makes the pipe bigger). On an
// error both ends are closed (review #165 r1: a failed F_SETPIPE_SZ left
// them open).
func reportPipe(size uint) (pipe, error) {
	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
		return pipe{}, err
	}
	rp, err := pipeOf(p, size)
	if err != nil {
		syscall.Close(p[0])
		syscall.Close(p[1])
	}
	return rp, err
}

func pipeOf(p [2]int, size uint) (pipe, error) {
	if err := syscall.SetNonblock(p[0], true); err != nil {
		return pipe{}, err
	}
	const fSetpipeSz, fGetpipeSz = 1031, 1032
	op, what := uintptr(fGetpipeSz), "F_GETPIPE_SZ"
	if size > 0 {
		op, what = fSetpipeSz, fmt.Sprintf("F_SETPIPE_SZ %d", size)
	}
	n, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(p[0]), op, uintptr(size))
	if e != 0 {
		return pipe{}, fmt.Errorf("%s: %w", what, e)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(p[0], &st); err != nil {
		return pipe{}, err
	}
	return pipe{r: p[0], w: p[1], name: fmt.Sprintf("pipe:[%d]", st.Ino), capacity: int(n)}, nil
}

func tempFile(t *testing.T) *os.File {
	f, err := newTempFile(t)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// newTempFile is tempFile's file, or why not, in the directory
// t.TempDir would use (GOTMPDIR, else the system's): closed and removed
// when the test ends. t.TempDir is not used: it ends the test when it
// cannot make its directory, and the caller's error path was never taken
// (review #188 r1).
func newTempFile(t *testing.T) (*os.File, error) {
	f, err := os.CreateTemp(os.Getenv("GOTMPDIR"), "fvrun-out-*")
	if err == nil {
		t.Cleanup(func() { f.Close(); os.Remove(f.Name()) })
	}
	return f, err
}

// runFv starts fvrun with args, waits for it, and returns it.
func runFv(t *testing.T, s setup, args []string) *fv {
	t.Helper()
	f := startFv(t, s, args)
	f.wait()
	return f
}

// wait waits for fvrun to exit (bound is the failure), and reads the
// report all the while: a full pipe would hold what writes to it, and so
// fvrun (review #151 r3: 301 children's two lines each, with 7-digit pids,
// are more than a pipe of 8 KiB, which Linux makes when a user's pipes are
// many).
func (f *fv) wait() {
	f.t.Helper()
	done := make(chan error, 1)
	go func() { done <- f.cmd.Wait() }()
	ended := false
	for until := time.Now().Add(bound); ; {
		select {
		case <-done:
		default:
			if !ended {
				ended = f.read()
			}
			if time.Now().After(until) {
				f.cmd.Process.Kill()
				<-done
				f.t.Fatalf("fvrun did not exit in %v", bound)
			}
			if ended {
				time.Sleep(10 * time.Millisecond)
			} else {
				readable(f.rep, 10*time.Millisecond)
			}
			continue
		}
		break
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
			l := string(f.buf[:i])
			f.lines = append(f.lines, l)
			f.all = append(f.all, l)
			f.buf = f.buf[i+1:]
			if pid, err := strconv.Atoi(l[strings.LastIndexByte(l, ' ')+1:]); err == nil {
				f.own(pid)
			}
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

// cleanup ends fvrun and what a failed test left of what it owns, until
// the report ends: what still holds it after KILL to all it owns was never
// reported, and that is an error of the test (review #95 r2).
func (f *fv) cleanup() {
	if !f.exited {
		f.cmd.Process.Kill()
		f.cmd.Wait()
	}
	if f.rep < 0 {
		return
	}
	defer func() { syscall.Close(f.rep); f.rep = -1 }()
	until := time.Now().Add(bound)
	for {
		atEnd := f.read()
		for pid, fd := range f.owned {
			syscall.RawSyscall6(sysPidfdSendSignal, uintptr(fd), uintptr(syscall.SIGKILL), 0, 0, 0, 0)
			syscall.Close(fd)
			delete(f.owned, pid)
		}
		if atEnd {
			return
		}
		if !readable(f.rep, time.Until(until)) {
			f.t.Errorf("cleanup: the report is still held %v after KILL to every process it named: a fixture started a process and did not report its pid (report %q)", bound, f.all)
			return
		}
	}
}

// writeEnd: pid's descriptor 9 is open for writing only.
func writeEnd(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/fdinfo/%d", pid, reportFD))
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "flags:"); ok {
			flags, err := strconv.ParseUint(strings.TrimSpace(v), 8, 64)
			return err == nil && flags&syscall.O_ACCMODE == syscall.O_WRONLY
		}
	}
	return false
}

// own keeps a handle to pid when pid is one of this fvrun's fixtures: it
// holds the write end of the report (descriptor 9; the read end there is
// not enough, review #95 r2). The handle is opened FIRST and the descriptor
// read after: the handle still reaching a running process then means the
// number was that process's through the read (review #95 r1: a number read
// from the report may since be another's). Every line whose last word is a
// number is tried; the fixtures put their pid last. A number that is not
// owned is never signaled.
func (f *fv) own(pid int) {
	if fd, ok := f.owned[pid]; ok {
		if !readable(fd, 0) {
			return // the same one, still running
		}
		syscall.Close(fd)
		delete(f.owned, pid)
	}
	fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if e != 0 {
		return
	}
	if l, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", pid, reportFD)); err != nil || l != f.pipe || !writeEnd(pid) || readable(int(fd), 0) {
		syscall.Close(int(fd))
		return
	}
	f.owned[pid] = int(fd)
}

// gone: pid, a fixture this test owns, has ended. One it never owned ended
// before its line was read (or is not this test's).
func (f *fv) gone(pid int) bool {
	fd, ok := f.owned[pid]
	return !ok || readable(fd, 0)
}

// waitGone waits for pid to end (bound is the failure).
func (f *fv) waitGone(pid int) {
	f.t.Helper()
	if fd, ok := f.owned[pid]; ok && !readable(fd, bound) {
		f.t.Fatalf("%d still runs after %v", pid, bound)
	}
}

// signal sends sig to pid, a running fixture this test owns (else a failure).
func (f *fv) signal(pid int, sig syscall.Signal) {
	f.t.Helper()
	fd, ok := f.owned[pid]
	if !ok {
		f.t.Fatalf("pid %d is not a fixture this test owns", pid)
	}
	if _, _, e := syscall.RawSyscall6(sysPidfdSendSignal, uintptr(fd), uintptr(sig), 0, 0, 0, 0); e != 0 {
		f.t.Fatalf("signal %v to %d: %v", sig, pid, e)
	}
}

func (f *fv) wantCode(code int) {
	f.t.Helper()
	if f.code != code {
		f.t.Errorf("fvrun exit %d (signal %v), want %d; stderr: %s", f.code, f.sig, code, f.stderr())
	}
}

// terms: for each pid that reported itself with one of these labels
// ("LABEL N"), the label; and how many TERMs each pid reported ("sig
// terminated N"). A test that counts TERMs looks first that every label
// came, each from its own pid (review #95 r2, r3).
func (f *fv) terms(labels ...string) (who map[string]string, got map[string]int) {
	who, got = map[string]string{}, map[string]int{}
	for _, l := range f.all {
		w := strings.Fields(l)
		switch {
		case len(w) == 3 && w[0] == "sig" && w[1] == "terminated":
			got[w[2]]++
		case len(w) == 2 && slices.Contains(labels, w[0]):
			if prev, ok := who[w[1]]; ok {
				f.t.Errorf("pid %s reported as %s and as %s", w[1], prev, w[0])
			}
			who[w[1]] = w[0]
		}
	}
	return who, got
}

// oneTERMEach: each role was reported by one pid, a pid of its own, and
// each of those pids got TERM once (review #104 r1: two of one role and
// none of another passed a count of pids).
func (f *fv) oneTERMEach(where string, roles ...string) {
	f.t.Helper()
	who, got := f.terms(roles...)
	n := map[string]int{}
	for _, r := range who {
		n[r]++
	}
	for _, r := range roles {
		if n[r] != 1 {
			f.t.Errorf("%s: %s reported by %d pids, want 1 (report %q)", where, r, n[r], f.all)
		}
	}
	for p, r := range who {
		if got[p] != 1 {
			f.t.Errorf("%s: %s (%s) got TERM %d times, want once (report %q)", where, r, p, got[p], f.all)
		}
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

// --- 8절 first table (proof/scen.sh): rows 1-8, 12, 16-18, 19b, 20, 22-29
// and fvrun in fvrun are U1a's (rationale 13-5); 9-11, 21 are U1b's
// (run_test.go); 19 is U1c's; 13-15 (the real factory) are U2's and P1's ---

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
				f.signal(p, syscall.SIGSTOP)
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
	p := f.pid()
	f.signal(p, syscall.SIGSTOP)
	f.wait()
	f.wantCode(exitLimit)
	if got := f.next("sig "); got != fmt.Sprintf("terminated %d", p) {
		t.Errorf("CMD reported %q, want its TERM", got)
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
	p := f.pid()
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
	if !slices.Equal(sigs, []string{fmt.Sprintf("terminated %d", p)}) {
		t.Errorf("CMD got %q, want one TERM", sigs)
	}
}

func TestKillToFvrun(t *testing.T) { // rows 6, 6b
	t.Run("CMD dies", func(t *testing.T) {
		f := startFv(t, setup{}, fvrunArgs(nil, fixtureArgv("pid", "hang")...))
		p := f.pid()
		f.cmd.Process.Kill()
		f.wait()
		if !f.endsWithin(bound) {
			t.Fatalf("CMD %d still runs %v after fvrun was killed", p, bound)
		}
	})
	// The case fvrun cannot cover (rationale 6절 1): CMD dies, its child in a
	// group of its own lives on.
	t.Run("a child of CMD's in a group of its own lives on", func(t *testing.T) {
		f := startFv(t, setup{}, fvrunArgs(nil, fixtureArgv("spawn", "group", "{", "me", "child", "hang", "}", "me", "cmd", "hang")...))
		child, _ := strconv.Atoi(f.next("child "))
		cmd, _ := strconv.Atoi(f.next("cmd "))
		f.cmd.Process.Kill()
		f.wait()
		f.waitGone(cmd)
		if f.gone(child) {
			t.Error("the child ended: rationale 6절 1 says it lives on")
		}
	})
}

// CMD lives as long as fvrun does, while fvrun's other threads come and go:
// the kernel's parent-death signal is tied to the thread that started CMD,
// so that is fvrun's main thread (whose children the kernel lists).
func TestCMDOutlivesFvrunsThreads(t *testing.T) { // row 12, rationale 6절 5
	// No -max: the limit counts from fvrun's start, and the churn makes
	// everything before CMD slow; under load a short one passed before CMD
	// started (F6). What ends threads is seen in /proc, not waited for.
	f := startFv(t, setup{env: []string{"FVRUN_TEST_CHURN=1"}}, fvrunArgs(nil, fixtureArgv("pid", "hang")...))
	p := f.pid()
	fvrunPid := f.cmd.Process.Pid
	// A read that fails is not "no threads": it would count every one as
	// ended (review #128 r1). It fails the test; so does fvrun ending, the
	// way it would if CMD died.
	gone := 0
	tasks := func() map[string]bool {
		t.Helper()
		ents, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", fvrunPid))
		if err != nil {
			t.Fatalf("fvrun's threads (%d of them seen ending): %v", gone, err)
		}
		m := map[string]bool{}
		for _, e := range ents {
			m[e.Name()] = true
		}
		return m
	}
	began, seen := time.Now(), tasks()
	for until := time.Now().Add(bound); gone < threadsGone; time.Sleep(time.Millisecond) {
		now := tasks()
		for tid := range seen {
			if !now[tid] {
				gone++
			}
		}
		seen = now
		if time.Now().After(until) {
			t.Fatalf("%d of fvrun's threads ended in %v, want %d", gone, bound, threadsGone)
		}
	}
	t.Logf("%d of fvrun's threads ended in %v while CMD ran", gone, time.Since(began).Round(time.Millisecond))
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p)); err != nil {
		t.Errorf("CMD %d is gone after fvrun's threads ended: %v", p, err)
	} else if _, rest, _ := strings.Cut(string(b), ") "); strings.HasPrefix(rest, "Z") {
		t.Errorf("CMD %d ended when fvrun's threads did: %s", p, b)
	}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", fvrunPid, fvrunPid)); err != nil {
		t.Logf("which thread started CMD is not checked: %v", err)
	} else if !slices.Contains(strings.Fields(string(b)), strconv.Itoa(p)) {
		t.Errorf("CMD %d is not a child of fvrun's main thread (its children: %q)", p, b)
	}
	f.cmd.Process.Signal(syscall.SIGTERM)
	f.wait()
	f.wantCode(exitStopped)
	f.nothingLeft()
}

// threadsGone: how many of fvrun's threads TestCMDOutlivesFvrunsThreads
// sees end while CMD runs. A CMD started from one of them would die with
// it (Pdeathsig follows the thread that forked).
const threadsGone = 1000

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
// changed hands would be (its parents are read again first).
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
			env := []string{pathEnv}
			if listed {
				env = append(env, "FVRUN_TEST_STRANGER="+strconv.Itoa(c.Process.Pid))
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

func TestNotRun(t *testing.T) { // rows 19b, 26; 3절 the exit codes
	for _, c := range []struct {
		name string
		args []string
		code int
		say  string
	}{
		{"not found", fvrunArgs(nil, "/nonexistent/x"), exitNotRun, "no such file or directory: ran nothing"},
		{"not in PATH", fvrunArgs(nil, "fvrun-no-such-command"), exitNotRun, "not found in $PATH: ran nothing"},
		{"a directory", fvrunArgs(nil, os.TempDir()), exitNotRun, "ran nothing"},
		{"the limit passes before CMD starts", fvrunArgs([]string{"-max", "1e-9"}, fixtureArgv("pid")...), exitNotRun, "the limit passed before CMD started: ran nothing"},
		{"no command", nil, exitUsage, "no command"},
		{"-run to a directory that is not there", fvrunArgs([]string{"-run", "/nonexistent/run"}, fixtureArgv("pid")...), exitNotRun, "the run's lock /nonexistent/run/.fg.gate: no such file or directory: ran nothing"},
		{"-run with no DIR is not -run left out (review #117 r1)", fvrunArgs([]string{"-run", ""}, fixtureArgv("pid")...), exitUsage, "invalid value \"\" for flag -run: no DIR"},
		{"-note without -run", fvrunArgs([]string{"-note", "x"}, "/bin/true"), exitUsage, "-note needs -run"},
		{"-note with no TEXT", fvrunArgs([]string{"-run", "/nonexistent/run", "-note", ""}, "/bin/true"), exitUsage, "invalid value \"\" for flag -note: no TEXT"},
		{"-tail without -note", fvrunArgs([]string{"-run", "/nonexistent/run", "-tail", "stderr"}, "/bin/true"), exitUsage, "-tail needs -note"},
		{"-tail of no stream fvrun keeps", fvrunArgs([]string{"-run", "/nonexistent/run", "-note", "x", "-tail", "both"}, "/bin/true"), exitUsage, "invalid value \"both\" for flag -tail: stderr or stdout"},
		{"-tail with no stream", fvrunArgs([]string{"-run", "/nonexistent/run", "-note", "x", "-tail", ""}, "/bin/true"), exitUsage, "invalid value \"\" for flag -tail: stderr or stdout"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := runFv(t, setup{}, c.args)
			f.wantCode(c.code)
			f.nothingLeft()
			if len(f.all) != 0 {
				t.Errorf("CMD ran: %q", f.all)
			}
			if !strings.Contains(f.stderr(), c.say) {
				t.Errorf("fvrun said %q, want %q in it", f.stderr(), c.say)
			}
		})
	}
	for _, m := range []string{"9e9", "1e10", "1e300", "inf", "+Inf", "NaN", "9223372037", "0", "-1", "abc", "", "86400.001"} {
		t.Run("-max "+m, func(t *testing.T) {
			f := runFv(t, setup{}, fvrunArgs([]string{"-max", m}, fixtureArgv("pid")...))
			f.wantCode(exitUsage)
			f.nothingLeft()
			if len(f.all) != 0 {
				t.Errorf("CMD ran: %q", f.all)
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
	o, err = parse([]string{"-run", "d", "a"}, began)
	if err != nil || o.runDir != "d" {
		t.Errorf("-run: %+v, %v", o, err)
	}
	o, err = parse([]string{"-run", "d", "-note", "cli g: x", "-tail", "stdout", "a"}, began)
	if err != nil || o.note != "cli g: x" || o.tail != "stdout" {
		t.Errorf("-note, -tail: %+v, %v", o, err)
	}
	if o, err := parse([]string{"-run", "", "a"}, began); err == nil {
		t.Errorf("-run \"\" was taken: %+v", o)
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
func TestLateFork(t *testing.T) { // row 22
	parallelRuns(t, 200, func(t *testing.T, k int) {
		d := fmt.Sprintf("%dms", k%21)
		f := runFv(t, setup{}, fvrunArgs(nil, fixtureArgv("spawn", "same", "{", "sleep", d, "spawn", "same", "{", "pid", "hang", "}", "exit", "0", "}", "exit", "0")...))
		f.wantCode(0)
		f.nothingLeft()
	})
}

// A process whose main thread has exited while another thread lives.
func TestMainThreadExited(t *testing.T) { // row 23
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
}

// /proc that is not this process's: nothing runs.
func TestProcIsNotOurs(t *testing.T) { // row 29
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

// chainRan: the chain forked (its first child reported), and no fork failed.
func chainRan(t *testing.T, f *fv) {
	t.Helper()
	if f.lineCount("chain") != 1 || f.lineCount("clonefail") != 0 {
		t.Errorf("the chain did not run as a chain: report %q", f.lines)
	}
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
// CMD's group, is ended, not left to run out: by the group KILL in one step
// in the kernel. It forks faster than the table can be read, so it may get
// no TERM at all (rationale 13-7 1).
func TestForkChain(t *testing.T) { // row 24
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
				chainRan(t, f)
			}
		})
	}
}

// As on a kernel before 6.9 (no group signal): the chain may be missed, and
// then fvrun says so (123). Never 0 with the chain alive.
func TestForkChainWithoutGroupSignal(t *testing.T) { // row 25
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
		chainRan(t, f)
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
func TestStdio(t *testing.T) { // row 28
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
	// A descriptor closed when fvrun starts is not handed on closed: Go's
	// runtime opens /dev/null for a closed 0, 1 or 2 before main, so CMD
	// gets /dev/null there and the others unchanged (review #104 r1).
	// CMD is sh: a Go CMD would open /dev/null for itself.
	for closed := 0; closed < 3; closed++ {
		t.Run(fmt.Sprintf("%d closed", closed), func(t *testing.T) {
			in, out, errf := tempFile(t), tempFile(t), tempFile(t)
			to := 1 // where CMD says what it has
			if closed == 1 {
				to = 2
			}
			f := runFv(t, setup{role: "closed", env: []string{"FVRUN_TEST_CLOSED=" + strconv.Itoa(closed)}, stdin: in, stdout: out, stderr: errf},
				fvrunArgs(nil, "/bin/sh", "-c", fmt.Sprintf(`s=$(for n in 0 1 2; do readlink /proc/$$/fd/$n || echo closed; done); echo $s >&%d`, to)))
			f.wantCode(0)
			said := f.stdout()
			if to == 2 {
				said = f.stderr()
			}
			want := []string{in.Name(), out.Name(), errf.Name()}
			want[closed] = "/dev/null"
			if got := strings.Fields(said); !slices.Equal(got, want) {
				t.Errorf("CMD's 0, 1, 2 are %q, want %q", got, want)
			}
		})
	}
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

// 300 children that ignore TERM (half in groups of their own) and a stopped
// one: all started, all ready, and all ended. Each is reported twice
// (started, kid), on a report pipe of 8 KiB, with pids wide enough that the
// report is more than the pipe holds (7 digits: 8,428 bytes), which fvrun's
// wait must read while fvrun runs (review #151 r3). The pipe is what the
// kernel made of 8 KiB (review #165 r1: on a bigger page it is bigger).
func TestManyLeft(t *testing.T) {
	const size = 8 << 10
	probe, err := reportPipe(size)
	if err != nil {
		t.Fatal(err)
	}
	syscall.Close(probe.r)
	syscall.Close(probe.w)
	// 301 lines "started N" and 301 "kid N", N width digits at least.
	width := (probe.capacity/301-len("started \nkid \n"))/2 + 1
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
			s := setup{env: []string{"FVRUN_TEST_GRACE=300ms,5s", pathEnv}, report: size}
			f := runFv(t, s, fvrunArgs([]string{"-max", c.max}, fixtureArgv(append([]string{"width", strconv.Itoa(width)}, c.steps...)...)...))
			f.wantCode(c.code)
			f.nothingLeft()
			// 301 pids reported when they started, each once, and the same
			// 301 once ready, the stopped one too (review #148 r3: with no
			// PATH its sleep did not start, and the test passed; #151 r1: a
			// sleep that ended at once was counted; #165 r1: with no
			// "started" line the count passed, and cleanup lost what it
			// was to own).
			// A pid is a positive number (review #169 r1: "123x" is no one,
			// and nothing owns it).
			started, ready, bytes := map[int]int{}, map[int]int{}, 0
			var failed []string
			for _, l := range f.all {
				bytes += len(l) + 1
				if p, ok := strings.CutPrefix(l, "started "); ok {
					count(started, p, &failed, l)
				} else if p, ok := strings.CutPrefix(l, "kid "); ok {
					count(ready, p, &failed, l)
				} else if strings.HasPrefix(l, "many: ") || strings.HasPrefix(l, "stopkid: ") {
					failed = append(failed, l)
				}
			}
			if !onceEach(started, 301) || !onceEach(ready, 301) || !maps.Equal(started, ready) || failed != nil {
				t.Errorf("started %d pids (%d lines), ready %d (%d lines), the same: %v; want 301 each, once, the same; failed: %q",
					len(started), sum(started), len(ready), sum(ready), maps.Equal(started, ready), failed)
			}
			if bytes <= f.capacity {
				t.Errorf("the report is %d bytes, not more than its pipe holds (%d): fvrun's wait is not made to read while fvrun runs", bytes, f.capacity)
			}
		})
	}
}

// count counts pid p in m when it is a positive number; else line is failed.
func count(m map[int]int, p string, failed *[]string, line string) {
	if pid, err := strconv.Atoi(p); err == nil && pid > 0 {
		m[pid]++
	} else {
		*failed = append(*failed, line)
	}
}

// onceEach: n keys, each counted once.
func onceEach(m map[int]int, n int) bool {
	return len(m) == n && sum(m) == n
}

func sum(m map[int]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// A report pipe that cannot be made as asked leaves no descriptor open
// (review #165 r1): 2^31+1 bytes is more than any pipe, and F_SETPIPE_SZ
// says EINVAL, after the pipe was made (review #169 r1: a failure before
// it, as of pipe2, made the same check pass).
func TestAReportPipeThatFailsLeavesNothingOpen(t *testing.T) {
	before := pipesOpen(t)
	if _, err := reportPipe(1<<31 + 1); !errors.Is(err, syscall.EINVAL) || !strings.HasPrefix(err.Error(), "F_SETPIPE_SZ ") {
		t.Fatalf("a report pipe of 2^31+1 bytes: %v, want F_SETPIPE_SZ's EINVAL", err)
	}
	if after := pipesOpen(t); !maps.Equal(before, after) {
		t.Errorf("pipes open before %v, after %v", before, after)
	}
}

// pipesOpen: this process's descriptors on pipes, by number.
func pipesOpen(t *testing.T) map[string]string {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, e := range ents {
		if l, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(l, "pipe:") {
			m[e.Name()] = l
		}
	}
	return m
}

// --- reviews #95 r1-r3, rationale 13-4 ---

// CMD ends while fvrun is held up (stopped) past its limit; let go, fvrun
// sees CMD's end and the limit at once: 124, every time. The limit is judged
// when fvrun sees the end (exitCode, review #95 r1).
func TestALateEndIsTheLimit(t *testing.T) {
	parallelRuns(t, 16, func(t *testing.T, k int) {
		goOn := filepath.Join(t.TempDir(), "go")
		f := startFv(t, setup{}, fvrunArgs([]string{"-max", "0.5"}, fixtureArgv("pid", "waitfile", goOn, "exit", "0")...))
		p := f.pid()
		if err := f.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(f.began.Add(700 * time.Millisecond)))
		os.WriteFile(goOn, nil, 0o600)
		f.waitGone(p) // CMD has ended (fvrun, stopped, has not seen it)
		f.cmd.Process.Signal(syscall.SIGCONT)
		f.wait()
		f.wantCode(exitLimit)
		f.nothingLeft()
	})
}

// ends: a signal wins over the limit, and what was seen stays seen: a read
// does not lose the signal (rationale 13-3; review #95 r3: a check took the
// pending TERM off the channel and the next one did not see it).
func TestEndsKeepWhatTheySaw(t *testing.T) {
	past, future := time.Now().Add(-time.Second), time.Now().Add(time.Hour)
	signaled := func() chan os.Signal {
		c := make(chan os.Signal, 1)
		c <- syscall.SIGTERM
		return c
	}
	for _, c := range []struct {
		name     string
		sigs     chan os.Signal
		deadline time.Time
		want     cause
	}{
		{"nothing", make(chan os.Signal, 1), future, none},
		{"the limit", make(chan os.Signal, 1), past, limit},
		{"a signal", signaled(), future, stopped},
		{"a signal and the limit", signaled(), past, stopped},
	} {
		e := &ends{sigs: c.sigs, deadline: c.deadline}
		for k := 0; k < 3; k++ {
			if got := e.cause(); got != c.want {
				t.Errorf("%s, read %d: %v, want %v", c.name, k+1, got, c.want)
			}
		}
	}
}

// Each process gets TERM once, before KILL (fresh; rationale 13-4): seven
// roles that catch TERM and live on until KILL. CMD; one in CMD's group;
// one that leaves CMD's group at its TERM; a leader of a group of its own; a
// group of two, its leader and a member; one in a session of its own. With
// the group signal and without it (a kernel before 6.9), with reads of the
// table that fail at first or leave out half each time, by the limit and by
// a signal. Every role reports, each from a pid of its own, before anything
// is said of the TERMs (review #95 r2, r3).
func TestEachProcessGetsOneTERM(t *testing.T) {
	roles := []string{"cmd", "same", "mover", "lead", "glead", "gkid", "sess"}
	steps := []string{"catch", "me", "cmd",
		"spawn", "same", "{", "catch", "me", "same", "hang", "}",
		"spawn", "same", "{", "catchleave", "me", "mover", "hang", "}",
		"spawn", "group", "{", "catch", "me", "lead", "hang", "}",
		"spawn", "group", "{", "catch", "me", "glead", "spawn", "same", "{", "catch", "me", "gkid", "hang", "}", "hang", "}",
		"spawn", "session", "{", "catch", "me", "sess", "hang", "}",
		"hang"}
	for _, reads := range []string{"", "FVRUN_TEST_NO_GROUP=1", "FVRUN_TEST_FAIL_TABLE=3", "FVRUN_TEST_FLAKY_TABLE=1"} {
		for _, by := range []string{"limit", "signal"} {
			t.Run(fmt.Sprintf("%s by %s", orElse(reads, "the table as it is"), by), func(t *testing.T) {
				t.Parallel()
				env := []string{"FVRUN_TEST_GRACE=500ms,5s"}
				if reads != "" {
					env = append(env, reads)
				}
				for k := 0; k < 2; k++ {
					max, code := "20", exitStopped
					if by == "limit" {
						max, code = "3", exitLimit // the seven are there long before
					}
					f := startFv(t, setup{env: env}, fvrunArgs([]string{"-max", max}, fixtureArgv(steps...)...))
					for _, r := range roles {
						f.next(r + " ")
					}
					if by == "signal" {
						f.cmd.Process.Signal(syscall.SIGTERM)
					}
					f.wait()
					f.wantCode(code)
					f.nothingLeft()
					f.oneTERMEach(fmt.Sprintf("run %d", k), roles...)
					if n := len(slices.DeleteFunc(slices.Clone(f.all), func(l string) bool { return !strings.HasPrefix(l, "sig ") })); n != len(roles) {
						t.Errorf("run %d: %d signals reported, want %d TERMs (report %q)", k, n, len(roles), f.all)
					}
				}
			})
		}
	}
}

func orElse(s, ifEmpty string) string {
	if s == "" {
		return ifEmpty
	}
	return s
}

// Every descriptor limit from 3 to 40 (fvrun's own, from its start): fvrun
// refuses before the start (125) or runs CMD and ends what it leaves in
// order, each with one TERM. Never 123, never a crash of the Go runtime
// (whose poller opens with the first timer: lazy), nothing left. And the
// limits that run CMD are all those from one on (rationale 13-3: the first
// count of lazy and spare was wrong twice, in the prototype; this walk is
// what holds the numbers).
func TestEveryDescriptorLimit(t *testing.T) {
	for _, c := range []struct {
		name  string
		max   string
		steps []string
		code  int
		roles []string
	}{
		{"CMD ends, leaves two", "20", []string{"spawn", "session", "{", "termexit", "me", "sess", "hang", "}", "spawn", "group", "{", "termexit", "me", "lead", "hang", "}", "me", "cmd", "exit", "0"}, 0, []string{"sess", "lead"}},
		{"the limit", "1", []string{"termexit", "me", "cmd", "hang"}, exitLimit, []string{"cmd"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ran := make([]bool, 41)
			parallelRuns(t, 38, func(t *testing.T, k int) {
				n := k + 3
				f := runFv(t, setup{env: []string{"FVRUN_TEST_NOFILE=" + strconv.Itoa(n), "FVRUN_TEST_GRACE=2s,5s"}}, fvrunArgs([]string{"-max", c.max}, fixtureArgv(c.steps...)...))
				f.nothingLeft()
				switch f.code {
				case exitNotRun:
					if len(f.all) != 0 {
						t.Errorf("limit %d: 125, but CMD ran: %q", n, f.all)
					}
					if !strings.Contains(f.stderr(), "too few descriptors") {
						t.Errorf("limit %d: 125 for another reason: %s", n, f.stderr())
					}
				case c.code:
					ran[n] = true
					f.oneTERMEach(fmt.Sprintf("limit %d", n), c.roles...)
				default:
					t.Errorf("limit %d: exit %d (signal %v), want 125 or %d; stderr: %s", n, f.code, f.sig, c.code, f.stderr())
				}
			})
			first := slices.Index(ran, true)
			if first < 0 {
				t.Fatal("CMD ran at no limit up to 40")
			}
			for n := first; n <= 40; n++ {
				if !ran[n] {
					t.Errorf("CMD ran at limit %d, not at %d", first, n)
				}
			}
			t.Logf("CMD runs from a limit of %d", first)
		})
	}
}

// Review #171 r1: what the coverage writer takes is measured in the
// probe's own environment, not the test's: a GODEBUG that makes every
// process of this binary say more, and a variable too big for any command
// (the kernel takes at most 128 KiB in one), change nothing.
func TestCoverExitTakesItsOwnEnvironment(t *testing.T) {
	want, err := coverExit()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ k, v string }{{"GODEBUG", "inittrace=1"}, {"FVRUN_TEST_PADDING", strings.Repeat("z", 7_000_000)}} {
		t.Run(c.k, func(t *testing.T) {
			t.Setenv(c.k, c.v)
			if got, err := coverExit(); got != want || err != nil {
				t.Errorf("with %s set: %d (%v), want %d", c.k, got, err, want)
			}
		})
	}
}

// TestNofileOverTheHardLimitIsSaid run as review #176 r2 and r3 ran it:
// the test binary under hard and soft limits of 42, given descriptors 3 to
// 26, then 3 to 32, by its parent. With 3 to 26 each of the five cases
// runs (review #176 r2: with what a case gave kept open to the end, the
// last was a skip, and the run still passed). With 3 to 32 there is no
// room for every case: each that has none is a skip that says why, none
// fails, nothing panics (review #176 r3: an EMFILE at the output file's
// open panicked in the cleanup, exit 2).
// The runs need a hard limit of 42 or more, the caller's: under a lower
// one they cannot be made, and that is a skip that says so; so is a
// caller whose soft limit leaves no room to give the descriptors or start
// the run (review #188 r1: under hard and soft limits of 40, 3 to 26
// failed with EPERM, and 3 to 32 with EMFILE before the shell started).
func TestTheLimitCasesUnderGivenDescriptors(t *testing.T) {
	if exe == "" {
		t.Skip("no /proc: the test binary cannot be found")
	}
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
		t.Fatal(err)
	}
	if r.Max < 42 {
		t.Skipf("the caller's hard limit on descriptors is %d: these runs are made under 42", r.Max)
	}
	room := setup{skipEMFILE: true}
	for _, c := range []struct {
		last  int  // descriptors 3 to last are given
		skips bool // a case may be a skip, with its reason
	}{{26, false}, {32, true}} {
		t.Run(fmt.Sprintf("3 to %d given", c.last), func(t *testing.T) {
			var files []*os.File
			for range c.last - 2 {
				f, err := os.Open(os.DevNull)
				if err != nil {
					room.failed(t, fmt.Sprintf("descriptors 3 to %d to give the run", c.last), err)
				}
				defer f.Close()
				files = append(files, f)
			}
			cmd := exec.Command(exe, "limitrun", "-test.run=^TestNofileOverTheHardLimitIsSaid$", "-test.v", "-test.count=1")
			cmd.Env = append(os.Environ(), "FVRUN_TEST_GIVEN_LAST="+strconv.Itoa(c.last))
			cmd.ExtraFiles = files
			var b bytes.Buffer
			cmd.Stdout, cmd.Stderr = &b, &b
			if err := cmd.Start(); err != nil {
				room.failed(t, fmt.Sprintf("the start of the run given descriptors 3 to %d", c.last), err)
			}
			err := cmd.Wait()
			text := b.String()
			ran := strings.Count(text, "--- PASS: TestNofileOverTheHardLimitIsSaid/")
			skipped := strings.Count(text, "--- SKIP: TestNofileOverTheHardLimitIsSaid/")
			switch {
			case err != nil:
				t.Errorf("the run: %v\n%s", err, text)
			case !c.skips && (ran != 5 || skipped != 0):
				t.Errorf("%d cases ran and %d were skips, want 5 and 0\n%s", ran, skipped, text)
			case c.skips && (ran+skipped != 5 || strings.Count(text, "too few free descriptors") < skipped):
				t.Errorf("%d cases ran and %d were skips, want 5 in all, each skip with its reason\n%s", ran, skipped, text)
			}
			t.Logf("%d ran, %d skips", ran, skipped)
		})
	}
}

// Under a caller hard limit below 42, or a soft limit without room for
// 3 to 32 given descriptors, TestTheLimitCasesUnderGivenDescriptors skips
// with its reason rather than failing (review #188 r1; repeat: encode
// #176 r1).
func TestTheLimitCasesRespectTheCallersLimits(t *testing.T) {
	if exe == "" {
		t.Skip("no /proc: the test binary cannot be found")
	}
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
		t.Fatal(err)
	}
	t.Run("hard 40", func(t *testing.T) {
		if r.Max < 40 {
			t.Skipf("the caller's hard limit on descriptors is %d: need 40", r.Max)
		}
		cmd := exec.Command(exe, "rlimit", "40", "40", "-test.run=^TestTheLimitCasesUnderGivenDescriptors$", "-test.v", "-test.count=1")
		var b bytes.Buffer
		cmd.Stdout, cmd.Stderr = &b, &b
		if err := cmd.Start(); err != nil {
			setup{skipEMFILE: true}.failed(t, "the start of the hard 40 run", err)
		}
		err := cmd.Wait()
		text := b.String()
		if err != nil || !strings.Contains(text, "--- SKIP: TestTheLimitCasesUnderGivenDescriptors ") || !strings.Contains(text, "hard limit on descriptors is 40") || strings.Contains(text, "--- FAIL:") {
			t.Fatalf("the run: %v, want a skip saying the hard limit is 40\n%s", err, text)
		}
	})
	t.Run("soft 32", func(t *testing.T) {
		if r.Max < 42 {
			t.Skipf("the caller's hard limit on descriptors is %d: need 42", r.Max)
		}
		cmd := exec.Command(exe, "rlimit", "32", "42", "-test.run=^TestTheLimitCasesUnderGivenDescriptors$", "-test.v", "-test.count=1")
		var b bytes.Buffer
		cmd.Stdout, cmd.Stderr = &b, &b
		if err := cmd.Start(); err != nil {
			setup{skipEMFILE: true}.failed(t, "the start of the soft 32 run", err)
		}
		err := cmd.Wait()
		text := b.String()
		if err != nil || !strings.Contains(text, "--- SKIP: TestTheLimitCasesUnderGivenDescriptors/3_to_32_given") || !strings.Contains(text, "too few free descriptors") || strings.Contains(text, "--- FAIL:") {
			t.Fatalf("the run: %v, want 3_to_32_given to skip for too few free descriptors\n%s", err, text)
		}
	})
}

// A setup of fvrun that fails once the report pipe is made closes both of
// the pipe's ends, whether the failure returns an error (GOTMPDIR is a
// file so newTempFile fails instead of t.TempDir ending the test) or
// exits the test directly before fvrun starts (review #188 r1; repeat:
// encode #176 r3).
func TestASetupThatFailsClosesItsPipe(t *testing.T) {
	if mode := os.Getenv("FVRUN_TEST_SETUP_FAILS"); mode != "" {
		before := pipesOpen(t)
		t.Cleanup(func() { // the last to run: after startFv's
			left := 0
			for fd, l := range pipesOpen(t) {
				if before[fd] != l {
					left++
				}
			}
			fmt.Printf("report pipe ends left open: %d\n", left)
		})
		switch mode {
		case "output":
			startFv(t, setup{}, []string{"--", "true"})
		case "abort":
			startFv(t, setup{beforeStart: func() { t.Fatal("setup aborted") }}, []string{"--", "true"})
		default:
			t.Fatalf("unknown FVRUN_TEST_SETUP_FAILS mode %q", mode)
		}
		return
	}
	if exe == "" {
		t.Skip("no /proc: the test binary cannot be found")
	}
	t.Run("output file fails", func(t *testing.T) {
		notDir := filepath.Join(t.TempDir(), "a-file")
		if err := os.WriteFile(notDir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "GOTMPDIR=") || strings.HasPrefix(kv, "FVRUN_TEST_SETUP_FAILS=")
		})
		cmd := exec.Command(exe, "-test.run=^TestASetupThatFailsClosesItsPipe$", "-test.v", "-test.count=1")
		cmd.Env = append(env, "FVRUN_TEST_SETUP_FAILS=output", "GOTMPDIR="+notDir)
		out, err := cmd.CombinedOutput()
		text := string(out)
		if err == nil || !strings.Contains(text, "fvrun's output file: ") {
			t.Errorf("the run: %v, want a failure at fvrun's output file\n%s", err, text)
		}
		if !strings.Contains(text, "report pipe ends left open: 0\n") {
			t.Errorf("the failed setup left its report pipe open\n%s", text)
		}
	})
	t.Run("setup aborts before start", func(t *testing.T) {
		env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "FVRUN_TEST_SETUP_FAILS=")
		})
		cmd := exec.Command(exe, "-test.run=^TestASetupThatFailsClosesItsPipe$", "-test.v", "-test.count=1")
		cmd.Env = append(env, "FVRUN_TEST_SETUP_FAILS=abort")
		out, err := cmd.CombinedOutput()
		text := string(out)
		if err == nil || !strings.Contains(text, "setup aborted") {
			t.Errorf("the run: %v, want setup aborted\n%s", err, text)
		}
		if !strings.Contains(text, "report pipe ends left open: 0\n") {
			t.Errorf("the aborted setup left its report pipe open\n%s", text)
		}
	})
}

// Review #171 r1: a limit that, with what the coverage writer takes, is
// over the hard limit is said, with both, and nothing runs (it was a panic
// of Setrlimit's, EINVAL). Review #171 r2: with the numbers it found. Under
// a hard limit H (hardnofile: 42, or 16 under the test's own), H-2 asked
// for: whatever is open below H-2, H-2, H-1 and H are free (none can be H
// or over; hardnofile closes every descriptor from 10 on, review #176 r1:
// 40, 41 or 42 given to the test made it 44), so the 3 more the writer
// takes need a soft limit of H+1. The same with H-2, H-1 and H given to
// it, each and all.
func TestNofileOverTheHardLimitIsSaid(t *testing.T) {
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
		t.Fatal(err)
	}
	// A child given descriptors up to H takes free numbers above H while it
	// forks (os/exec moves the given ones through them: 6 at most here), so
	// H leaves 16 under the test's own hard limit.
	hard := min(42, int(r.Max)-16)
	if hard < 13 {
		// fvrun needs 0 to 2 and 9 open, and the case 10 and over free.
		t.Skipf("the test's hard limit is %d: this case needs 29 or more (H, 13 at least, and 16 above it to fork)", r.Max)
	}
	// given opens what a case gives fvrun; each is closed when that case
	// ends (review #176 r2: kept open to the end of the test, they took
	// the room the last case needs to fork).
	given := func(t *testing.T, fds ...int) map[int]*os.File {
		m := map[int]*os.File{}
		for _, fd := range fds {
			f, err := os.Open(os.DevNull)
			if err != nil {
				setup{skipEMFILE: true}.failed(t, "a descriptor to give fvrun", err)
			}
			t.Cleanup(func() { f.Close() })
			m[fd] = f
		}
		return m
	}
	// The numbers the case counts on, given to it, each and all.
	slots := []int{hard - 2, hard - 1, hard}
	type gave struct {
		name  string
		slots []int
	}
	cases := []gave{{"none given", nil}}
	for _, fd := range slots {
		cases = append(cases, gave{fmt.Sprintf("%d given", fd), []int{fd}})
	}
	cases = append(cases, gave{fmt.Sprintf("%v given", slots), slots})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := []string{"FVRUN_TEST_HARDNOFILE=" + strconv.Itoa(hard), "FVRUN_TEST_NOFILE=" + strconv.Itoa(hard-2), coverExitEnv + "=3", "GOCOVERDIR=" + t.TempDir()}
			f := runFv(t, setup{only: true, role: "hardnofile", env: env, files: given(t, c.slots...), skipEMFILE: true}, fvrunArgs(nil, fixtureArgv("pid")...))
			f.wantCode(nofileOverHard)
			want := fmt.Sprintf("test: FVRUN_TEST_NOFILE=%d and the 3 free descriptors the coverage writer takes at exit need a soft limit of %d, over the hard limit %d\n", hard-2, hard+1, hard)
			if got := f.stderr(); got != want {
				t.Errorf("stderr %q, want %q", got, want)
			}
			if len(f.all) != 0 {
				t.Errorf("CMD ran: %q", f.all)
			}
		})
	}
}

// No KILL grace at all: the end that the KILL brings is waited for (20ms)
// before anything is called left, so it is an end, not 123 (review #95 r1:
// an end during the last read of the table was 123).
func TestAnEndAtTheLastKILL(t *testing.T) {
	for k := 0; k < 5; k++ {
		f := runFv(t, setup{env: []string{"FVRUN_TEST_GRACE=100ms,0s"}}, fvrunArgs([]string{"-max", "0.2"}, fixtureArgv("ignterm", "pid", "hang")...))
		f.wantCode(exitLimit)
		f.nothingLeft()
	}
}

// fvrun is process 1 (of a pid namespace of its own): what left CMD's
// session is found below it all the same, gets TERM, and is ended.
func TestFvrunIsOne(t *testing.T) {
	uid := []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}
	gid := []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}
	sys := &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS, UidMappings: uid, GidMappings: gid, Setpgid: true}
	f := startFvOrSkip(t, setup{role: "pid1", sys: sys, env: []string{"FVRUN_TEST_GRACE=300ms,300ms"}},
		fvrunArgs([]string{"-max", "0.3"}, fixtureArgv("spawn", "session", "{", "catch", "me", "kid", "hang", "}", "hang")...))
	f.wait()
	f.wantCode(exitLimit)
	f.nothingLeft()
	f.oneTERMEach("the child in a session of its own", "kid")
}

// When fvrun leaves something (123), the test's cleanup ends it: a stopped
// child that CMD started is reported, owned, killed, and the report ends
// (review #95 r2: it stayed stopped after the test).
func TestCleanupEndsWhatFvrunLeft(t *testing.T) {
	f := runFv(t, setup{env: []string{"FVRUN_TEST_MISS_TABLE=1", "FVRUN_TEST_NO_GROUP=1", "FVRUN_TEST_GRACE=100ms,100ms", pathEnv}},
		fvrunArgs([]string{"-max", "0.3"}, fixtureArgv("stopkid", "hang")...))
	f.wantCode(exitLeft)
	kid := f.next("kid ")
	f.cleanup() // fails the test if the report does not end
	if !t.Failed() && len(f.owned) != 0 {
		t.Errorf("kid %s: still owned after cleanup", kid)
	}
}

// A child that changes right after its stat was read is not ready (review
// #151 r3, #163 r1). One that ends: its command line then reads "" and its
// SigIgn stays, which looked like a child past its start that ignores TERM.
// One stopped that goes on: its state was read once. Each is told as what
// it is: an end is an error at once, a state not yet the one wanted is a
// why to look again (review #163 r2). The child is this
// test binary's fixture, no program found by PATH (review #163 r1: a
// wrapper's sleep was left).
func TestAChildThatChangesAfterItsStatIsNotReady(t *testing.T) {
	term := uint64(1) << (syscall.SIGTERM - 1)
	for _, c := range []struct {
		name   string
		argv   []string
		start  bool // its start is the shell's exec, looked at
		state  byte
		change func(p *os.Process) // after the stat
		done   func(st byte, err error) bool
		want   string // what notReady says: an end (an error), or a state (a why)
	}{
		{"ends", append([]string{"/bin/sh", "-c", `exec "$0" "$@"`}, fixtureArgv("ignterm", "hang")...), true, 0,
			func(p *os.Process) { p.Kill() }, // not waited for: a zombie, as the fixture's are
			func(_ byte, err error) bool { return err != nil }, "an end"},
		{"goes on", fixtureArgv("hang"), false, 'T',
			func(p *os.Process) { p.Signal(syscall.SIGCONT) },
			func(st byte, err error) bool { return err == nil && st != 'T' }, "a state"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(c.argv[0], c.argv[1:]...)
			cmd.Env = coverEnv()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cmd.Process.Kill(); cmd.Wait() }()
			pid, start, ignored := cmd.Process.Pid, "", uint64(0)
			if c.start {
				start, ignored = strings.Join(c.argv, "\x00")+"\x00", term
			}
			if c.state == 'T' {
				cmd.Process.Signal(syscall.SIGSTOP)
			}
			if err := ready(pid, start, c.state, ignored); err != nil {
				t.Fatalf("before the change: %v", err)
			}
			statRead = func(int) {
				c.change(cmd.Process)
				for until := time.Now().Add(bound); time.Now().Before(until); time.Sleep(time.Millisecond) {
					if c.done(procState(pid)) {
						return
					}
				}
				t.Fatalf("pid %d did not change in %v", pid, bound)
			}
			defer func() { statRead = nil }()
			why, err := notReady(pid, start, c.state, ignored)
			if got := map[bool]string{true: "an end", false: "a state"}[err != nil]; got != c.want || err == nil && !strings.HasPrefix(why, "state ") {
				t.Errorf("changed after its stat: notReady says %q, %v; want %s", why, err, c.want)
			}
		})
	}
}

// A child that is started and never ready is the test's still: it was
// reported when it started (review #151 r2, #163 r1: reported only once
// ready, it was left stopped after the test). many's too (review #165 r1).
func TestCleanupEndsAChildThatIsNeverReady(t *testing.T) {
	for _, steps := range [][]string{{"stopkid"}, {"many", "3"}} {
		t.Run(steps[0], func(t *testing.T) {
			f := runFv(t, setup{env: []string{"FVRUN_TEST_MISS_TABLE=1", "FVRUN_TEST_NO_GROUP=1", "FVRUN_TEST_GRACE=100ms,100ms", pathEnv}},
				fvrunArgs([]string{"-max", "0.3"}, fixtureArgv(append(append([]string{"unready"}, steps...), "hang")...)...))
			f.wantCode(exitLeft)
			f.next(steps[0] + ": ")
			f.cleanup() // fails the test if the report does not end
			if !t.Failed() && len(f.owned) != 0 {
				t.Errorf("still owned after cleanup: %v", f.owned)
			}
		})
	}
}

// own takes a process only when its descriptor 9 is the report's write
// end: the read end of the same pipe is not enough (review #95 r2).
func TestOwnNeedsTheWriteEnd(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(r.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	f := &fv{t: t, pipe: fmt.Sprintf("pipe:[%d]", st.Ino), owned: map[int]int{}}
	defer func() {
		for _, fd := range f.owned {
			syscall.Close(fd)
		}
	}()
	for _, c := range []struct {
		name  string
		end   *os.File
		owned bool
	}{{"the read end", r, false}, {"the write end", w, true}} {
		cmd := exec.Command("sleep", "60")
		cmd.ExtraFiles = make([]*os.File, reportFD-2)
		cmd.ExtraFiles[reportFD-3] = c.end
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		f.own(cmd.Process.Pid)
		_, got := f.owned[cmd.Process.Pid]
		cmd.Process.Kill() // its own child, not reaped yet: the number is its
		cmd.Wait()
		if got != c.owned {
			t.Errorf("%s at 9: owned %v, want %v", c.name, got, c.owned)
		}
	}
}
