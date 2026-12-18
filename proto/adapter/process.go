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
	lines    chan item     // closed at stdout EOF or after cleanup
	quit     chan struct{} // closed by cleanup: readers stop delivering
	broken   bool          // a fatal stream violation was already recorded
	exitedAt time.Time     // when the exit was first seen by next
	cut      bool          // stdout's pipe takes a deadline: its reading ends with the group (stdoutUntilGone)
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
		lines: make(chan item), quit: make(chan struct{}), exited: make(chan struct{}), gone: make(chan struct{})}
	ok := c.launch(p, argv, pipes[0][0], pipes[1][1], pipes[2][1])
	pipes[0][0].Close()
	pipes[1][1].Close()
	pipes[2][1].Close()
	if !ok {
		if p.end == nil { // nothing was started
			p.end = func() {}
			close(p.gone)
		}
		p.cleanup()
		return nil, false
	}
	p.cut = p.outR.SetReadDeadline(time.Time{}) == nil
	go p.readStdout()
	go p.readStderr()
	go p.stdoutUntilGone()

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

func (p *proc) readStdout() {
	defer close(p.lines)
	r := bufio.NewReaderSize(&stdoutPipe{f: p.outR}, 64<<10)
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

// cutDeadline is strictly non-zero and in the past so SetReadDeadline
// expires immediately once the group ends regardless of clock skew.
var cutDeadline = time.Unix(1, 0)

// stdoutPipe reads stdout's pipe. Once stdoutUntilGone has put a past
// deadline on it, it reads what is on the pipe without waiting (readNow)
// until it first finds it empty, and from then on it has ended: what a
// process out of the group writes after that is not read (SPEC 1; review
// #187 r2).
type stdoutPipe struct {
	f     *os.File
	cut   bool
	ended bool
}

func (s *stdoutPipe) Read(b []byte) (int, error) {
	if s.ended {
		return 0, io.EOF
	}
	if !s.cut {
		n, err := s.f.Read(b)
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
		s.cut = true
	}
	n, err := readNow(s.f, b)
	s.ended = err != nil
	return n, err
}

// stdoutUntilGone ends the reading of stdout once the adapter's process
// group has ended (gone): the pipe is read until it is first found empty
// (stdoutPipe), so every line on it when the group ended is judged (SPEC
// 1). A line that a process of the group wrote after the adapter exited and
// before the group ended is judged, however long after the exit (review
// #187 r1: one 800ms after it was not, as a grace of 500ms after the exit
// ended the reading), if the group ends within the exit timeout (stop,
// drainUntil). Without a deadline on the pipe (p.cut false), next ends the
// reading exitGrace after the exit.
func (p *proc) stdoutUntilGone() {
	if !p.cut {
		return
	}
	select {
	case <-p.gone:
		p.outR.SetReadDeadline(cutDeadline)
	case <-p.quit:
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
// seconds.
func (p *proc) cleanup() {
	if p.done {
		return
	}
	p.done = true
	p.end()
	close(p.quit)
	select {
	case <-p.gone:
	case <-time.After(5 * time.Second):
	}
	p.stdin.Close()
	p.outR.Close()
	p.errR.Close()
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

// exitSeen runs when next has seen the adapter's exit. It does nothing but
// in this package's tests (SetExitSeen).
var exitSeen = func() {}

// exitGrace is how long lines may still arrive after the adapter exited,
// where stdout's pipe takes no deadline (p.cut false). A child of the
// adapter may keep stdout open; do not wait for it.
const exitGrace = 500 * time.Millisecond

// next reads one line and applies the single-line rules. It returns
// gotStop when stdout ends: at its end, or once the group has ended and what
// was on the pipe is read (stdoutUntilGone); or, without that, when the
// adapter has exited and no line came within exitGrace.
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
			exitSeen()
		case <-grace:
			return Event{}, nil, gotStop
		case <-t.C:
			return Event{}, nil, gotTimeout
		}
	}
}

// exitWatch returns the channel that reports the exit (until it has been
// seen) and, after it, the end of the grace period where stdout's pipe
// takes no deadline (else stdout ends with the group: none).
func (p *proc) exitWatch() (<-chan struct{}, <-chan time.Time) {
	switch {
	case p.exitedAt.IsZero():
		return p.exited, nil
	case p.cut: // stdout ends with the group
		return nil, nil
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
// exit 0, and its group and stdout to end, within the exit timeout. Lines
// printed meanwhile are checked as late output.
func (c *checker) stop(p *proc) {
	defer p.cleanup()
	switch c.drainUntil(p, time.Now().Add(settle)) {
	case running:
	case stdoutClosed:
		if !p.broken {
			c.add(RuleProcessExit, "adapter closed stdout before stdin closed (%s)", p.exitText())
		}
		return
	default:
		if !p.broken {
			c.add(RuleProcessExit, "adapter exited (%s) before stdin closed", p.exitText())
		}
		return
	}
	p.stdin.Close()
	switch c.drainUntil(p, time.Now().Add(c.opt.ExitTimeout)) { // the exit timeout starts here
	case running, stdoutClosed:
		c.add(RuleProcessExit, "adapter did not exit within %s after stdin closed", c.opt.ExitTimeout)
	case exitedGroupOpen:
		c.add(RuleProcessExit, "adapter exited (%s), and its process group had not ended %s after stdin closed: what its processes wrote from then on was not judged", p.exitMsg, c.opt.ExitTimeout)
	case exitedStdoutOpen:
		c.add(RuleProcessExit, "adapter exited (%s), and its stdout had not ended %s after stdin closed: what came from then on was not judged", p.exitMsg, c.opt.ExitTimeout)
	default:
		if !p.broken && !p.exitOK {
			c.add(RuleProcessExit, "adapter exited with %s after stdin closed, want exit status 0", p.exitMsg)
		}
	}
}

// drained is how drainUntil found the adapter at its deadline.
type drained int

const (
	running          drained = iota // it has not exited and stdout is still open
	stdoutClosed                    // stdout ended, it has not exited
	ended                           // it has exited, its group ended, and stdout finished (or broken)
	exitedGroupOpen                 // it has exited, its process group had not ended by deadline
	exitedStdoutOpen                // it has exited and its group ended, stdout had not finished by deadline
)

// drainUntil checks late lines until the adapter has exited, its group
// has ended (p.gone), and its stdout has finished, or until deadline.
func (c *checker) drainUntil(p *proc, deadline time.Time) drained {
	for {
		ev, raw, st := p.next(time.Until(deadline))
		switch st {
		case gotEvent:
			c.unexpected(ev, raw, "")
		case gotTimeout:
			select {
			case <-p.gone:
				return exitedStdoutOpen
			default:
			}
			select {
			case <-p.exited:
				return exitedGroupOpen
			default:
				return running
			}
		case gotStop:
			if p.broken {
				return ended
			}
			select {
			case <-p.gone:
				return ended
			default:
			}
			t := time.NewTimer(max(time.Until(deadline), 0))
			defer t.Stop()
			select {
			case <-p.gone:
				return ended
			case <-t.C:
				select {
				case <-p.gone:
					return ended
				default:
				}
				select {
				case <-p.exited:
					return exitedGroupOpen
				default:
					return stdoutClosed
				}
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
