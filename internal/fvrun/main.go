//go:build linux && !mips && !mipsle && !mips64 && !mips64le

// Command fvrun runs one command in the foreground for the verify skill's fv:
//
//	fvrun [-max SECONDS] -- CMD ARGS...
//
// It imports the standard library only, nothing imports it, and only
// `fv up` builds it (into $FV_DIR/bin). The design is Shared
// factory-arch/factory/2026-12-01-fv-foreground (rationale.md 13,
// sketch/fvrun-split.go). This is U1a; -run (the run's locks) and -note,
// -tail (the transcript line) come with U1b and U1c.
//
// What a caller gets:
//
//  1. CMD's stdin, stdout, stderr and exit code, unchanged: fvrun's own
//     descriptors, nothing in between. But for a closed one: Go's runtime
//     opens /dev/null for a 0, 1 or 2 that is closed when fvrun starts,
//     before main (runtime/fds_unix.go), so CMD gets /dev/null there.
//  2. An end: at -max seconds (60 if not given), counted from fvrun's start,
//     CMD is ended and fvrun exits 124.
//  3. Nothing left: when fvrun returns, no process that CMD started runs,
//     wherever it went (another group, another session, its parent gone).
//     Or fvrun exits 123 and says so. "Nothing left" is the kernel's answer
//     (wait says there is no child), never a reading of the process table.
//  4. CMD ends with fvrun, however fvrun ends: a signal it can catch ends
//     CMD first (130); one it cannot (KILL) makes the kernel kill CMD.
//
// The shape: prep (all that can wait or fail) -> verdict (the one decision)
// -> syscall.ForkExec (the one fork) -> wait -> end -> exitCode (the one
// decision). The decisions are pure functions in decide.go.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// exitUsage: the arguments. -max not a number over 0 and up to 86400 (inf,
// NaN, 1e10 are refused, not run), or no command.
const exitUsage = 2

// Linux numbers the syscall package does not name. The same on every Linux
// Go builds for but MIPS (4424 and 4434 there, review #95 r1), which the
// build line leaves out.
const (
	sysPidfdSendSignal  = 424
	sysPidfdOpen        = 434
	prSetChildSubreaper = 36
)

// spare and lazy: how many descriptors are needed after the fork at one time
// (CMD's handle; two of: the listing of /proc, a stat file, a process's
// handle) and how many the Go runtime opens with its first timer (its
// poller: epoll and an eventfd; it dies if it cannot). The numbers are held
// by TestEveryDescriptorLimit, which walks every limit from 3 to 40, not by
// this comment.
const (
	spare = 3
	lazy  = 2
)

// Variables, not constants, for the tests only (TestMain sets them in the
// test binary that plays fvrun). The shipped binary reads no environment
// variable of its own.
var (
	termGrace = 5 * time.Second // after the first TERM round, before KILL
	killGrace = 5 * time.Second // after the first KILL round, before exitLeft
	groupFlag = uintptr(4)      // PIDFD_SIGNAL_PROCESS_GROUP (Linux 6.9); 0 in the "kernel before 6.9" tests
	table     = readTable       // the tests fail its Nth read and leave processes out
)

type options struct {
	deadline time.Time // -max, counted from fvrun's start
	argv     []string  // CMD ARGS...
}

const usage = "usage: fvrun [-max SECONDS (over 0, up to 86400)] -- CMD ARGS..."

// init: the main goroutine stays on the main thread for the life of the
// process. The kernel sends CMD its parent-death signal when the THREAD that
// started it ends, so CMD must be started from a thread that lives as long
// as the process does.
func init() { runtime.LockOSThread() }

// main: the arguments, then the signals (QUIT too, or Go's default, a stack
// dump and exit 2, would leave CMD's children; PIPE into a channel nobody
// reads, so that a write of fvrun's own to a closed stderr does not end it:
// Notify and not Ignore, as an ignored signal is inherited and CMD must
// start with the default), then the run.
func main() {
	o, err := parse(os.Args[1:], time.Now())
	if err != nil {
		fmt.Fprintf(os.Stderr, "fvrun: %v\n%s\n", err, usage)
		os.Exit(exitUsage)
	}
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	os.Exit(run(o, &ends{sigs: sigs, deadline: o.deadline}))
}

