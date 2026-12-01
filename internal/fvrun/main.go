//go:build linux && !mips && !mipsle && !mips64 && !mips64le

// Command fvrun runs one command in the foreground for the verify skill's fv:
//
//	fvrun [-run DIR [-note TEXT [-tail stderr|stdout]]] [-max SECONDS] -- CMD ARGS...
//
// It imports the standard library only, nothing imports it, and only
// `fv up` builds it (into $FV_DIR/bin). The design is Shared
// factory-arch/factory/2026-12-01-fv-foreground (rationale.md, sketch/fvrun.go).
//
// What a caller gets:
//
//  1. CMD's stdin and exit code, unchanged. stdout and stderr are fvrun's
//     own descriptors, nothing in between. With -tail, that one stream is
//     shown when CMD has ended and its last line goes into the transcript
//     line.
//  2. An end: at -max seconds (60 if not given), counted from fvrun's start,
//     CMD is ended and fvrun exits 124.
//  3. Nothing left: when fvrun returns, no process that CMD started runs,
//     wherever it went (another group, another session, its parent gone).
//     Or fvrun exits 123 and says so. "Nothing left" is the kernel's answer
//     (wait says there is no child), never a reading of the process table.
//  4. CMD ends with fvrun, however fvrun ends: a signal it can catch ends
//     CMD first (130); one it cannot (KILL) makes the kernel kill CMD.
//  5. With -run: `fv down` and CMD never overlap, and a `down` that has
//     begun is not held up by commands that start after it (the two locks).
//
// What it does not use, on purpose: a pid file, a start time, ps, a fifo, a
// trap. The owner of CMD is this process, alive, holding CMD as its child.
// Nothing about CMD is written down for another command to read back.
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

// The exit codes that are not CMD's own. factory's are 0-4 and 130.
const (
	exitUsage   = 2   // the arguments: -max not a number over 0 and up to 86400 (inf, NaN, 1e10 are refused, not run), -note without -run, -tail without -note
	exitLeft    = 123 // something of CMD still runs after KILL, or it runs and the process table cannot be read
	exitLimit   = 124 // the limit ended CMD
	exitNotRun  = 125 // CMD did not run (the run is down or being taken down, CMD could not start, /proc is not ours)
	exitStopped = 130 // INT, TERM, HUP or QUIT to fvrun ended CMD
)

// Linux numbers the syscall package does not name. The same on every Linux
// Go builds for but MIPS (4424 and 4434 there, review #95 r1), which the
// build line leaves out.
const (
	sysPidfdSendSignal  = 424
	sysPidfdOpen        = 434
	prSetChildSubreaper = 36
)

// Variables, not constants, for the tests only (TestMain sets them in the
// test binary that plays fvrun). The shipped binary reads one environment
// variable: FV_NOTE=0, fv's own switch for "no transcript line".
var (
	termGrace = 5 * time.Second // after TERM, before KILL
	killGrace = 5 * time.Second // after KILL, before exitLeft
	groupFlag = uintptr(4)      // PIDFD_SIGNAL_PROCESS_GROUP; 0 in the "kernel before 6.9" test
	readTable = descendants     // the tests fail its Nth call
	lookPath  = exec.LookPath   // the tests slow it down
)

type options struct {
	runDir   string    // "": no run: no locks, no note (selftest's own bounded commands)
	deadline time.Time // -max, counted from fvrun's start, the wait for the locks included
	note     string    // "": no transcript line
	tail     string    // "", "stderr" or "stdout": the stream kept, shown at the end, whose last line the transcript line carries
	argv     []string  // CMD ARGS...
}

const usage = "usage: fvrun [-run DIR [-note TEXT [-tail stderr|stdout]]] [-max SECONDS (over 0, up to 86400)] -- CMD ARGS..."

// init: the main goroutine stays on the main thread for the life of the
// process. The kernel sends CMD its parent-death signal when the THREAD that
// started it ends, so CMD must be started from a thread that lives as long
// as the process does.
func init() { runtime.LockOSThread() }

// main, in this order, all before anything is started: the arguments; the
// signals (QUIT too, or Go's default, a stack dump and exit 2, would leave
// CMD's children; PIPE into a channel nobody reads, so that a write of
// fvrun's own to a closed stderr does not end it, Notify and not Ignore, as
// an ignored signal is inherited and CMD must start with the default);
// then what the kernel must give (ready).
func main() {
	o, err := parse(os.Args[1:], time.Now())
	if err != nil {
		fmt.Fprintf(os.Stderr, "fvrun: %v\n%s\n", err, usage)
		os.Exit(exitUsage)
	}
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	if why := ready(); why != "" {
		say("%s: ran nothing", why)
		os.Exit(exitNotRun)
	}
	os.Exit(run(o, sigs))
}

