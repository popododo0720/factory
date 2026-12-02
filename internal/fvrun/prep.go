//go:build linux && !mips && !mipsle && !mips64 && !mips64le

// Command fvrun runs one command in the foreground for the verify skill's fv:
//
//	fvrun [-run DIR [-note TEXT [-tail stderr|stdout]]] [-max SECONDS] -- CMD ARGS...
//	fvrun -args N
//
// The second form is the first with everything after "fvrun" taken from
// descriptor N (a file: each argument ended by a NUL), read whole and
// closed before anything else. fv uses it: fvrun's own command line is then
// small, so the exec of fvrun cannot fail for the size of CMD's; a CMD too
// long for the kernel is fvrun's to say (125, ran nothing).
//
// It imports the standard library only, nothing imports it, and two
// things build it: `fv up` (into $FV_DIR/bin) and scripts/go-test.sh (into
// a directory of one run, to run the tests below it). The design is Shared
// factory-arch/factory/2026-12-01-fv-foreground (rationale.md 13,
// sketch/fvrun-split.go; the kept stream and the transcript line,
// sketch/fvrun.go).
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
//  5. With -run DIR, the run's lock: CMD starts only while DIR/.fg.lock is
//     held, shared, and DIR/bin is there, and gets that lock as its
//     descriptor 3. `fv down` takes DIR/.fg.gate, then DIR/.fg.lock, alone:
//     it waits for every command that runs, and a command that comes after
//     it does not run (125). Waiting for the lock ends at the limit or a
//     signal like any wait before CMD starts.
//  6. With -note TEXT (and -run DIR), once CMD has run: one line
//     "- STAMP TEXT -> exit CODE[: LAST LINE]" appended to
//     DIR/evidence/transcript.md, the line fv writes for its commands,
//     while the run's lock is held. With -tail stderr or -tail stdout, that
//     stream of CMD goes to a file that never has a name (O_TMPFILE in
//     DIR/tmp: nothing is left there however fvrun ends), is shown on fvrun's own
//     when everything of CMD has ended, and its last line that is not empty
//     (its last 400 bytes) is the LAST LINE. fvrun reads no environment
//     variable: whether a command is noted at all is fv's (FV_NOTE).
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
// NaN, 1e10 are refused, not run), no command, an empty -run or -note,
// -note without -run, -tail without -note or other than stderr or stdout.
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
	runDir   string    // -run: the run's directory, "" for none
	note     string    // -note: the transcript line's text, "" for no line
	tail     string    // -tail: "stderr" or "stdout", the stream kept and shown at the end; "" for none
	argv     []string  // CMD ARGS...
}

const usage = "usage: fvrun [-run DIR [-note TEXT [-tail stderr|stdout]]] [-max SECONDS (over 0, up to 86400)] -- CMD ARGS...\n       fvrun -args N (the same arguments in the file on descriptor N, each ended by a NUL)"

// maxArgsFile and maxArgs: more than any exec takes (the kernel's room for
// the strings of argv and the environment is at most 6 MiB, and each string
// has a pointer too). A file over either is refused before it is held.
const (
	maxArgsFile = 8 << 20
	maxArgs     = 1 << 20
)

// pread is syscall.Pread; the tests make its first calls fail with EINTR.
var pread = syscall.Pread

// fromFile: the arguments in the file on descriptor n, each ended by a NUL.
// Read with plain system calls: no *os.File, so Go's poller is not opened
// here, before prep has looked that there is room for it (review #145 r1),
// and the descriptor's offset, which its opener may share, is not moved.
// Refused: an n that is not a number from 3 to 2^20; a descriptor that is
// not open or not a plain file (a pipe could make the read wait for ever,
// before the limit is set); a file over maxArgsFile, with over maxArgs
// arguments, empty, or not ending with a NUL (one cut short must not run a
// command cut short). An open descriptor is closed whatever the answer: CMD
// does not get it.
func fromFile(n string) ([]string, error) {
	fd := -1
	if len(n) > 0 && len(n) <= 7 {
		fd = 0
		for _, c := range []byte(n) {
			if c < '0' || c > '9' {
				fd = -1
				break
			}
			fd = fd*10 + int(c-'0')
		}
	}
	if fd < 3 || fd > 1<<20 {
		return nil, fmt.Errorf("-args %q: N is a descriptor, from 3 to 1048576", n)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("-args %d: %v", fd, err)
	}
	defer syscall.Close(fd)
	switch {
	case st.Mode&syscall.S_IFMT != syscall.S_IFREG:
		return nil, fmt.Errorf("-args %d: not a plain file", fd)
	case st.Size > maxArgsFile:
		return nil, fmt.Errorf("-args %d: %d bytes, over %d: no command that long can run", fd, st.Size, maxArgsFile)
	}
	all := make([]byte, st.Size)
	for off := 0; off < len(all); {
		k, err := pread(fd, all[off:], int64(off))
		if err == syscall.EINTR { // a signal came first: read again (review #145 r2)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("-args %d: %v", fd, err)
		}
		if k == 0 {
			return nil, fmt.Errorf("-args %d: the file got shorter while it was read", fd)
		}
		off += k
	}
	if len(all) == 0 || all[len(all)-1] != 0 {
		return nil, fmt.Errorf("-args %d: the file is empty or does not end with a NUL", fd)
	}
	count := 0
	for _, b := range all {
		if b == 0 {
			count++
		}
	}
	if count > maxArgs {
		return nil, fmt.Errorf("-args %d: %d arguments, over %d: no command with that many can run", fd, count, maxArgs)
	}
	args := make([]string, 0, count)
	from := 0
	for i, b := range all {
		if b == 0 {
			args = append(args, string(all[from:i]))
			from = i + 1
		}
	}
	return args, nil
}