func parse(args []string, began time.Time) (options, error) {
	fs := flag.NewFlagSet("fvrun", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	secs := fs.Float64("max", 60, "")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	switch {
	case fs.NArg() == 0:
		return options{}, errors.New("no command")
	case !(*secs > 0 && *secs <= 86400): // NaN fails both
		return options{}, fmt.Errorf("-max %v: not over 0 and up to 86400 seconds", *secs)
	}
	return options{deadline: began.Add(time.Duration(*secs * float64(time.Second))), argv: fs.Args()}, nil
}

// ends is the two things that end a run from outside, both sticky: a signal
// read from the channel stays seen, a deadline that has passed stays passed.
// Any check, anywhere, any number of times, reads the same facts and loses
// none. sigs is read in two places only (13-6 3): cause, and the one wait in
// run (which sets got). Owned by the main goroutine.
type ends struct {
	sigs     <-chan os.Signal
	got      bool
	deadline time.Time
}

// cause: stopped if a signal has come (now or before), else limit if the
// deadline has passed, else none. Never blocks.
func (e *ends) cause() cause {
	if !e.got {
		select {
		case <-e.sigs:
			e.got = true
		default:
		}
	}
	switch {
	case e.got:
		return stopped
	case !time.Now().Before(e.deadline):
		return limit
	}
	return none
}

// plan is everything the fork needs, made by prep. After the verdict
// nothing is looked up, opened or waited for.
type plan struct {
	path  string
	argv  []string
	attr  *syscall.ProcAttr // Env, Files (0, 1, 2), Sys: Setsid, Pdeathsig KILL, PidFD &pidfd
	pidfd int               // CMD's handle, set by the fork
	limit <-chan struct{}   // closed at the deadline
}

// run is the whole life of one command. GATE and FORK are two statements
// next to each other; TestTheSourceKeepsItsRules fails when anything stands
// between them, when there is a second syscall.ForkExec, or when os/exec,
// os.StartProcess or os.FindProcess makes or finds a process anywhere in the
// package.
//
// syscall.ForkExec and not os/exec: the os package starts and waits a probe
// child of its own the first time it starts a process (review #95 r3), and
// exec.Command looks the path up (r2). The raw call does neither: between
// GATE and the clone is its own pipe2 and nothing else.
//
// Not promised (rationale 13-3): if fvrun is held up (stopped, not
// scheduled) between GATE and the clone, CMD is forked after the limit. It
// runs, is ended the usual way, and the code is 124.
func run(o options, e *ends) int {
	p, prepErr := prep(o, e)
	start, code, why := verdict(e.cause(), prepErr) // GATE
	if !start {
		if why != "" {
			say("%s: ran nothing", why)
		}
		return code
	}
	pid, err := syscall.ForkExec(p.path, p.argv, p.attr) // FORK
	if err != nil {
		say("%s: %v: ran nothing", p.path, err)
		return exitNotRun
	}
	done := reap(pid)

	var st syscall.WaitStatus
	select {
	case st = <-done:
	case <-p.limit:
	case <-e.sigs:
		e.got = true
	}
	because := e.cause() // once: whichever case woke the wait, a signal wins, then the limit, then CMD's own code

	left := end(os.Getpid(), p.pidfd, done)
	if left != "" {
		say("something of %s still runs after KILL (%s)", o.argv[0], left)
	}
	return exitCode(left != "", because, st)
}

// prep does everything that can wait or fail, in this order, and returns at
// its first failure. Whether that failure, the limit or a signal is the
// answer is verdict's to say, not prep's.
//
//  1. room(lazy), then the run's one timer, a FUNCTION timer that closes
//     plan.limit. The Go runtime opens its poller the first time a timer
//     goes on its heap or a file is opened, and dies if it cannot: it is
//     made to do that here, after a look that there is room, never after the
//     fork. (A channel timer goes on the heap only when something waits on
//     it: after the fork.)
//  2. What the kernel must give: /proc is this process's (an empty /proc or
//     another pid namespace's would make the table useless), this process
//     becomes the reaper of what CMD leaves, process handles (Linux 5.3):
//     every signal goes through one, there is no way by number to fall back
//     to.
//  3. (U1b: the run's locks. U1c: the kept stream's file.)
//  4. CMD's path (exec.LookPath: a lookup only, os/exec makes no process
//     here), the environment, the descriptors: plan.attr, whole. CMD leads
//     a session of its own: its own process group (KILL reaches the group in
//     one step) and no terminal (a Ctrl-C reaches fvrun only, which ends CMD
//     in order). The kernel KILLs it when fvrun dies, and hands over its
//     handle with the fork.
//  5. room(spare): the descriptors the ending needs can be had now.
func prep(o options, e *ends) (*plan, error) {
	if err := room(lazy); err != nil {
		return nil, err
	}
	limit := make(chan struct{})
	time.AfterFunc(time.Until(e.deadline), func() { close(limit) })

	if l, err := os.Readlink("/proc/self"); err != nil || l != strconv.Itoa(os.Getpid()) {
		return nil, errors.New("/proc is not this process's (not mounted, or another pid namespace's)")
	}
	if _, _, en := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); en != 0 {
		return nil, errors.New("cannot become the reaper of what CMD leaves (" + en.Error() + ")")
	}
	fd, _, en := syscall.RawSyscall(sysPidfdOpen, uintptr(os.Getpid()), 0, 0)
	if en == syscall.EMFILE || en == syscall.ENFILE {
		return nil, fmt.Errorf("too few descriptors to end what is started (pidfd_open: %v)", en)
	}
	if en != 0 {
		return nil, errors.New("the kernel gives no process handle (pidfd_open: " + en.Error() + "; Linux 5.3 or later is needed)")
	}
	syscall.Close(int(fd))

	path, err := exec.LookPath(o.argv[0])
	if err != nil {
		return nil, err
	}
	p := &plan{path: path, argv: o.argv, pidfd: -1, limit: limit}
	p.attr = &syscall.ProcAttr{
		Env:   os.Environ(),
		Files: []uintptr{0, 1, 2},
		Sys:   &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL, PidFD: &p.pidfd},
	}

	if err := room(spare); err != nil {
		return nil, err
	}
	return p, nil
}

