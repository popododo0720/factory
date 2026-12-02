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
// out not to be a holder.) false: no adapter was started (and why is
// recorded, unless Stop closed); with p.end set, start cleans up.
//
// Who ends what (review #136 r1 to r3). The holder is started first and
// starts nothing until it is told to go. go is written after Stop was last
// looked at, with the line in this process's hands. So:
//
//   - Stop closed before go: no adapter starts.
//   - Stop closes after go: endOnStop ends the writing and the holder ends
//     the group; so does cleanup; and so does the end of this process,
//     whatever ends it, because the line closes with it.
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
		once.Do(func() { line.CloseWrite() })
		// Every call wakes, not the first only: the adapter may stop its
		// group again after a wake, before the holder found its writing
		// ended (review #180 r1: Stop's wake, then the group stopped, and
		// cleanup's call woke nothing).
		wake(holder.Process)
	}
	said := make(chan string, 4) // the holder's words before exited; closed when it is gone
	go p.hear(line, holder, said)
	go p.endOnStop()

	// A false return: start cleans up (p.end is set). After Stop it says
	// nothing; whether Stop closed is never read from the holder's words
	// (review #180 r1: a holder's "failed stopped" was taken for it).
	fail := func(rule, format string, a ...any) bool {
		c.add(rule, format, a...)
		return false
	}
	if why, stop := c.wait(said, saidHeld); stop || why != "" {
		// Not known to be a holder, Stop or not (review #162 r1): it may not
		// end with the line. It is ended through its handle (not a number:
		// os.Process does not signal what it has reaped). Before go a
		// holder has started nothing that runs CMD.
		holder.Process.Kill()
		if stop {
			return false
		}
		return fail(RuleOptions, "the holder %q did not hold: %s", c.opt.Hold[0], why)
	}
	if startHook != nil {
		startHook(c.opt.Stop)
	}
	// The decision (review #136 r2): Stop is looked at last, then go.
	select {
	case <-c.opt.Stop:
		return false
	default:
	}
	if _, err := line.Write([]byte{holdGo}); err != nil {
		select {
		case <-c.opt.Stop: // endOnStop ended the writing
			return false
		default: // the holder's end of it (review #162 r1)
			return fail(RuleProcessExit, "cannot start %q: its holder's line: %v", argv[0], err)
		}
	}
	switch why, stop := c.wait(said, saidJoined); {
	case stop:
		return false
	case why != "":
		return fail(RuleProcessExit, "cannot start %q: %s", argv[0], why)
	}
	// The why ends with the exec of the adapter's program, or with the
	// process that was to become the adapter. The holder has no part in it.
	// Stop ends the read at once, and start then cleans up (review #180
	// r2: it waited out holdWait).
	whyR.SetReadDeadline(time.Now().Add(holdWait))
	read := make(chan struct{})
	defer close(read)
	go func() {
		select {
		case <-c.opt.Stop:
			whyR.SetReadDeadline(time.Now())
		case <-read:
		}
	}()
	why, err := io.ReadAll(whyR)
	select {
	case <-c.opt.Stop:
		return false
	default:
	}
	switch {
	case err != nil:
		return fail(RuleProcessExit, "cannot start %q: it did not run within %s: %v", argv[0], holdWait, err)
	case len(why) > 0:
		return fail(RuleProcessExit, "cannot start %q: %s", argv[0], why)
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

// holdWait bounds each wait for a holder's word. It is not the adapter's
// ready timeout: a holder that is slow to start says nothing about the
// adapter.
const holdWait = 10 * time.Second

// wait waits for the holder to say want. It returns "" then, stop when
// Stop closed first, and else why not.
func (c *checker) wait(said <-chan string, want string) (why string, stop bool) {
	t := time.NewTimer(holdWait)
	defer t.Stop()
	select {
	case s, ok := <-said:
		switch word, rest, _ := strings.Cut(s, " "); {
		case !ok:
			return "it ended before it said " + want, false
		case word == want:
			return "", false
		case word == saidFailed:
			return rest, false
		default:
			return fmt.Sprintf("it said %q, want %q (Options.Hold must run Hold)", s, want), false
		}
	case <-c.opt.Stop:
		return "", true
	case <-t.C:
		return fmt.Sprintf("it did not say %s within %s", want, holdWait), false
	}
}

// heard is one line of a holder's words: its first word and the rest.
func heard(r *bufio.Reader) (word, rest string, err error) {
	line, err := r.ReadString('\n')
	word, rest, _ = strings.Cut(strings.TrimSuffix(line, "\n"), " ")
	return word, rest, err
}