func parse(args []string, began time.Time) (options, error) {
	fs := flag.NewFlagSet("fvrun", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	runDir := fs.String("run", "", "")
	limit := fs.Float64("max", 60, "")
	note := fs.String("note", "", "")
	tail := fs.String("tail", "", "")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	switch {
	case fs.NArg() == 0:
		return options{}, errors.New("no command")
	case !(*limit > 0 && *limit <= 86400): // NaN fails both
		return options{}, fmt.Errorf("-max %v: not over 0 and up to 86400 seconds", *limit)
	case *note != "" && *runDir == "":
		return options{}, errors.New("-note needs -run")
	case *tail != "" && *note == "":
		return options{}, errors.New("-tail needs -note")
	case *tail != "" && *tail != "stderr" && *tail != "stdout":
		return options{}, fmt.Errorf("-tail %q: stderr or stdout", *tail)
	}
	return options{
		runDir:   *runDir,
		deadline: began.Add(time.Duration(*limit * float64(time.Second))),
		note:     *note,
		tail:     *tail,
		argv:     fs.Args(),
	}, nil
}

// ready: /proc must be this process's own (an empty /proc or another pid
// namespace's would make the table useless), this process must become the
// reaper of what CMD leaves, and the kernel must give process handles
// (Linux 5.3): every signal goes through one, there is no way by number to
// fall back to. "" when all three hold.
func ready() string {
	if l, err := os.Readlink("/proc/self"); err != nil || l != strconv.Itoa(os.Getpid()) {
		return "/proc is not this process's (not mounted, or another pid namespace's)"
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); e != 0 {
		return "cannot become the reaper of what CMD leaves (" + e.Error() + ")"
	}
	fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(os.Getpid()), 0, 0)
	if e != 0 {
		return "the kernel gives no process handle (pidfd_open: " + e.Error() + "; Linux 5.3 or later is needed)"
	}
	syscall.Close(int(fd))
	return ""
}

// run is the whole life of one command:
//
//	holdRun (with -run)                     -> exitNotRun, or exitStopped
//	the kept stream's file (with -tail)     -> exitNotRun
//	command (the PATH lookup)               -> exitNotRun
//	start                                   -> exitNotRun
//	reap (a goroutine, from here on)
//	wait for: CMD's status | the limit | a signal
//	end: until reap says no child is left
//	   after termGrace+killGrace             -> exitLeft
//	show the kept stream, take its last line
//	the transcript line, while the lock is still held
//	code: exitLimit | exitStopped | CMD's own (128+signal if a signal killed it)
//
// When CMD was never started nothing is written anywhere.
func run(o options, sigs <-chan os.Signal) int {
	var lock, kept *os.File
	if o.runDir != "" {
		var why string
		if lock, why = holdRun(o.runDir, o.deadline, sigs); lock == nil {
			if why == "" {
				return exitStopped
			}
			say("%s: ran nothing", why)
			return exitNotRun
		}
		// Held until the transcript line is written: a file nothing refers
		// to any more is closed by the garbage collector, and that would let
		// `down` in before the line.
		defer runtime.KeepAlive(lock)
	}
	if o.tail != "" {
		var err error
		if kept, err = keep(o.runDir); err != nil {
			say("%v: ran nothing", err)
			return exitNotRun
		}
	}
	cmd, pidfd, err := command(o, lock, kept)
	if err != nil {
		say("%v: ran nothing", err)
		return exitNotRun
	}
	// After the command is made (the PATH lookup can take any time), before
	// it starts: nothing between this and the start waits (review #95 r2).
	if why, stop := late(o.deadline, sigs); stop {
		if why == "" {
			return exitStopped
		}
		say("%s: ran nothing", why)
		return exitNotRun
	}
	pid, err := start(cmd, pidfd)
	if err != nil {
		say("%v: ran nothing", err)
		return exitNotRun
	}
	done := reap(pid)

	code := 0
	select {
	case st := <-done:
		code = st.ExitStatus()
		if st.Signaled() {
			code = 128 + int(st.Signal())
		}
	case <-time.After(time.Until(o.deadline)):
		code = exitLimit
	case <-sigs:
		code = exitStopped
	}
	// Two of the three can be there at once (fvrun was stopped, or slow): then
	// a signal wins, then the limit, over CMD's own code. The limit is judged
	// when fvrun sees CMD's end, not when CMD ended, which only the kernel knew.
	if why, stop := late(o.deadline, sigs); stop && code != exitStopped {
		code = exitLimit
		if why == "" {
			code = exitStopped
		}
	}
	if left := end(os.Getpid(), pid, *pidfd, done); left != "" {
		say("something of %s still runs after KILL (%s)", o.argv[0], left)
		code = exitLeft
	}

	last := ""
	if kept != nil {
		to := os.Stderr
		if o.tail == "stdout" {
			to = os.Stdout
		}
		last = show(kept, to)
	}
	if o.note != "" {
		writeNote(o.runDir, o.note, code, last)
	}
	return code
}