// room: n more descriptors can be had now (opened and closed again; "/",
// not a dup: fvrun may have been given no descriptor at all).
func room(n int) error {
	var held []int
	defer func() {
		for _, fd := range held {
			syscall.Close(fd)
		}
	}()
	for i := 0; i < n; i++ {
		fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("too few descriptors to end what is started (%d more are needed: %v)", n, err)
		}
		held = append(held, fd)
	}
	return nil
}

// reap is the only wait in the process: Wait4(-1) in a loop. It sends CMD's
// status once and closes the channel when the kernel answers ECHILD: this
// process has no child. Because fvrun is the subreaper, every process CMD
// leaves behind becomes fvrun's child when its own parent ends, so "no
// child" is "nothing of CMD runs", exactly. Not a reading of /proc: a
// listing misses a process forked after the listing was taken, and a
// process whose main thread has exited reads as dead there. It starts right
// after the fork (with the raw fork there is no probe child of the os
// package to take). It never blocks on its channel (buffer of one, one
// send): otherwise ended children would pile up unreaped.
func reap(cmd int) <-chan syscall.WaitStatus {
	done := make(chan syscall.WaitStatus, 1)
	go func() {
		for {
			var ws syscall.WaitStatus
			p, err := syscall.Wait4(-1, &ws, 0, nil)
			switch {
			case err == syscall.ECHILD:
				close(done)
				return
			case err != nil: // EINTR
			case p == cmd:
				done <- ws
			}
		}
	}()
	return done
}

// end signals what is left, every 20ms, until done is closed (the kernel
// says no child is left) or the graces are over:
//
//	TERM, for termGrace: one(p, TERM) for each p of fresh(told, table()).
//	      Alone, never to a group, on every kernel.
//	KILL, for killGrace: CMD's group in one step in the kernel (groupFlag;
//	      a kernel before 6.9 has none), and one(p, KILL) for each p of
//	      table(). Every round: KILL any number of times is the same.
//
// The group signal is used with KILL only. That is why TERM cannot double:
// there is one way a TERM is sent, and fresh stands in front of it. A failed
// table read loses nothing but time: whether anything is left is never
// decided from it.
//
// Not promised (rationale 13-7): a process the table never showed during
// termGrace (forked after the last read, or forking and exiting faster than
// a read) gets no TERM, only KILL.
func end(self, cmdfd int, done <-chan syscall.WaitStatus) (left string) {
	told := map[id]bool{}
	for t0 := time.Now(); time.Since(t0) <= termGrace; {
		ds, _ := table(self)
		for _, p := range fresh(told, ds) {
			one(self, p, syscall.SIGTERM)
		}
		if over(done, 20*time.Millisecond) {
			return ""
		}
	}
	for t0 := time.Now(); ; {
		ds, err := table(self)
		send(cmdfd, syscall.SIGKILL, groupFlag)
		for _, p := range ds {
			one(self, p, syscall.SIGKILL)
		}
		if over(done, 20*time.Millisecond) {
			return ""
		}
		// Only after a KILL and a wait for done: a slow read neither skips
		// the KILL nor hides an end (review #95 r1).
		if time.Since(t0) > killGrace {
			if err != nil {
				return "and the process table cannot be read: " + err.Error()
			}
			return "in the process table at the last KILL: " + some(ds)
		}
	}
}

