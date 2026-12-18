//go:build unix

package adapter

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The holder's two descriptors, after stdin, stdout and stderr (which are
// the adapter's): the checker's ExtraFiles, in this order. The process that
// becomes the adapter has two with the same numbers: its go, from its
// holder, and the holder's why, which the holder passes on and does not
// keep.
const (
	// holdLine is a stream socket to the checker (linePair makes the pair).
	// The holder reads from it: one byte is "go"; the end of the checker's
	// writing is "end the group". It writes the words below on it, a line
	// each.
	holdLine = 3
	// holdWhy is the write end of a pipe that the checker reads to its end:
	// why the adapter's program does not run, or, with no word, that it
	// runs. Only the process that becomes the adapter writes on it, and its
	// exec closes it, so that end is seen by the checker, whatever the
	// adapter does to its holder then (it may stop its group, the holder
	// with it).
	holdWhy = 4
	holdGo  = 'g'
)

// What a holder says on its line, in this order. Its end, with or without
// saidExited before it, is "the holder is gone, and it has ended its group".
const (
	saidHeld   = "held"   // the holder waits for go
	saidJoined = "joined" // the holder is in the adapter's group and gives go; the why tells the rest
	saidFailed = "failed" // + why: no group to join; nothing runs
	saidExited = "exited" // + "ok" or "not" + the adapter's exit as the os package words it
)

// holdStep runs at each step of a start, in the holder's process (stepJoin,
// stepGone, and stepExited at the adapter's end) and in the one that
// becomes the adapter (stepExec). It does nothing but in this package's
// tests (SetHoldStep), which make a step slow, or stop the holder at one.
var holdStep = func(step string) {}

const (
	stepJoin = "join" // the holder is in the group, before it says joined
	stepGone = "go"   // the holder gave go
	stepExec = "exec" // the process that becomes the adapter has its go, before its exec
	// the holder said the adapter's exit, before the group ends
	stepExited = "exited"
)

// becomeWord, as the first word of Hold's arguments, makes the process the
// one that becomes the adapter (become). No adapter command is this word:
// the checker gives a path.
const becomeWord = "--become-the-adapter"