// holdRun: DIR/.fg.gate shared, then DIR/.fg.lock shared, then the gate is
// let go, then, under the lock, DIR/bin must be there (down deletes it only
// while it holds the lock alone). Each lock is tried without blocking every
// 20ms until the deadline ("being taken down") or a signal (nil and ""),
// both looked at BEFORE each try: a fvrun held up past its limit (stopped,
// or not run by the scheduler) never takes the lock and starts CMD then.
// The file it returns goes to CMD too (ExtraFiles): the lock is held until
// fvrun and CMD are both gone, so there is no moment where fvrun is dead,
// CMD is dying, and down already runs.
//
// The gate is what keeps a down from being starved: down takes the gate
// alone BEFORE it waits for the lock, so from then on no new command gets
// in. flock itself gives a waiting exclusive lock no preference.
func holdRun(dir string, deadline time.Time, sigs <-chan os.Signal) (lock *os.File, why string) {
	shared := func(name string) (*os.File, string) {
		f, err := os.OpenFile(dir+"/"+name, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err.Error()
		}
		for {
			if why, stop := late(deadline, sigs); stop {
				f.Close()
				if why != "" {
					why = "the run is being taken down (its lock is held)"
				}
				return nil, why
			}
			if syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil {
				return f, ""
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	gate, why := shared(".fg.gate")
	if gate == nil {
		return nil, why
	}
	lock, why = shared(".fg.lock")
	gate.Close()
	if lock == nil {
		return nil, why
	}
	if _, err := os.Stat(dir + "/bin"); err != nil {
		lock.Close()
		return nil, "the run is down"
	}
	return lock, ""
}

// late: a signal has come (stop, ""), or the limit has passed (stop, why).
// Looked at before each try for a lock, right before CMD starts (after its
// PATH lookup), and when CMD's end and the limit or a signal are both there.
func late(deadline time.Time, sigs <-chan os.Signal) (why string, stop bool) {
	select {
	case <-sigs:
		return "", true
	default:
	}
	if !time.Now().Before(deadline) {
		return "the limit passed before CMD started", true
	}
	return "", false
}

// command makes CMD's process, not yet started: its path (looked up in PATH
// here), its streams, the lock as descriptor 3, and SysProcAttr{Setsid,
// Pdeathsig: SIGKILL, PidFD}:
//
//   - a session of its own: it leads its own process group (so the group can
//     be signaled as one) and has no terminal (a Ctrl-C reaches fvrun only,
//     which ends CMD in order);
//   - the kernel's KILL when fvrun dies;
//   - a handle (pidfd) that the kernel makes together with the process, into
//     *pidfd.
func command(o options, lock, kept *os.File) (cmd *exec.Cmd, pidfd *int, err error) {
	path, err := lookPath(o.argv[0])
	if err != nil {
		return nil, nil, err
	}
	pidfd = new(int)
	*pidfd = -1
	cmd = &exec.Cmd{Path: path, Args: o.argv}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	switch o.tail {
	case "stdout":
		cmd.Stdout = kept
	case "stderr":
		cmd.Stderr = kept
	}
	if lock != nil {
		cmd.ExtraFiles = []*os.File{lock}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL, PidFD: pidfd}
	return cmd, pidfd, nil
}

// start starts what command made and returns CMD's pid; *pidfd is its
// handle then. Never cmd.Wait and never cmd.Process.Wait: reap is the only
// one that waits.
func start(cmd *exec.Cmd, pidfd *int) (pid int, err error) {
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid = cmd.Process.Pid
	if *pidfd < 0 {
		// Not handed over with the process. CMD is not reaped yet (reap
		// starts after this), so its number cannot belong to another.
		fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(pid), 0, 0)
		if e != 0 {
			panic("fvrun: no handle to the command it started: " + e.Error()) // ready() saw pidfd_open work
		}
		*pidfd = int(fd)
	}
	return pid, nil
}

// reap is the only wait in the process: Wait4(-1) in a loop. It sends CMD's
// status once and closes the channel when the kernel answers ECHILD: this
// process has no child. Because fvrun is the subreaper, every process CMD
// leaves behind becomes fvrun's child when its own parent ends, so "no
// child" is "nothing of CMD runs", exactly. Not a reading of /proc: a
// listing misses a process forked after the listing was taken, and a
// process whose main thread has exited reads as dead there.
//
// It must be started AFTER CMD: the os package starts and waits a probe
// child of its own the first time a process is started, and a wait for any
// child would take it; and before CMD there is no child, so the answer
// would be ECHILD at once. It never blocks on its channel (buffer of one,
// one send): otherwise ended children would pile up unreaped.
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
// says no child is left) or the graces are over: TERM rounds for
// termGrace, then KILL rounds for killGrace, then exitLeft.
//
// TERM (termed.round) goes at most once to a process, with CONT (a stopped
// process handles TERM only once it runs):
//
//  1. CMD's group, through CMD's handle with groupFlag: one step in the
//     kernel, so a process that forks and exits faster than /proc can be
//     read does not slip through. It works after CMD itself was reaped:
//     the handle is to the kernel's object, not to a number. Without the
//     flag (a kernel before 6.9), CMD alone.
//  2. What readTable finds below fvrun, each through a handle opened for it
//     (pidfd_open), and only after its parents are read AGAIN and still lead
//     to fvrun: a signal never goes to a number that may have changed hands.
//     First each leader of a group that has not had TERM, for its whole
//     group, unless the table shows one in the group that had TERM already
//     (then its leader goes alone; review #95 r2); then, alone, each process
//     whose group has not had it.
//
// Who had TERM is kept by a handle to it, not by its number, so a process
// that leaves its group after its TERM gets no second one. When this
// process has no descriptor left for a new handle, the kept ones go and
// those processes are kept by number from then on (spill): a number taken
// over by another process of CMD's then gets no TERM, only KILL, and no
// signal ever goes by number. Not promised (review #95 r1): a process that
// joins a group after that group's TERM, or leaves its group between the
// read of the table and the group's TERM, gets none, only KILL; one that got
// its group's TERM and left the group before the next read gets a second; a
// process the table did not show, in a group whose leader goes alone, gets
// TERM only when a later read shows it.
//
// KILL (killRound) goes every round, the same way, to everything: none is
// skipped. A failed readTable loses nothing but time: 1 does not need it,
// and whether anything is left is never decided from it.
func end(self, cmd, pidfd int, done <-chan syscall.WaitStatus) (left string) {
	t := termed{self: self, cmd: cmd, pidfd: pidfd, procs: map[int]int{}, spilled: map[int]bool{}, groups: map[int]bool{}}
	defer t.close()
	for since := time.Now(); time.Since(since) <= termGrace; {
		t.room(2) // the listing of /proc and one stat file at a time
		ds, _ := readTable(self)
		t.round(ds)
		if over(done, 20*time.Millisecond) {
			return ""
		}
	}
	t.close() // KILL needs a handle per process again
	for since := time.Now(); ; {
		ds, err := readTable(self)
		killRound(self, pidfd, ds)
		if over(done, 20*time.Millisecond) {
			return ""
		}
		// Only after a KILL and a wait for done: a slow read neither
		// skips the KILL nor hides an end (review #95 r1).
		if time.Since(since) > killGrace {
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

// termed is who has had TERM: procs, a process by a handle to it kept open
// (while it lives, its number is its own); spilled, a process by its number
// once handles ran out (spill); groups, a group that had it as a whole. CMD
// is in procs by its own handle, pidfd, when it had TERM alone.
type termed struct {
	self, cmd, pidfd int
	procs            map[int]int
	spilled          map[int]bool
	groups           map[int]bool
}

// round: one handle at a time is open besides the kept ones, so a table of
// any size needs one descriptor more than those.
func (t *termed) round(ds []proc) {
	for pid := range t.procs {
		t.had(pid) // lets go of the handles of those that are gone
	}
	if !t.groups[t.cmd] {
		if send(t.pidfd, syscall.SIGTERM, true) {
			t.groups[t.cmd] = true
		} else if _, ok := t.procs[t.cmd]; !ok && send(t.pidfd, syscall.SIGTERM, false) {
			t.procs[t.cmd] = t.pidfd
		}
	}
	mixed := map[int]bool{} // a group with one in it that had TERM
	for _, d := range ds {
		if t.had(d.pid) {
			mixed[d.pgrp] = true
		}
	}
	for _, d := range ds { // the leaders, for their groups
		if d.pid != d.pgrp || t.groups[d.pgrp] || mixed[d.pgrp] {
			continue
		}
		if fd, ok := t.target(d.pid); ok {
			if send(fd, syscall.SIGTERM, true) {
				t.groups[d.pgrp] = true
				t.procs[d.pid] = fd
			} else {
				syscall.Close(fd)
			}
		}
	}
	for _, d := range ds { // alone: each whose group did not have it
		if fd, ok := t.target(d.pid); ok {
			if t.groups[d.pgrp] || send(fd, syscall.SIGTERM, false) {
				t.procs[d.pid] = fd
			} else {
				syscall.Close(fd)
			}
		}
	}
}

// target: a handle to pid if it is still below fvrun and has not had TERM.
func (t *termed) target(pid int) (int, bool) {
	fd, e := pidfdOpen(pid)
	if e == syscall.EMFILE || e == syscall.ENFILE {
		t.spill()
		fd, e = pidfdOpen(pid)
	}
	if e != 0 {
		return 0, false // it ended, or there is no descriptor for it
	}
	t.room(1) // descends reads stat files
	if !descends(pid, t.self) || t.had(pid) {
		syscall.Close(fd)
		return 0, false
	}
	return fd, true
}

// had: pid had TERM and is still that process. Asked after the caller
// opened its own handle to pid: if the kept handle still reaches a process,
// that process has held the number all along, so the caller's handle is to
// it too. If not, the number is free or another's, and the kept handle goes.
// A spilled pid is taken to be the same process.
func (t *termed) had(pid int) bool {
	if t.spilled[pid] {
		return true
	}
	fd, ok := t.procs[pid]
	if !ok {
		return false
	}
	if send(fd, 0, false) {
		return true
	}
	if fd != t.pidfd {
		syscall.Close(fd)
	}
	delete(t.procs, pid)
	return false
}

// room: n more descriptors can be had now; if not, the kept handles go
// (spill). A read of /proc that fails for want of a descriptor would look
// like a process that ended.
func (t *termed) room(n int) {
	var fds []int
	for i := 0; i < n; i++ {
		fd, err := syscall.Dup(t.pidfd)
		if err != nil {
			t.spill()
			break
		}
		fds = append(fds, fd)
	}
	for _, fd := range fds {
		syscall.Close(fd)
	}
}

// spill: the kept handles go (but CMD's own), their processes are kept by
// number.
func (t *termed) spill() {
	for pid, fd := range t.procs {
		if fd != t.pidfd {
			syscall.Close(fd)
			delete(t.procs, pid)
			t.spilled[pid] = true
		}
	}
}

func (t *termed) close() {
	for pid, fd := range t.procs {
		if fd != t.pidfd {
			syscall.Close(fd)
		}
		delete(t.procs, pid)
	}
	clear(t.spilled)
}

// killRound: KILL to CMD's group (CMD alone without groupFlag), and to each
// process the table finds below fvrun (a leader: its whole group).
func killRound(self, pidfd int, ds []proc) {
	if !send(pidfd, syscall.SIGKILL, true) {
		send(pidfd, syscall.SIGKILL, false)
	}
	for _, d := range ds {
		fd, e := pidfdOpen(d.pid)
		if e != 0 {
			continue
		}
		if descends(d.pid, self) && !(d.pid == d.pgrp && send(fd, syscall.SIGKILL, true)) {
			send(fd, syscall.SIGKILL, false)
		}
		syscall.Close(fd)
	}
}

// send: pidfd_send_signal to the process's whole group when group is set
// (only with groupFlag: a kernel before 6.9 has no such send, and then it is
// false), else to the process alone. TERM is followed by CONT, to the same.
// true: the kernel took the signal.
func send(pidfd int, sig syscall.Signal, group bool) bool {
	flags := uintptr(0)
	if group {
		if groupFlag == 0 {
			return false
		}
		flags = groupFlag
	}
	if _, _, e := syscall.RawSyscall6(sysPidfdSendSignal, uintptr(pidfd), uintptr(sig), 0, flags, 0, 0); e != 0 {
		return false
	}
	if sig == syscall.SIGTERM {
		syscall.RawSyscall6(sysPidfdSendSignal, uintptr(pidfd), uintptr(syscall.SIGCONT), 0, flags, 0, 0)
	}
	return true
}

// pidfdOpen: a handle to pid. ESRCH when it has ended; EMFILE or ENFILE
// when this process or the system has no descriptor for it.
func pidfdOpen(pid int) (int, syscall.Errno) {
	fd, _, e := syscall.RawSyscall(sysPidfdOpen, uintptr(pid), 0, 0)
	return int(fd), e
}

type proc struct{ pid, ppid, pgrp int }

// descendants reads /proc once: every numeric directory whose parents (the
// ppid in /proc/PID/stat, after the last ')') lead to root. An error when
// /proc cannot be listed or root is not in it. It only finds whom to signal:
// whether anything is left is the kernel's answer to wait, never this list's.
func descendants(root int) ([]proc, error) {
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
	var out []proc
	for _, p := range all {
		for up, n := p.ppid, 0; n < 64; up, n = all[up].ppid, n+1 {
			if up == root { // before the stop at 1: fvrun may be 1 (review #95 r1)
				out = append(out, p)
				break
			}
			if up <= 1 {
				break
			}
		}
	}
	return out, nil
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

// statOf: pid's parent and process group from /proc/PID/stat (after the
// last ')': state ppid pgrp ...). !ok: it ended.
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
	if len(f) < 3 {
		return proc{}, false
	}
	pp, err1 := strconv.Atoi(f[1])
	pg, err2 := strconv.Atoi(f[2])
	return proc{pid, pp, pg}, err1 == nil && err2 == nil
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

// keep makes the file for the -tail stream in DIR/tmp and removes its name
// at once: nothing is left on disk however fvrun ends. show copies it to
// fvrun's own stderr or stdout when everything of CMD has ended and returns
// its last non-empty line, up to 400 bytes. No pipe and no copying
// goroutine: nothing to drain, nothing that blocks while CMD runs.
func keep(dir string) (*os.File, error) {
	f, err := os.CreateTemp(dir+"/tmp", "fg.")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name())
	return f, nil
}

func show(kept, to *os.File) (lastLine string) {
	n, _ := kept.Seek(0, io.SeekEnd)
	// Back over the newlines at the end, however many (review #95 r1: 5017
	// of them hid the line before), then the last 400 bytes of the line.
	b := make([]byte, 4096)
	for n > 0 {
		k := min(n, int64(len(b)))
		kept.ReadAt(b[:k], n-k)
		if i := len(strings.TrimRight(string(b[:k]), "\n")); i > 0 {
			n += int64(i) - k
			break
		}
		n -= k
	}
	if n > 0 {
		k := min(n, 400)
		kept.ReadAt(b[:k], n-k)
		lastLine = string(b[:k])
		lastLine = lastLine[strings.LastIndexByte(lastLine, '\n')+1:]
	}
	kept.Seek(0, io.SeekStart)
	io.Copy(to, kept)
	return lastLine
}

// writeNote appends "- STAMP NOTE -> exit CODE[: LAST LINE]" to
// DIR/evidence/transcript.md, unless FV_NOTE=0. The same line fv's cmd_cli
// and cmd_adapter_test write on main today.
func writeNote(dir, note string, code int, lastLine string) {
	if os.Getenv("FV_NOTE") == "0" {
		return
	}
	if lastLine != "" {
		lastLine = ": " + lastLine
	}
	line := fmt.Sprintf("- %s %s -> exit %d%s\n", time.Now().UTC().Format("2006-01-02T15:04:05Z"), note, code, lastLine)
	err := os.MkdirAll(dir+"/evidence", 0o755)
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(dir+"/evidence/transcript.md", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, err = f.WriteString(line)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}
	if err != nil {
		say("the transcript line was not written: %v", err)
	}
}

func say(format string, a ...any) { fmt.Fprintf(os.Stderr, "fvrun: "+format+"\n", a...) }
