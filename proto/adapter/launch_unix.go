//go:build unix

package adapter

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// launch starts the adapter under a holder (Hold): a process of this
// checker's that ends the adapter's whole process group when this process
// ends its writing on the holder's line. p.end ends it, and that is all
// this process does to end an adapter: it signals neither the adapter nor
// a group, and nothing by number. (Its two signals go to the holder's
// handle: wake after the writing ended, and Kill for a command that turned
// out not to be a holder.) false: no adapter was started, and why is
// recorded; with p.end set, start cleans up.
//
// Who ends what. The holder is started first and starts nothing until it
// is told to go, which is written with the line in this process's hands.
// So:
//
//   - cleanup ends the writing and the holder ends the group; and so does
//     the end of this process, whatever ends it, because the line closes
//     with it.
//   - This process ends while the holder is still being started (between
//     its fork and the return of cmd.Start): the holder finds the line
//     ended and starts nothing.
//
// Whether the adapter's program runs is read from the why (holdWhy), not
// from the holder: an adapter may stop its group as its first act, and the
// holder with it.
func (c *checker) launch(p *proc, argv []string, stdin, stdout, stderr *os.File) bool {
	if len(c.opt.Hold) == 0 {
		c.add(RuleOptions, "Options.Hold is not set: an adapter is started only under a holder")
		return false
	}
	line, holderLine, err := linePair()
	if err != nil {
		c.add(RuleProcessExit, "%v", err)
		return false
	}
	whyR, whyW, err := os.Pipe()
	if err != nil {
		line.Close()
		holderLine.Close()
		c.add(RuleProcessExit, "pipe: %v", err)
		return false
	}
	defer whyR.Close()
	args := append(append(append([]string{}, c.opt.Hold[1:]...), c.bin), argv[1:]...)
	holder := exec.Command(c.opt.Hold[0], args...)
	holder.Dir = c.dirs[EnvWorkspace]
	holder.Env = c.env
	holder.Stdin, holder.Stdout, holder.Stderr = stdin, stdout, stderr
	holder.ExtraFiles = []*os.File{holderLine, whyW} // holdLine, holdWhy
	err = holder.Start()
	holderLine.Close()
	whyW.Close()
	if err != nil {
		line.Close()
		c.add(RuleOptions, "cannot start the holder %q: %v", c.opt.Hold[0], err)
		return false
	}
	var once sync.Once
	p.end = func() {
		once.Do(func() {
			line.CloseWrite()
			wake(holder.Process)
		})
	}
	said := make(chan string, 4) // the holder's words before exited; closed when it is gone
	go p.hear(line, holder, said)

	// From here on false is with p.end set: start cleans up.
	if why := c.wait(said, saidHeld, time.Now().Add(holdWait)); why != "" {
		// Not a holder: it does not end with the line. It is ended through
		// its handle (not a number: os.Process does not signal what it has
		// reaped).
		holder.Process.Kill()
		c.add(RuleOptions, "the holder %q did not hold: %s", c.opt.Hold[0], why)
		return false
	}
	// After go, one deadline for the whole start: joined and the why
	// (review #177 r1: a wait of holdWait each let a start that took longer
	// than holdWait run). It bounds the wait (holdWait).
	until := time.Now().Add(holdWait)
	startDeadline(until)
	if _, err := line.Write([]byte{holdGo}); err != nil {
		c.add(RuleProcessExit, "cannot start %q: its holder's line: %v", argv[0], err)
		return false
	}
	if why := c.wait(said, saidJoined, until); why != "" {
		c.add(RuleProcessExit, "cannot start %q: %s", argv[0], why)
		return false
	}
	// The why ends with the exec of the adapter's program, or with the
	// process that was to become the adapter. The holder has no part in it.
	whyR.SetReadDeadline(until)
	why, err := io.ReadAll(whyR)
	switch {
	case err != nil:
		c.add(RuleProcessExit, "cannot start %q: it did not run within %s: %v", argv[0], holdWait, err)
		return false
	case len(why) > 0:
		c.add(RuleProcessExit, "cannot start %q: %s", argv[0], why)
		return false
	}
	return true
}

// hear reads the holder's words to their end, then reaps the holder. The
// holder is never signalled, so when it is reaped does not matter.
func (p *proc) hear(words io.ReadCloser, holder *exec.Cmd, said chan<- string) {
	r := bufio.NewReader(words)
	exited := false
	for {
		word, rest, err := heard(r)
		switch {
		case word == saidExited && !exited:
			ok, msg, _ := strings.Cut(rest, " ")
			p.exitOK, p.exitMsg = ok == "ok", msg
			exited = true
			close(p.exited)
		case word != "" && !exited:
			select {
			case said <- strings.TrimSpace(word + " " + rest):
			default: // more words than a holder has
			}
		}
		if err != nil {
			break
		}
	}
	words.Close()
	close(said)
	if !exited {
		p.exitMsg = "ended with its process group; its holder reported no exit status"
		close(p.exited)
	}
	holder.Wait()
	close(p.gone)
}

// holdWait bounds the wait for held, and the start after go. It is not the
// adapter's ready timeout: a holder that is slow to start says nothing
// about the adapter. It bounds this process's wait, not the exec: an
// adapter whose program comes to run between the deadline and the end of
// its group (start's cleanup, right after) runs until that end (review
// #183 r1). A variable for a test only (SetHoldWait).
var holdWait = 10 * time.Second

// startDeadline gets the start's one deadline after go. It does nothing but
// in this package's tests (SetStartDeadline): they check the read of the
// why ends at it, neither before nor long after (review #185 r1).
var startDeadline = func(until time.Time) {}

// wait waits until until for the holder to say want. It returns "" then,
// and else why not.
func (c *checker) wait(said <-chan string, want string, until time.Time) string {
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	select {
	case s, ok := <-said:
		switch word, rest, _ := strings.Cut(s, " "); {
		case !ok:
			return "it ended before it said " + want
		case word == want:
			return ""
		case word == saidFailed:
			return rest
		default:
			return fmt.Sprintf("it said %q, want %q (Options.Hold must run Hold)", s, want)
		}
	case <-t.C:
		return fmt.Sprintf("it did not say %s within %s", want, holdWait)
	}
}

// heard is one line of a holder's words: its first word and the rest.
func heard(r *bufio.Reader) (word, rest string, err error) {
	line, err := r.ReadString('\n')
	word, rest, _ = strings.Cut(strings.TrimSuffix(line, "\n"), " ")
	return word, rest, err
}