// Hold is the whole of an adapter's holder process: Options.Hold names a
// command that calls it with the words after its own (the end of os.Args)
// and exits with what it returns. The checker starts one holder for each
// adapter process.
//
// The holder says held and waits for one byte on its line. Only then
// does it start the adapter, in three steps:
//
//  1. It starts this program once more (become), in a new process group
//     that the new process leads. That process waits for a go of its own.
//     It has the holder's why; the holder closes its own, and its stdin,
//     stdout and stderr.
//  2. The holder joins that group, and from then on takes and drops signals.
//  3. It says joined, then go. The waiting process then becomes the
//     adapter: it runs the adapter's program in its own place, same
//     process, same group. Whether it did is the why's to tell the checker,
//     not the holder's: the holder says nothing more until the adapter
//     ends.
//
// So the adapter leads its process group, as it does under the runner, and
// its program never runs unless the holder is in that group and holds the
// adapter's handle. From step 2 on either of these ends the group, the
// holder with it, by SIGKILL to "my own process group" (no number is
// named):
//
//   - the checker's writing on the line ends: it ended it, or the checker's
//     process ended, however it did;
//   - the adapter ends (said first: exited).
//
// Nothing else does: a signal to the holder is taken and dropped, because
// the adapter may signal its own process group, and the holder is in it.
//
// Before step 2 the holder ends nothing and nothing has to be ended: when
// the holder goes, for whatever reason, the process of step 1 finds its go
// ended and runs nothing.
//
// It returns only when no adapter program was run.
//
// Not covered: a holder that, after step 2, is ended alone by SIGKILL, by a
// signal a Go program cannot take (on Linux 32 to 34) or by a fatal error
// of the Go runtime leaves its group. A stopped holder ends its group when
// it runs again: the checker continues it when it ends its writing (wake).
func Hold(argv []string) int {
	// The two are this process's alone: what it starts or becomes does not
	// get them (an adapter that held the line open would hide the holder's
	// end), but for the why, passed on to become by name.
	syscall.CloseOnExec(holdLine)
	syscall.CloseOnExec(holdWhy)
	if len(argv) > 0 && argv[0] == becomeWord {
		return become(argv[1:])
	}
	line, why := os.NewFile(holdLine, "line"), os.NewFile(holdWhy, "why")
	say := func(format string, a ...any) {
		fmt.Fprintln(line, strings.NewReplacer("\n", " ", "\r", " ").Replace(fmt.Sprintf(format, a...)))
	}
	// The words that made this process call Hold: they make the next one
	// call it too.
	route := len(os.Args) - len(argv)
	if len(argv) == 0 || route < 1 || !slices.Equal(os.Args[route:], argv) {
		say("%s Hold wants the end of os.Args, with an adapter command", saidFailed)
		return 1
	}
	ended := make(chan bool, 2)
	read := func() {
		var b [1]byte
		n, _ := line.Read(b[:])
		ended <- !(n == 1 && b[0] == holdGo)
	}
	say(saidHeld)

	// The gate.
	go read()
	if <-ended {
		return 0
	}

	// Step 1. Until step 2 a return ends nothing: see above.
	goR, goW, err := os.Pipe()
	if err != nil {
		say("%s %v", saidFailed, err)
		return 1
	}
	cmd := exec.Command(os.Args[0], append(append(append([]string{}, os.Args[1:route]...), becomeWord), argv...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{goR, why} // holdLine, holdWhy of become
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	started, exited := make(chan error, 1), make(chan error, 1)
	go func() { started <- cmd.Start() }() // and no Wait yet: see step 2
	go read()                              // whatever comes now, a byte too, is the end
	select {
	case err := <-started:
		if err != nil {
			say("%s %v", saidFailed, err)
			return 1
		}
	case <-ended:
		return 1
	}
	goR.Close()
	why.Close()
	// The adapter's streams are the adapter's: an adapter that closes its
	// stdout must be seen to, and this process may be stopped from the
	// moment the adapter's program runs.
	os.Stdin.Close()
	os.Stdout.Close()
	os.Stderr.Close()

	// Step 2. The group is joined by the number of a child that this
	// process alone can reap and has not reaped: alive or ended, the number
	// is the child's until the Wait below, which is after the join. (Found
	// by a run: with the Wait under way before the join, a child that was
	// SIGKILLed from outside was reaped, its number given to another group
	// leader of the session, and the holder joined and ended that group.)
	// It is the only use of a number here, and it is not a signal. A
	// setpgid that succeeds is the join: it moves this process into a group
	// of its session that exists, and the group with that number is the
	// child's while the number is. (Not checked again with getpgrp: Go has
	// no getpgrp on aix, illumos and solaris, and the one path is for every
	// unix. Review #157 r1.)
	adapter := cmd.Process
	signal.Notify(make(chan os.Signal, 1)) // every signal that can be taken: dropped
	if err := syscall.Setpgid(0, adapter.Pid); err != nil {
		say("%s the holder cannot join the adapter's process group: %v", saidFailed, err)
		return 1 // its go ends with this process: it runs nothing
	}
	defer func() { endGroup(adapter) }() // however Hold is left from here, the group ends
	go func() { exited <- cmd.Wait() }() // the only reap, and only now

	// Step 3. Said before the go: from the go on, the adapter may stop its
	// group, this process with it, and nothing this process does after it
	// is waited for (the checker reads the why).
	holdStep(stepJoin)
	say(saidJoined)
	goW.Write([]byte{holdGo})
	goW.Close()
	holdStep(stepGone)
	select {
	case err := <-exited:
		switch st := cmd.ProcessState; {
		case st == nil:
			say("%s not its exit status could not be had: %v", saidExited, err)
		case st.Success():
			say("%s ok %s", saidExited, st)
		default:
			say("%s not %s", saidExited, st)
		}
		holdStep(stepExited)
	case <-ended:
	}
	return 1 // the group ends: the deferred endGroup
}

// become is the whole of the process that becomes the adapter. It leads a
// process group of its own (its holder started it so) and waits for one
// byte from its holder. Then it runs the adapter's program in its own
// place. A go that ends without the byte runs nothing: the holder is gone,
// or it did not join.
//
// The signals it was given ignored stay ignored for the adapter, as they do
// when the checker starts the adapter itself: nothing here touches them.
func become(argv []string) int {
	gate, why := os.NewFile(holdLine, "go"), os.NewFile(holdWhy, "why")
	var b [1]byte
	if n, _ := gate.Read(b[:]); n != 1 || b[0] != holdGo {
		return 0
	}
	if len(argv) == 0 {
		fmt.Fprint(why, "no adapter command")
		return 1
	}
	holdStep(stepExec)
	path, err := exec.LookPath(argv[0])
	if err == nil {
		// Worded as the os package words a start that failed, which is what
		// the checker printed when it started the adapter itself.
		err = &os.PathError{Op: "fork/exec", Path: path, Err: syscall.Exec(path, argv, os.Environ())}
	}
	fmt.Fprint(why, err)
	return 1
}

// linePair is a connected pair of stream sockets: the checker's end, and
// the holder's (its holdLine), both close-on-exec. The checker ends its
// writing with CloseWrite and reads the holder's words to their end.
func linePair() (checker *net.UnixConn, holder *os.File, err error) {
	syscall.ForkLock.RLock() // no fork between the pair and its close-on-exec
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, os.NewSyscallError("socketpair", err)
	}
	mine := os.NewFile(uintptr(fds[0]), "line")
	defer mine.Close() // FileConn has its own descriptor
	conn, err := net.FileConn(mine)
	if err != nil {
		syscall.Close(fds[1])
		return nil, nil, err
	}
	return conn.(*net.UnixConn), os.NewFile(uintptr(fds[1]), "line"), nil
}

// wake continues a holder that was stopped (an adapter that stops its own
// process group stops its holder), so that it finds the checker's writing
// ended. The checker calls it after it ended it. The signal goes through the
// holder's handle, which does not signal what it has reaped: no number.
func wake(holder *os.Process) { holder.Signal(syscall.SIGCONT) }

// endGroup ends the calling process's group, the calling process with it.
// It does not return. It is called only by a holder that has joined its
// adapter's group. The adapter is also ended through its handle (the holder
// is its parent and has not reaped it).
//
// The only signal this package sends to a group goes to pid 0, "my own
// group": there is no number that could have changed hands.
func endGroup(adapter *os.Process) {
	adapter.Kill()
	syscall.Kill(0, syscall.SIGKILL)
	os.Exit(1) // not reached: the signal has ended this process
}

// readNow reads what is on f's pipe without waiting for more: io.EOF once
// it is empty. f's read deadline has passed (stdoutUntilGone): it is
// cleared, as a raw read checks it too, and f.Read is not called again.
// The checker's stdoutPipe calls it; it is here, where the package's
// syscalls are (TestOnlyHoldSignals).
func readNow(f *os.File, b []byte) (int, error) {
	if err := f.SetReadDeadline(time.Time{}); err != nil {
		return 0, err
	}
	sc, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	if rerr := sc.Read(func(fd uintptr) bool {
		for {
			n, err = syscall.Read(int(fd), b)
			if err != syscall.EINTR {
				return true // the pipe is non-blocking: EAGAIN when empty
			}
		}
	}); rerr != nil {
		return 0, rerr
	}
	if n <= 0 { // empty (EAGAIN) or ended
		if err == nil || err == syscall.EAGAIN || err == syscall.EWOULDBLOCK {
			return 0, io.EOF
		}
		return 0, err
	}
	return n, nil
}
