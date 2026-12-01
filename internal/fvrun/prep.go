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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// exitUsage: the arguments. -max not a number over 0 and up to 86400 (inf,
// NaN, 1e10 are refused, not run), or no command.
const exitUsage = 2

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

type options struct {
	deadline time.Time // -max, counted from fvrun's start
	argv     []string  // CMD ARGS...
}

const usage = "usage: fvrun [-max SECONDS (over 0, up to 86400)] -- CMD ARGS..."

func parse(args []string, began time.Time) (options, error) {
	fs := flagSet()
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

// plan is everything the fork needs, made by prep. After the verdict
// nothing is looked up, opened or waited for.
type plan struct {
	path  string
	argv  []string
	attr  *syscall.ProcAttr // Env, Files (0, 1, 2), Sys: Setsid, Pdeathsig KILL, PidFD &pidfd
	pidfd int               // CMD's handle, set by the fork
	limit <-chan struct{}   // closed at the deadline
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
func prep(o options, _ func() cause) (*plan, error) {
	if err := room(lazy); err != nil {
		return nil, err
	}
	limit := make(chan struct{})
	time.AfterFunc(time.Until(o.deadline), func() { close(limit) })

	if l, err := os.Readlink("/proc/self"); err != nil || l != strconv.Itoa(os.Getpid()) {
		return nil, errors.New("/proc is not this process's (not mounted, or another pid namespace's)")
	}
	if en := adopt(); en != 0 {
		return nil, errors.New("cannot become the reaper of what CMD leaves (" + en.Error() + ")")
	}
	en := probe()
	if en == syscall.EMFILE || en == syscall.ENFILE {
		return nil, fmt.Errorf("too few descriptors to end what is started (pidfd_open: %v)", en)
	}
	if en != 0 {
		return nil, errors.New("the kernel gives no process handle (pidfd_open: " + en.Error() + "; Linux 5.3 or later is needed)")
	}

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