// over: done is closed (no child is left), waiting up to d for it.
func over(done <-chan syscall.WaitStatus, d time.Duration) bool {
	after := time.After(d)
	for {
		select {
		case _, ok := <-done:
			if !ok {
				return true
			} // else CMD's status, not taken by run
		case <-after:
			return false
		}
	}
}

// one signals one process: a handle is opened for p's number, the number is
// read AGAIN, and the signal goes only if it is still p (the same start
// time) and still below self: a signal never goes to a number that changed
// hands. One handle at a time, closed before it returns. TERM is followed by
// CONT (a stopped process handles TERM only once it runs). KILL to a leader
// takes its group along, where the kernel can.
func one(self int, p proc, sig syscall.Signal) {
	fd, _, en := syscall.RawSyscall(sysPidfdOpen, uintptr(p.pid), 0, 0)
	if en != 0 {
		return
	}
	defer syscall.Close(int(fd))
	if q, ok := statOf(p.pid); !ok || q.id != p.id || !descends(p.pid, self) {
		return
	}
	if sig == syscall.SIGKILL && p.pid == p.pgrp && send(int(fd), syscall.SIGKILL, groupFlag) {
		return
	}
	send(int(fd), sig, 0)
	if sig == syscall.SIGTERM {
		send(int(fd), syscall.SIGCONT, 0)
	}
}

// send: pidfd_send_signal. flags is 0, or groupFlag with SIGKILL only (13-6
// 4; a groupFlag of 0, a kernel before 6.9, sends to the process alone).
// true: the kernel took the signal.
func send(pidfd int, sig syscall.Signal, flags uintptr) bool {
	_, _, en := syscall.RawSyscall6(sysPidfdSendSignal, uintptr(pidfd), uintptr(sig), 0, flags, 0, 0)
	return en == 0
}

// readTable reads /proc once: the processes below root. An error when /proc
// cannot be listed or root is not in it. It only finds whom to signal:
// whether anything is left is the kernel's answer to wait, never this list's.
func readTable(root int) ([]proc, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	all := map[int]proc{}
	for _, e := range ents {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			if p, ok := statOf(pid); ok {
				all[pid] = p
			}
		}
	}
	if _, ok := all[root]; !ok {
		return nil, errors.New("this process is not in /proc")
	}
	return below(all, root), nil
}

// descends: pid's parents lead to root, read now.
func descends(pid, root int) bool {
	for n := 0; n < 64; n++ {
		p, ok := statOf(pid)
		if ok && p.ppid == root { // before the stop at 1: fvrun may be 1
			return true
		}
		if !ok || p.ppid <= 1 {
			return false
		}
		pid = p.ppid
	}
	return false
}

// statOf: /proc/PID/stat after the last ')': state ppid pgrp ..., and the
// start time, the 22nd field of the line (the 20th after the ')'). !ok: it
// ended.
func statOf(pid int) (proc, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return proc{}, false
	}
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return proc{}, false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 {
		return proc{}, false
	}
	pp, err1 := strconv.Atoi(f[1])
	pg, err2 := strconv.Atoi(f[2])
	st, err3 := strconv.ParseUint(f[19], 10, 64)
	return proc{id{pid, st}, pp, pg}, err1 == nil && err2 == nil && err3 == nil
}

// some: the pids, the first eight of them.
func some(l []proc) string {
	if len(l) == 0 {
		return "nothing: it forks faster than the table can be read"
	}
	out := "pid"
	for i, p := range l {
		if i == 8 {
			return out + " ..."
		}
		out += " " + strconv.Itoa(p.pid)
	}
	return out
}

func say(format string, a ...any) { fmt.Fprintf(os.Stderr, "fvrun: "+format+"\n", a...) }
