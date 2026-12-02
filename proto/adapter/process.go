package adapter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// MaxLineBytes is the longest stdout line an adapter may print, newline
// excluded. Large content belongs in FACTORY_BLOB_DIR.
const MaxLineBytes = 16 << 20

// stderr lines longer than this are cut in the transcript; the rest of the
// line is still read and dropped.
const maxStderrLog = 4 << 10

// item is one stdout line, or why the stream broke.
type item struct {
	raw       []byte
	noNewline bool // last bytes before EOF had no newline
	tooLong   bool // line exceeded MaxLineBytes; reading stopped
}

// proc is one running adapter. Its stdout EOF and its exit are watched
// separately: an adapter can close stdout and keep running, and a child of
// the adapter can keep stdout open after the adapter exited.
type proc struct {
	c        *checker
	stdin    io.WriteCloser
	outR     *os.File
	errR     *os.File
	errDone  chan struct{} // closed when readStderr returned (or never ran): its last Log write is done
	lines    chan item     // closed at stdout EOF or after cleanup
	quit     chan struct{} // closed by cleanup: readers stop delivering
	broken   bool          // a fatal stream violation was already recorded
	exitedAt time.Time     // when the exit was first seen by next
	done     bool          // cleanup ran

	// launch's (launch_unix.go, launch_other.go): how this adapter process
	// is ended, and how its end is told.
	end     func()        // ends the adapter and what it started; safe to call again, and from two goroutines
	exited  chan struct{} // closed when the adapter has ended
	exitOK  bool          // exit status 0; set before exited closes
	exitMsg string        // the exit in words; set before exited closes
	gone    chan struct{} // closed when nothing is left to wait for: end has done its work
}

// resolveCommand makes argv[0] independent of the adapter's working
// directory, which is the temporary workspace and not the caller's cwd.
func resolveCommand(argv0 string) (string, error) {
	if strings.ContainsRune(argv0, '/') || strings.ContainsRune(argv0, filepath.Separator) {
		abs, err := filepath.Abs(argv0)
		if err != nil {
			return "", err
		}
		argv0 = abs
	}
	return exec.LookPath(argv0)
}

// startHook, in tests, runs once a start is prepared, just before Stop is
// looked at for the last time.
var startHook func(stop <-chan struct{})

// start starts one adapter process (launch) and waits for its ready line.
func (c *checker) start(argv []string) (*proc, bool) {
	var pipes [3][2]*os.File // stdin, stdout, stderr: [read, write]
	closeAll := func() {
		for _, p := range pipes {
			if p[0] != nil {
				p[0].Close()
				p[1].Close()
			}
		}
	}
	for i := range pipes {
		r, w, err := os.Pipe()
		if err != nil {
			closeAll()
			c.add(RuleProcessExit, "pipe: %v", err)
			return nil, false
		}
		pipes[i] = [2]*os.File{r, w}
	}
	p := &proc{c: c, stdin: pipes[0][1], outR: pipes[1][0], errR: pipes[2][0],
		lines: make(chan item), quit: make(chan struct{}), exited: make(chan struct{}), gone: make(chan struct{}),
		errDone: make(chan struct{})}
	ok := c.launch(p, argv, pipes[0][0], pipes[1][1], pipes[2][1])
	pipes[0][0].Close()
	pipes[1][1].Close()
	pipes[2][1].Close()
	if !ok {
		close(p.errDone)  // no reader
		if p.end == nil { // nothing was started
			p.end = func() {}
			close(p.gone)
		}
		p.cleanup()
		return nil, false
	}
	go p.readStdout()
	go p.readStderr()

	// Handshake: the first line is ready.
	ev, raw, st := p.next(c.opt.ReadyTimeout)
	switch {
	case st == gotTimeout:
		c.add(RuleReadyFirst, "no ready line within %s", c.opt.ReadyTimeout)
	case st == gotStop:
		if !p.broken {
			c.add(RuleReadyFirst, "stdout closed before ready (%s)", p.exitText())
		}
	case st == gotBad:
		c.add(RuleReadyFirst, "first line is not a valid ready line: %s", clip(string(raw)))
	case ev.Type != EvReady:
		c.add(RuleReadyFirst, "first line has type %q, want %q", ev.Type, EvReady)
	case ev.Protocol != ProtocolVersion:
		// already recorded as ready.protocol by parseLine
	default:
		return p, true
	}
	p.cleanup()
	return nil, false
}

