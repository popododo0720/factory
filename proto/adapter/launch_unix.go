//go:build unix

package adapter

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// launch starts the adapter under a holder (Hold): a process of this
// checker's that ends the adapter's whole process group when its control
// closes. p.end closes the control, and that is all this process does to
// end an adapter: it signals neither the adapter nor a group, and nothing
// by number. (Its two signals go to the holder's handle: wake after the
// control closed, and Kill for a command that turned out not to be a
// holder.) false: no adapter was started, and why is recorded; with p.end
// set, start cleans up.
//
// Who ends what. The holder is started first and starts nothing until it
// is told to go, which is written with the control in this process's hands.
// So:
//
//   - cleanup closes the control and the holder ends the group; and so
//     does the end of this process, whatever ends it, because the control
//     closes with it.
//   - This process ends while the holder is still being started (between
//     its fork and the return of cmd.Start): the holder finds its control
//     ended and starts nothing.
func (c *checker) launch(p *proc, argv []string, stdin, stdout, stderr *os.File) bool {
	if len(c.opt.Hold) == 0 {
		c.add(RuleOptions, "Options.Hold is not set: an adapter is started only under a holder")
		return false
	}
	ctlR, ctlW, err := os.Pipe()
	if err != nil {
		c.add(RuleProcessExit, "pipe: %v", err)
		return false
	}
	repR, repW, err := os.Pipe()
	if err != nil {
		ctlR.Close()
		ctlW.Close()
		c.add(RuleProcessExit, "pipe: %v", err)
		return false
	}
	args := append(append(append([]string{}, c.opt.Hold[1:]...), c.bin), argv[1:]...)
	holder := exec.Command(c.opt.Hold[0], args...)
	holder.Dir = c.dirs[EnvWorkspace]
	holder.Env = c.env
	holder.Stdin, holder.Stdout, holder.Stderr = stdin, stdout, stderr
	holder.ExtraFiles = []*os.File{ctlR, repW} // holdControl, holdReport
	err = holder.Start()
	ctlR.Close()
	repW.Close()
	if err != nil {
		ctlW.Close()
		repR.Close()
		c.add(RuleOptions, "cannot start the holder %q: %v", c.opt.Hold[0], err)
		return false
	}
	var once sync.Once
	p.end = func() {
		once.Do(func() {
			ctlW.Close()
			wake(holder.Process)
		})
	}
	said := make(chan string, 4) // the holder's words before exited; closed when it is gone
	go p.hear(repR, holder, said)

	// From here on false is with p.end set: start cleans up.
	if why := c.wait(said, saidHeld); why != "" {
		// Not a holder: it does not end on its control. It is ended through
		// its handle (not a number: os.Process does not signal what it has
		// reaped).
		holder.Process.Kill()
		c.add(RuleOptions, "the holder %q did not hold: %s", c.opt.Hold[0], why)
		return false
	}
	if _, err := ctlW.Write([]byte{holdGo}); err != nil {
		c.add(RuleProcessExit, "cannot start %q: its holder's control: %v", argv[0], err)
		return false
	}
	if why := c.wait(said, saidStarted); why != "" {
		c.add(RuleProcessExit, "cannot start %q: %s", argv[0], why)
		return false
	}
	return true
}

// hear reads the holder's report to its end, then reaps the holder. The
// holder is never signalled, so when it is reaped does not matter.
func (p *proc) hear(report *os.File, holder *exec.Cmd, said chan<- string) {
	r := bufio.NewReader(report)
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
	report.Close()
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

// wait waits for the holder to say want. It returns "" then, and else why
// not.
func (c *checker) wait(said <-chan string, want string) string {
	t := time.NewTimer(holdWait)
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

// heard is one line of a holder's report: its first word and the rest.
func heard(r *bufio.Reader) (word, rest string, err error) {
	line, err := r.ReadString('\n')
	word, rest, _ = strings.Cut(strings.TrimSuffix(line, "\n"), " ")
	return word, rest, err
}
