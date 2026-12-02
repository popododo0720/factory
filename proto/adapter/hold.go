//go:build unix

package adapter

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
)

// The holder's two descriptors, after stdin, stdout and stderr (which are
// the adapter's): the checker's ExtraFiles, in this order. The process that
// becomes the adapter has the same two from its holder: its go, and why it
// could not run the adapter's program.
const (
	holdControl = 3 // read: one byte is "go"; its end is "end the group"
	holdReport  = 4 // write: the words below, a line each
	holdGo      = 'g'
)

// What a holder says on its report, in this order. Its end, with or without
// saidExited before it, is "the holder is gone, and it has ended its group".
const (
	saidHeld    = "held"    // the holder waits for go
	saidStarted = "started" // the adapter's program runs, the holder in its group
	saidFailed  = "failed"  // + why: no group to join, or the adapter did not start; nothing runs
	saidExited  = "exited"  // + "ok" or "not" + the adapter's exit as the os package words it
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
// The holder says held and waits for one byte on its control. Only then
// does it start the adapter, in three steps:
//
//  1. It starts this program once more (become), in a new process group
//     that the new process leads. That process waits for a go of its own.
//  2. The holder joins that group, and from then on takes and drops signals.
//  3. It says go. The waiting process then becomes the adapter: it runs the
//     adapter's program in its own place, same process, same group.
//
// So the adapter leads its process group, as it does under the runner, and
// its program never runs unless the holder is in that group and holds the
// adapter's handle. From step 2 on either of these ends the group, the
// holder with it, by SIGKILL to "my own process group" (no number is
// named):
//
//   - the control ends: the checker closed it, or the checker's process
//     ended, however it did;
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
// it runs again: the checker continues it when it closes the control
// (wake).
func Hold(argv []string) int {
	// The two are this process's alone: what it starts or becomes does not
	// get them (an adapter that held the report open would hide the
	// holder's end).
	syscall.CloseOnExec(holdControl)
	syscall.CloseOnExec(holdReport)
	if len(argv) > 0 && argv[0] == becomeWord {
		return become(argv[1:])
	}
	ctl, rep := os.NewFile(holdControl, "control"), os.NewFile(holdReport, "report")
	say := func(format string, a ...any) {
		fmt.Fprintln(rep, strings.NewReplacer("\n", " ", "\r", " ").Replace(fmt.Sprintf(format, a...)))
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
		n, _ := ctl.Read(b[:])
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
	whyR, whyW, err := os.Pipe()
	if err != nil {
		say("%s %v", saidFailed, err)
		return 1
	}
	cmd := exec.Command(os.Args[0], append(append(append([]string{}, os.Args[1:route]...), becomeWord), argv...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{goR, whyW} // holdControl, holdReport of become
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
	whyW.Close()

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

	// Step 3.
	goW.Write([]byte{holdGo})
	goW.Close()
	became := make(chan string, 1)
	go func() {
		why, _ := io.ReadAll(whyR) // its end with no word: the adapter's program runs
		became <- string(why)
	}()
	select {
	case why := <-became:
		if why != "" {
			say("%s %s", saidFailed, why)
			return 1
		}
	case <-ended:
		return 1
	}
	// The adapter's streams are the adapter's: an adapter that closes its
	// stdout must be seen to.
	os.Stdin.Close()
	os.Stdout.Close()
	os.Stderr.Close()
	say(saidStarted)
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
	gate, why := os.NewFile(holdControl, "go"), os.NewFile(holdReport, "why")
	var b [1]byte
	if n, _ := gate.Read(b[:]); n != 1 || b[0] != holdGo {
		return 0
	}
	if len(argv) == 0 {
		fmt.Fprint(why, "no adapter command")
		return 1
	}
	path, err := exec.LookPath(argv[0])
	if err == nil {
		// Worded as the os package words a start that failed, which is what
		// the checker printed when it started the adapter itself.
		err = &os.PathError{Op: "fork/exec", Path: path, Err: syscall.Exec(path, argv, os.Environ())}
	}
	fmt.Fprint(why, err)
	return 1
}

// wake continues a holder that was stopped (an adapter that stops its own
// process group stops its holder), so that it finds its control ended. The
// checker calls it after it closed the control. The signal goes through the
// holder's handle, which does not signal what it has reaped: no number. A
// variable for a test only (review #180 r1: a wake whose effect the group's
// stop undid).
var wake = func(holder *os.Process) { holder.Signal(syscall.SIGCONT) }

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