func parse(args []string, began time.Time) (options, error) {
	if len(args) == 2 && args[0] == "-args" {
		var err error
		if args, err = fromFile(args[1]); err != nil {
			return options{}, err
		}
	}
	fs := flagSet()
	secs := fs.Float64("max", 60, "")
	var runDir string // "" only when -run is not given (review #117 r1)
	fs.Func("run", "", func(dir string) error {
		if dir == "" {
			return errors.New("no DIR")
		}
		runDir = dir
		return nil
	})
	var note, tail string
	fs.Func("note", "", func(text string) error {
		if text == "" {
			return errors.New("no TEXT")
		}
		note = text
		return nil
	})
	fs.Func("tail", "", func(stream string) error {
		if stream != "stderr" && stream != "stdout" {
			return errors.New("stderr or stdout")
		}
		tail = stream
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	switch {
	case fs.NArg() == 0:
		return options{}, errors.New("no command")
	case !(*secs > 0 && *secs <= 86400): // NaN fails both
		return options{}, fmt.Errorf("-max %v: not over 0 and up to 86400 seconds", *secs)
	case note != "" && runDir == "":
		return options{}, errors.New("-note needs -run: the line goes into the run's transcript")
	case tail != "" && note == "":
		return options{}, errors.New("-tail needs -note: the kept stream's last line is the note's")
	}
	return options{deadline: began.Add(time.Duration(*secs * float64(time.Second))), runDir: runDir, note: note, tail: tail, argv: fs.Args()}, nil
}

// plan is everything the fork needs, made by prep. After the verdict
// nothing is looked up, opened or waited for.
type plan struct {
	path  string
	argv  []string
	attr  *syscall.ProcAttr // Env, Files (0, 1, 2, the kept stream's file in place of 1 or 2; with -run the run's lock as 3), Sys: Setsid, Pdeathsig KILL, PidFD &pidfd
	pidfd int               // CMD's handle, set by the fork
	limit <-chan struct{}   // closed at the deadline
	kept  *os.File          // -tail: the stream kept, shown by record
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
//  3. With -run: the run's locks and bin/ (holdRun). It asks why before
//     each try: a signal or the limit ends the wait. With -tail, the kept
//     stream's file (keep), CMD's 1 or 2.
//  4. CMD's path (exec.LookPath: a lookup only, os/exec makes no process
//     here), the environment, the descriptors: plan.attr, whole. CMD leads
//     a session of its own: its own process group (KILL reaches the group in
//     one step) and no terminal (a Ctrl-C reaches fvrun only, which ends CMD
//     in order). The kernel KILLs it when fvrun dies, and hands over its
//     handle with the fork.
//  5. room(spare): the descriptors the ending needs can be had now.
func prep(o options, why func() cause) (*plan, error) {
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

	files := []uintptr{0, 1, 2}
	if o.runDir != "" {
		lock, err := holdRun(o.runDir, why)
		if err != nil {
			return nil, err
		}
		files = append(files, uintptr(lock))
	}
	var kept *os.File
	if o.tail != "" {
		var err error
		if kept, err = keep(o.runDir); err != nil {
			return nil, err
		}
		files[map[string]int{"stdout": 1, "stderr": 2}[o.tail]] = kept.Fd()
	}

	path, err := exec.LookPath(o.argv[0])
	if err != nil {
		return nil, err
	}
	p := &plan{path: path, argv: o.argv, pidfd: -1, limit: limit, kept: kept}
	p.attr = &syscall.ProcAttr{
		Env:   os.Environ(),
		Files: files,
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

// holdRun takes the run's two locks (Shared fv-foreground rationale 5,
// "잠금 둘"), each shared, the gate first: DIR/.fg.gate only while it waits
// for DIR/.fg.lock, which it keeps. `fv down` takes the gate alone first,
// then the lock alone: new commands queue at the gate, so a stream of them
// cannot keep down waiting (flock gives no turn to the one that waits).
// Under the lock it looks that DIR/bin is there: down deletes it while it
// holds the lock, so a run that was taken down is not run in.
//
// It returns the lock's descriptor, which is never closed: CMD gets it as
// its descriptor 3, and the kernel lets go of the lock when fvrun and CMD
// (and what CMD left with it) are gone, however they end.
func holdRun(dir string, why func() cause) (int, error) {
	gate, err := shared(dir+"/.fg.gate", why)
	if err != nil {
		return -1, err
	}
	lock, err := shared(dir+"/.fg.lock", why)
	syscall.Close(gate)
	if err != nil {
		return -1, err
	}
	if bin, err := os.Stat(dir + "/bin"); err != nil || !bin.IsDir() {
		syscall.Close(lock)
		if err == nil {
			err = fmt.Errorf("%s/bin is not a directory", dir)
		}
		return -1, fmt.Errorf("the run is down (%v)", err)
	}
	return lock, nil
}

// shared opens name and takes a shared lock on it, trying every 20 ms until
// it has it or why says the wait is over (a signal, the limit: what it was
// is verdict's to say).
func shared(name string, why func() cause) (int, error) {
	fd, err := syscall.Open(name, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return -1, fmt.Errorf("the run's lock %s: %v", name, err)
	}
	for why() == none {
		err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return fd, nil
		}
		if err != syscall.EWOULDBLOCK {
			syscall.Close(fd)
			return -1, fmt.Errorf("the run's lock %s: %v", name, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Close(fd)
	return -1, fmt.Errorf("the run's lock %s is held (fv down)", name)
}