// endOnStop ends the adapter when Options.Stop closes.
func (p *proc) endOnStop() {
	select {
	case <-p.c.opt.Stop:
		p.end()
	case <-p.quit:
	}
}

func (p *proc) readStdout() {
	defer close(p.lines)
	r := bufio.NewReaderSize(p.outR, 64<<10)
	for {
		var line []byte
		var err error
		for {
			var frag []byte
			frag, err = r.ReadSlice('\n')
			line = append(line, frag...)
			if len(line) > MaxLineBytes+1 {
				p.deliver(item{raw: line[:200], tooLong: true})
				return
			}
			if err != bufio.ErrBufferFull {
				break
			}
		}
		if len(line) > 0 {
			it := item{raw: bytes.TrimSuffix(line, []byte("\n"))}
			it.noNewline = err != nil
			if !p.deliver(it) {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *proc) deliver(it item) bool {
	select {
	case p.lines <- it:
		return true
	case <-p.quit:
		return false
	}
}

// readStderr keeps draining stderr whatever its line length, so the
// adapter never blocks on it.
func (p *proc) readStderr() {
	defer close(p.errDone)
	r := bufio.NewReaderSize(p.errR, maxStderrLog)
	cut := false
	for {
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 && !cut {
			p.c.log("! ", bytes.TrimRight(frag, "\r\n"))
		}
		cut = err == bufio.ErrBufferFull // rest of a long line: drop
		if err != nil && err != bufio.ErrBufferFull {
			return
		}
	}
}

// errSendTimeout means the adapter did not read a command in time.
var errSendTimeout = errors.New("not read in time")

// send writes one command and gives up at deadline: an adapter that does
// not read stdin must not hold the checker. A write that timed out is
// abandoned; cleanup closes stdin, which ends it.
func (p *proc) send(cmd Command, deadline time.Time) error {
	b, _ := json.Marshal(cmd)
	p.c.log("> ", b)
	done := make(chan error, 1)
	go func() {
		_, err := p.stdin.Write(append(b, '\n'))
		done <- err
	}()
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return errSendTimeout
	}
}

// sendFailed records why a command could not be sent.
func (c *checker) sendFailed(p *proc, turn, what string, timeout time.Duration, timeoutRule string, err error) {
	if errors.Is(err, errSendTimeout) {
		c.add(timeoutRule, "%s: adapter did not read the %s within %s (%s)", turn, what, timeout, p.exitText())
		return
	}
	c.add(RuleProcessExit, "%s: adapter stopped reading stdin: %v (%s)", turn, err, p.exitText())
}

// cleanup ends the adapter and everything it started (launch says how
// far that goes), and stops the readers. It never waits longer than a few
// seconds, but for a Log write that blocks (Options.Log).
func (p *proc) cleanup() {
	if p.done {
		return
	}
	p.done = true
	p.end()
	close(p.quit)
	// The end is told again until the holder is gone: a wake that came
	// before the adapter stopped its group continued nothing (review #180
	// r2: the group stopped after Stop's wake and cleanup's). Gone is the
	// holder's own end, after it ended the group. An adapter that stops its
	// group faster than this, without end, is not covered (rationale 8.11).
	again := time.NewTicker(endAgain)
	defer again.Stop()
	limit := time.After(5 * time.Second)
wait:
	for {
		select {
		case <-p.gone:
			break wait
		case <-limit:
			break wait
		case <-again.C:
			p.end()
		}
	}
	p.stdin.Close()
	p.outR.Close()
	p.errR.Close()
	// Its last Log write is waited for (review #180 r1: Conformance
	// returned while one was held, and a caller could close the writer
	// under it). Closing errR ends its read.
	<-p.errDone
}

// exitText describes the process state without waiting for it.
func (p *proc) exitText() string {
	select {
	case <-p.exited:
		return p.exitMsg
	default:
		return "process still running"
	}
}

type got int

const (
	gotEvent   got = iota
	gotBad         // a line was read but cannot be followed as an event (already recorded)
	gotTimeout     // nothing within the timeout
	gotStop        // stdout ended or broke; no more lines
)

// endAgain is how often cleanup tells the end again while it waits for the
// holder to be gone.
const endAgain = 50 * time.Millisecond

// exitGrace is how long lines may still arrive after the adapter exited.
// A child of the adapter may keep stdout open; do not wait for it.
const exitGrace = 500 * time.Millisecond

// next reads one line and applies the single-line rules. It returns
// gotStop when stdout ends, or when the adapter has exited and no line came
// within exitGrace.
func (p *proc) next(timeout time.Duration) (Event, []byte, got) {
	if timeout <= 0 {
		return Event{}, nil, gotTimeout
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		exited, grace := p.exitWatch()
		select {
		case it, ok := <-p.lines:
			if !ok {
				return Event{}, nil, gotStop
			}
			return p.take(it)
		case <-exited:
			p.exitedAt = time.Now()
		case <-grace:
			return Event{}, nil, gotStop
		case <-t.C:
			return Event{}, nil, gotTimeout
		}
	}
}

// exitWatch returns the channel that reports the exit (until it has been
// seen) and, after it, the end of the grace period.
func (p *proc) exitWatch() (<-chan struct{}, <-chan time.Time) {
	if p.exitedAt.IsZero() {
		return p.exited, nil
	}
	return nil, time.After(time.Until(p.exitedAt.Add(exitGrace)))
}

func (p *proc) take(it item) (Event, []byte, got) {
	p.c.log("< ", it.raw)
	switch {
	case it.tooLong:
		p.c.add(RuleLineJSON, "line longer than %d bytes: %s", MaxLineBytes, clip(string(it.raw)))
		p.broken = true
		p.cleanup()
		return Event{}, nil, gotStop
	case it.noNewline:
		p.c.add(RuleLineJSON, "last line has no newline: %s", clip(string(it.raw)))
	}
	ev, ok, vs := parseLine(it.raw)
	p.c.vs = append(p.c.vs, vs...)
	if !ok {
		return ev, it.raw, gotBad
	}
	return ev, it.raw, gotEvent
}

// settle is how long stop waits before closing stdin, to see whether the
// adapter exits on its own (which it must not).
const settle = 100 * time.Millisecond

// stop expects the adapter to still run, closes stdin and expects it to
// exit 0 within the exit timeout. Lines printed meanwhile are checked as
// late output.
func (c *checker) stop(p *proc) {
	defer p.cleanup()
	if c.drainUntil(p, time.Now().Add(settle)) {
		if !p.broken {
			c.add(RuleProcessExit, "adapter exited (%s) before stdin closed", p.exitText())
		}
		return
	}
	p.stdin.Close()
	if !c.drainUntil(p, time.Now().Add(c.opt.ExitTimeout)) { // the exit timeout starts here
		c.add(RuleProcessExit, "adapter did not exit within %s after stdin closed", c.opt.ExitTimeout)
		return
	}
	if !p.broken && !p.exitOK {
		c.add(RuleProcessExit, "adapter exited with %s after stdin closed, want exit status 0", p.exitMsg)
	}
}

// drainUntil checks late lines until the adapter has exited and its stdout
// is drained (or exitGrace passed), or until deadline. It reports whether
// the adapter exited.
func (c *checker) drainUntil(p *proc, deadline time.Time) bool {
	for {
		ev, raw, st := p.next(time.Until(deadline))
		switch st {
		case gotEvent:
			c.unexpected(ev, raw, "")
		case gotTimeout:
			select {
			case <-p.exited:
				return true
			default:
				return false
			}
		case gotStop:
			t := time.NewTimer(max(time.Until(deadline), 0))
			defer t.Stop()
			select {
			case <-p.exited:
				return true
			case <-t.C:
				return false
			}
		}
	}
}

// adapterEnv is the parent's environment without any FACTORY_* variable,
// then the checker's own values, then extra. extra may not set FACTORY_*
// variables other than FACTORY_CREDENTIAL_FILE. With foldCase (Windows),
// names compare without case, as the OS does.
func adapterEnv(parent []string, own map[string]string, extra []string, foldCase bool) ([]string, error) {
	norm := func(k string) string {
		if foldCase {
			return strings.ToUpper(k)
		}
		return k
	}
	var env []string
	for _, kv := range parent {
		if k, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(norm(k), "FACTORY_") {
			env = append(env, kv)
		}
	}
	for _, k := range []string{EnvAgentID, EnvAgentName, EnvWorkspace, EnvSessionDir, EnvBlobDir} {
		env = append(env, k+"="+own[k])
	}
	for _, kv := range extra {
		k, _, ok := strings.Cut(kv, "=")
		switch {
		case !ok || k == "":
			return nil, fmt.Errorf("env %q is not KEY=VALUE", kv)
		case strings.HasPrefix(norm(k), "FACTORY_") && norm(k) != EnvCredentialFile:
			return nil, fmt.Errorf("env %s is set by adapter-test or left unset on purpose; only %s may be passed", k, EnvCredentialFile)
		}
		env = append(env, kv)
	}
	return env, nil
}
