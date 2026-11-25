package adapter

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Violation is one broken rule. Rule is one of the Rule* ids in SPEC.md.
type Violation struct {
	Rule   string
	Detail string
}

func (v Violation) String() string { return v.Rule + ": " + v.Detail }

// Rule ids. SPEC.md explains each one.
const (
	RuleLineJSON           = "line.json"
	RuleEventType          = "event.type"
	RuleEventFields        = "event.fields"
	RuleReadyFirst         = "ready.first"
	RuleReadyProtocol      = "ready.protocol"
	RuleReadyOnce          = "ready.once"
	RuleTurnID             = "turn.id"
	RuleTurnEnd            = "turn.end"
	RuleTurnOutcome        = "turn.outcome"
	RuleTurnCompleted      = "turn.completed"
	RuleContextFirst       = "context.first"
	RuleContextModel       = "context.model"
	RuleContextInstruction = "context.instructions"
	RuleStepOrder          = "step.order"
	RuleToolPair           = "tool.pair"
	RuleBlobFile           = "blob.file"
	RuleSessionResume      = "session.resume"
	RuleSessionIsolated    = "session.isolated"
	RuleAbort              = "abort.outcome"
	RuleProcessExit        = "process.exit"
)

// Options tune a conformance run. The zero value is usable.
type Options struct {
	// Env is added to the adapter's environment after the FACTORY_* values,
	// e.g. FACTORY_CREDENTIAL_FILE or the secrets the harness needs.
	Env []string
	// Models are two model names the harness accepts. The run switches
	// between them to check that the model of each turn is used.
	// Default: "conformance-model-a", "conformance-model-b".
	Models [2]string
	// Timeouts. Defaults: ready 30s, turn 5m, abort 30s, exit 10s.
	ReadyTimeout time.Duration
	TurnTimeout  time.Duration
	AbortTimeout time.Duration
	ExitTimeout  time.Duration
	// Log, when set, receives the transcript: "> " lines sent, "< " lines
	// received, "! " the adapter's stderr.
	Log io.Writer
}

func (o *Options) defaults() {
	if o.Models[0] == "" {
		o.Models[0] = "conformance-model-a"
	}
	if o.Models[1] == "" {
		o.Models[1] = "conformance-model-b"
	}
	if o.ReadyTimeout == 0 {
		o.ReadyTimeout = 30 * time.Second
	}
	if o.TurnTimeout == 0 {
		o.TurnTimeout = 5 * time.Minute
	}
	if o.AbortTimeout == 0 {
		o.AbortTimeout = 30 * time.Second
	}
	if o.ExitTimeout == 0 {
		o.ExitTimeout = 10 * time.Second
	}
}

// Conformance runs a scripted conversation against an adapter command and
// reports every rule it breaks. No violations means the adapter passes.
//
// The script: start the adapter, run two turns in one session (switching
// model and instructions), abort a third turn, close stdin; start it again
// with the same directories, check that the first session continues and that
// a new session does not see it, close stdin.
func Conformance(adapterCmd []string, opt Options) []Violation {
	opt.defaults()
	c := &checker{opt: opt}
	if len(adapterCmd) == 0 {
		c.add(RuleProcessExit, "no adapter command given")
		return c.vs
	}
	root, err := os.MkdirTemp("", "factory-adapter-test-")
	if err != nil {
		c.add(RuleProcessExit, "cannot create temp dir: %v", err)
		return c.vs
	}
	defer os.RemoveAll(root)
	c.dirs = map[string]string{EnvWorkspace: "workspace", EnvSessionDir: "session", EnvBlobDir: "blob"}
	for env, name := range c.dirs {
		p := filepath.Join(root, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			c.add(RuleProcessExit, "cannot create %s: %v", p, err)
			return c.vs
		}
		c.dirs[env] = p
	}
	c.script(adapterCmd)
	return c.vs
}

type checker struct {
	opt  Options
	dirs map[string]string // env name -> path
	vs   []Violation
	// turn ids that already ended, to recognise late lines for them
	ended map[string]bool
	logMu sync.Mutex // stderr is logged from its own goroutine
}

func (c *checker) add(rule, format string, a ...any) {
	c.vs = append(c.vs, Violation{Rule: rule, Detail: fmt.Sprintf(format, a...)})
}

func (c *checker) script(cmd []string) {
	word := codeWord()
	sessA, sessB, sessC := "sess-"+randHex(4), "sess-"+randHex(4), "sess-"+randHex(4)
	instr := func(n int) string { return fmt.Sprintf("conformance-instructions-%s-%d", randHex(4), n) }
	m := c.opt.Models
	c.ended = map[string]bool{}

	// First process: two turns in one session, then an aborted turn.
	p, ok := c.start(cmd)
	if !ok {
		return
	}
	t1 := Command{Type: CmdTurn, TurnID: "turn-1", SessionID: sessA, Model: m[0], Instructions: instr(1),
		Input: fmt.Sprintf("Remember this code word: %s. Reply with OK.", word)}
	if !c.wantCompleted(p, t1) {
		return
	}
	// An abort for a turn that already ended must be ignored.
	if !p.send(Command{Type: CmdAbort, TurnID: t1.TurnID}) {
		c.add(RuleProcessExit, "adapter stopped reading stdin")
		p.kill()
		return
	}
	t2 := Command{Type: CmdTurn, TurnID: "turn-2", SessionID: sessA, Model: m[1], Instructions: instr(2),
		Input: "Reply with the single word: pong."}
	if !c.wantCompleted(p, t2) {
		return
	}
	t3 := Command{Type: CmdTurn, TurnID: "turn-3", SessionID: sessB, Model: m[0], Instructions: instr(3),
		Input: "Write a 3000-word essay on the history of bridges."}
	res, ok := c.runTurn(p, t3, true)
	if !ok {
		return
	}
	if res.end.Outcome != OutcomeAborted {
		c.add(RuleAbort, "%s: abort sent right after the turn, outcome %q, want %q", t3.TurnID, res.end.Outcome, OutcomeAborted)
	}
	if !c.stop(p) {
		return
	}

	// Second process, same directories: the session must continue.
	p, ok = c.start(cmd)
	if !ok {
		return
	}
	recall := "What was the code word I asked you to remember? Reply with the word only."
	t4 := Command{Type: CmdTurn, TurnID: "turn-4", SessionID: sessA, Model: m[0], Instructions: instr(4), Input: recall}
	if r, ok := c.runTurn(p, t4, false); !ok {
		return
	} else if c.completed(t4, r) && !strings.Contains(strings.ToLower(r.end.FinalText), word) {
		c.add(RuleSessionResume, "%s: after a restart, session %s did not remember %q; final_text %q",
			t4.TurnID, sessA, word, clip(r.end.FinalText))
	}
	t5 := Command{Type: CmdTurn, TurnID: "turn-5", SessionID: sessC, Model: m[0], Instructions: instr(5), Input: recall}
	if r, ok := c.runTurn(p, t5, false); !ok {
		return
	} else if c.completed(t5, r) && strings.Contains(strings.ToLower(r.end.FinalText), word) {
		c.add(RuleSessionIsolated, "%s: new session %s knows the code word %q of session %s", t5.TurnID, sessC, word, sessA)
	}
	c.stop(p)
}

// wantCompleted runs a turn that must complete. It returns false when the
// script cannot go on.
func (c *checker) wantCompleted(p *proc, cmd Command) bool {
	r, ok := c.runTurn(p, cmd, false)
	if ok {
		c.completed(cmd, r)
	}
	return ok
}

func (c *checker) completed(cmd Command, r turnResult) bool {
	if r.end.Outcome != OutcomeCompleted {
		c.add(RuleTurnCompleted, "%s: outcome %q (error %q), want %q", cmd.TurnID, r.end.Outcome, r.end.Error, OutcomeCompleted)
		return false
	}
	return true
}

// ---- process ----------------------------------------------------------------

type proc struct {
	c      *checker
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	pipes  []io.Closer   // stdout, stderr; closed on kill so readers stop
	lines  chan []byte   // closed at stdout EOF
	exited chan struct{} // closed after the process is reaped
}

func (c *checker) start(argv []string) (*proc, bool) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = c.dirs[EnvWorkspace]
	cmd.Env = append(os.Environ(),
		EnvAgentID+"=agent-conformance",
		EnvAgentName+"=conformance",
		EnvWorkspace+"="+c.dirs[EnvWorkspace],
		EnvSessionDir+"="+c.dirs[EnvSessionDir],
		EnvBlobDir+"="+c.dirs[EnvBlobDir],
	)
	cmd.Env = append(cmd.Env, c.opt.Env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		c.add(RuleProcessExit, "stdin pipe: %v", err)
		return nil, false
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		c.add(RuleProcessExit, "stdout pipe: %v", err)
		return nil, false
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		c.add(RuleProcessExit, "stderr pipe: %v", err)
		return nil, false
	}
	if err := cmd.Start(); err != nil {
		c.add(RuleProcessExit, "cannot start %q: %v", argv[0], err)
		return nil, false
	}
	p := &proc{c: c, cmd: cmd, stdin: stdin, pipes: []io.Closer{stdout, stderr}, lines: make(chan []byte), exited: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 64*1024), 16<<20)
		for s.Scan() {
			c.log("! ", s.Bytes())
		}
	}()
	go func() {
		defer wg.Done()
		defer close(p.lines)
		r := bufio.NewReader(stdout)
		for {
			b, err := r.ReadBytes('\n')
			if len(b) > 0 {
				p.lines <- bytes.TrimRight(b, "\r\n")
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		cmd.Wait()
		close(p.exited)
	}()

	// Handshake: the first line is ready.
	ev, raw, st := p.next(c.opt.ReadyTimeout)
	switch st {
	case gotTimeout:
		c.add(RuleReadyFirst, "no ready line within %s", c.opt.ReadyTimeout)
		p.kill()
		return nil, false
	case gotEOF:
		c.add(RuleReadyFirst, "adapter exited before ready (%s)", p.exitText())
		return nil, false
	case gotBad:
		c.add(RuleReadyFirst, "first line is not a valid ready line: %s", clip(string(raw)))
		p.kill()
		return nil, false
	}
	if ev.Type != EvReady {
		c.add(RuleReadyFirst, "first line has type %q, want %q", ev.Type, EvReady)
		p.kill()
		return nil, false
	}
	if ev.Protocol != ProtocolVersion {
		c.add(RuleReadyProtocol, "ready announces protocol %d, want %d", ev.Protocol, ProtocolVersion)
		p.kill()
		return nil, false
	}
	return p, true
}

func (c *checker) log(prefix string, b []byte) {
	if c.opt.Log != nil {
		c.logMu.Lock()
		defer c.logMu.Unlock()
		fmt.Fprintf(c.opt.Log, "%s%s\n", prefix, b)
	}
}

func (p *proc) send(cmd Command) bool {
	b, _ := json.Marshal(cmd)
	p.c.log("> ", b)
	_, err := p.stdin.Write(append(b, '\n'))
	return err == nil
}

// kill stops the adapter. Closing the pipes also unblocks the readers when a
// child of the adapter still holds them open.
func (p *proc) kill() {
	p.cmd.Process.Kill()
	for _, c := range p.pipes {
		c.Close()
	}
	<-p.exited
}

func (p *proc) exitText() string {
	<-p.exited
	if p.cmd.ProcessState == nil {
		return "not started"
	}
	return p.cmd.ProcessState.String()
}

type got int

const (
	gotEvent got = iota
	gotBad       // a line was read but broke a line or event rule (already recorded)
	gotTimeout
	gotEOF
)

// next reads one line and checks it on its own: JSON, known type, allowed
// and required fields, value enums. Cross-line rules are the caller's.
func (p *proc) next(timeout time.Duration) (Event, []byte, got) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case raw, ok := <-p.lines:
		if !ok {
			<-p.exited
			return Event{}, nil, gotEOF
		}
		p.c.log("< ", raw)
		ev, ok := p.c.checkLine(raw)
		if !ok {
			return ev, raw, gotBad
		}
		return ev, raw, gotEvent
	case <-t.C:
		return Event{}, nil, gotTimeout
	}
}

// stop closes stdin and expects the adapter to exit. Lines printed before
// it exits are checked for late output of ended turns.
func (c *checker) stop(p *proc) bool {
	p.stdin.Close()
	deadline := time.Now().Add(c.opt.ExitTimeout)
	for {
		ev, raw, st := p.next(time.Until(deadline))
		switch st {
		case gotEOF:
			if !p.cmd.ProcessState.Success() {
				c.add(RuleProcessExit, "adapter exited with %s after stdin closed, want exit status 0", p.cmd.ProcessState)
			}
			return true
		case gotTimeout:
			c.add(RuleProcessExit, "adapter did not exit within %s after stdin closed", c.opt.ExitTimeout)
			p.kill()
			return true
		case gotEvent:
			c.unexpected(ev, raw, "")
		}
	}
}

// unexpected records a well-formed line that arrived outside the turn it
// belongs to.
func (c *checker) unexpected(ev Event, raw []byte, current string) {
	switch {
	case ev.Type == EvReady:
		c.add(RuleReadyOnce, "second ready line")
	case ev.Type == EvTurnEnd && c.ended[ev.TurnID]:
		c.add(RuleTurnEnd, "second turn_end for %s", ev.TurnID)
	case c.ended[ev.TurnID]:
		c.add(RuleTurnID, "%s line for %s after that turn ended", ev.Type, ev.TurnID)
	case current == "":
		c.add(RuleTurnID, "%s line while no turn is running: %s", ev.Type, clip(string(raw)))
	default:
		c.add(RuleTurnID, "%s line has turn_id %q while %s is running", ev.Type, ev.TurnID, current)
	}
}

// ---- turn -------------------------------------------------------------------

type turnResult struct {
	end Event
}

// runTurn sends a turn (and, with abort, an abort right after it) and reads
// until its turn_end, checking the order rules. ok is false when the script
// cannot go on (no turn_end in time, adapter gone).
func (c *checker) runTurn(p *proc, cmd Command, abort bool) (turnResult, bool) {
	if !p.send(cmd) || (abort && !p.send(Command{Type: CmdAbort, TurnID: cmd.TurnID})) {
		c.add(RuleProcessExit, "%s: adapter stopped reading stdin (%s)", cmd.TurnID, p.exitText())
		return turnResult{}, false
	}
	timeout := c.opt.TurnTimeout
	if abort {
		timeout = c.opt.AbortTimeout
	}
	deadline := time.Now().Add(timeout)
	id := cmd.TurnID
	var (
		contexts  int
		openStep  int // 0 when no step is open
		lastStep  int
		openCalls = map[string]bool{}
		allCalls  = map[string]bool{}
	)
	for {
		ev, raw, st := p.next(time.Until(deadline))
		switch st {
		case gotTimeout:
			c.add(RuleTurnEnd, "%s: no turn_end within %s", id, timeout)
			p.kill()
			return turnResult{}, false
		case gotEOF:
			c.add(RuleProcessExit, "%s: adapter exited during the turn (%s)", id, p.exitText())
			return turnResult{}, false
		case gotBad:
			continue
		}
		if ev.Type == EvReady || ev.TurnID != id {
			c.unexpected(ev, raw, id)
			continue
		}
		switch ev.Type {
		case EvContext:
			if openStep != 0 {
				c.add(RuleStepOrder, "%s: context inside step %d; send it between steps", id, openStep)
			}
			contexts++
			if cmd.Model != "" && ev.Model != cmd.Model {
				c.add(RuleContextModel, "%s: context model %q, the turn asked for %q", id, ev.Model, cmd.Model)
			}
			if ev.SystemPrompt != "" && !strings.Contains(ev.SystemPrompt, cmd.Instructions) {
				c.add(RuleContextInstruction, "%s: system_prompt does not contain this turn's instructions %q", id, cmd.Instructions)
			}
		case EvStepStart:
			if contexts == 0 {
				c.add(RuleContextFirst, "%s: step %d started before any context line", id, ev.Step)
				contexts = -1 // report once per turn
			}
			if openStep != 0 {
				c.add(RuleStepOrder, "%s: step %d started while step %d is open", id, ev.Step, openStep)
			}
			if ev.Step != lastStep+1 {
				c.add(RuleStepOrder, "%s: step %d started after step %d; steps count 1, 2, 3, ...", id, ev.Step, lastStep)
			}
			openStep, lastStep = ev.Step, ev.Step
		case EvDelta:
			if openStep == 0 || ev.Step != openStep {
				c.add(RuleStepOrder, "%s: delta for step %d while open step is %d", id, ev.Step, openStep)
			}
		case EvToolStart:
			if openStep == 0 || ev.Step != openStep {
				c.add(RuleStepOrder, "%s: tool_start %s for step %d while open step is %d", id, ev.CallID, ev.Step, openStep)
			}
			if allCalls[ev.CallID] {
				c.add(RuleToolPair, "%s: call_id %s started twice", id, ev.CallID)
			}
			if ev.ParentCallID != "" && !openCalls[ev.ParentCallID] {
				c.add(RuleToolPair, "%s: tool %s has parent_call_id %s, which is not a running call", id, ev.CallID, ev.ParentCallID)
			}
			c.checkBlobs(id, "args", ev.Args)
			openCalls[ev.CallID], allCalls[ev.CallID] = true, true
		case EvToolEnd:
			if !openCalls[ev.CallID] {
				c.add(RuleToolPair, "%s: tool_end %s without a running tool_start", id, ev.CallID)
			}
			c.checkBlobs(id, "result", ev.Result)
			delete(openCalls, ev.CallID)
		case EvStepEnd:
			if openStep == 0 || ev.Step != openStep {
				c.add(RuleStepOrder, "%s: step_end %d while open step is %d", id, ev.Step, openStep)
			}
			if len(openCalls) > 0 {
				c.add(RuleToolPair, "%s: step %d ended with running tools %v", id, ev.Step, keys(openCalls))
				clear(openCalls) // report each unclosed call once
			}
			openStep = 0
		case EvNote:
		case EvTurnEnd:
			c.ended[id] = true
			if ev.Outcome != OutcomeAborted {
				if openStep != 0 {
					c.add(RuleStepOrder, "%s: turn ended with step %d open", id, openStep)
				}
				if len(openCalls) > 0 {
					c.add(RuleToolPair, "%s: turn ended with running tools %v", id, keys(openCalls))
				}
				if contexts == 0 {
					c.add(RuleContextFirst, "%s: turn ended without a context line", id)
				}
			}
			return turnResult{end: ev}, true
		}
	}
}

// checkBlobs finds every object with a "blob_file" key and checks it names
// a file that exists in FACTORY_BLOB_DIR.
func (c *checker) checkBlobs(turn, field string, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return // already reported by checkLine
	}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			if f, has := x["blob_file"]; has {
				name, _ := f.(string)
				mt, _ := x["media_type"].(string)
				switch {
				case name == "" || !filepath.IsLocal(name) || filepath.Base(name) != name:
					c.add(RuleBlobFile, "%s: %s has blob_file %v; want a plain file name in FACTORY_BLOB_DIR", turn, field, f)
				case mt == "":
					c.add(RuleBlobFile, "%s: %s blob %s has no media_type", turn, field, name)
				default:
					if st, err := os.Stat(filepath.Join(c.dirs[EnvBlobDir], name)); err != nil || !st.Mode().IsRegular() {
						c.add(RuleBlobFile, "%s: %s refers to blob %s, which is not a file in FACTORY_BLOB_DIR", turn, field, name)
					}
				}
				return
			}
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
}

// ---- single-line checks ---------------------------------------------------------

type fieldKind int

const (
	kString fieldKind = iota
	kInt
	kBool
	kObject
	kArray
	kJSON // any JSON value
)

// eventFields lists, per type, every field the type may carry and its JSON
// kind. "type" is implied. schema/event.schema.json must say the same; a test
// keeps them in step.
var eventFields = map[string]map[string]fieldKind{
	EvReady:     {"protocol": kInt},
	EvStepStart: {"turn_id": kString, "step": kInt},
	EvDelta:     {"turn_id": kString, "step": kInt, "channel": kString, "text": kString},
	EvToolStart: {"turn_id": kString, "step": kInt, "call_id": kString, "parent_call_id": kString, "name": kString, "args": kJSON},
	EvToolEnd:   {"turn_id": kString, "call_id": kString, "result": kJSON, "is_error": kBool},
	EvStepEnd:   {"turn_id": kString, "step": kInt, "text": kString, "reasoning": kString, "usage": kObject, "model": kString},
	EvContext:   {"turn_id": kString, "system_prompt": kString, "tools": kArray, "model": kString},
	EvNote:      {"turn_id": kString, "kind": kString, "detail": kString},
	EvTurnEnd:   {"turn_id": kString, "outcome": kString, "final_text": kString, "error": kString, "retry_after_s": kInt},
}

// eventRequired lists the fields each type must carry with a non-empty value.
var eventRequired = map[string][]string{
	EvReady:     {"protocol"},
	EvStepStart: {"turn_id", "step"},
	EvDelta:     {"turn_id", "step", "channel", "text"},
	EvToolStart: {"turn_id", "step", "call_id", "name"},
	EvToolEnd:   {"turn_id", "call_id"},
	EvStepEnd:   {"turn_id", "step"},
	EvContext:   {"turn_id", "model"},
	EvNote:      {"turn_id", "kind"},
	EvTurnEnd:   {"turn_id", "outcome"},
}

var outcomes = map[string]bool{OutcomeCompleted: true, OutcomeAborted: true, OutcomeFailed: true, OutcomeLimited: true, OutcomeAuthRequired: true}

// checkLine records every single-line rule a line breaks. ok is false only
// when the line cannot be read as an event at all; an event with a wrong or
// missing field is still returned so the turn can be followed.
func (c *checker) checkLine(raw []byte) (Event, bool) {
	var fields map[string]json.RawMessage
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		c.add(RuleLineJSON, "not one JSON object per line: %s", clip(string(raw)))
		return Event{}, false
	}
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		c.add(RuleLineJSON, "not a JSON object: %v", err)
		return Event{}, false
	}
	var typ string
	if err := json.Unmarshal(fields["type"], &typ); err != nil || typ == "" {
		c.add(RuleEventType, "line has no string \"type\": %s", clip(string(raw)))
		return Event{}, false
	}
	allowed, known := eventFields[typ]
	if !known {
		c.add(RuleEventType, "unknown type %q", typ)
		return Event{}, false
	}
	for name, v := range fields {
		if name == "type" {
			continue
		}
		kind, has := allowed[name]
		if !has {
			c.add(RuleEventFields, "%s: field %q is not part of a %s line", typ, name, typ)
		} else if !kindOK(kind, v) {
			c.add(RuleEventFields, "%s: field %q has the wrong JSON type: %s", typ, name, clip(string(v)))
			return Event{}, false
		}
	}
	var ev Event
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		c.add(RuleEventFields, "%s: %v", typ, err)
		return Event{}, false
	}
	for _, name := range eventRequired[typ] {
		if v, has := fields[name]; !has || isEmpty(v) {
			c.add(RuleEventFields, "%s: required field %q is missing or empty", typ, name)
		}
	}
	if ev.Step < 0 {
		c.add(RuleEventFields, "%s: step %d is negative", typ, ev.Step)
	}
	switch typ {
	case EvDelta:
		if ev.Channel != ChannelText && ev.Channel != ChannelReasoning {
			c.add(RuleEventFields, "delta: channel %q, want %q or %q", ev.Channel, ChannelText, ChannelReasoning)
		}
	case EvNote:
		if ev.Kind != NoteCompaction && ev.Kind != NoteRetry {
			c.add(RuleEventFields, "note: kind %q, want %q or %q", ev.Kind, NoteCompaction, NoteRetry)
		}
	case EvStepEnd:
		if u := ev.Usage; u != nil && (u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite < 0 || u.CostUSD < 0) {
			c.add(RuleEventFields, "step_end: negative usage %+v", *u)
		}
	case EvTurnEnd:
		switch {
		case !outcomes[ev.Outcome]:
			c.add(RuleTurnOutcome, "%s: unknown outcome %q", ev.TurnID, ev.Outcome)
		case ev.Outcome == OutcomeFailed && ev.Error == "":
			c.add(RuleTurnOutcome, "%s: outcome failed without an error", ev.TurnID)
		case ev.RetryAfterS < 0 || (ev.RetryAfterS != 0 && ev.Outcome != OutcomeLimited):
			c.add(RuleTurnOutcome, "%s: retry_after_s %d is only for outcome limited and not negative", ev.TurnID, ev.RetryAfterS)
		}
	}
	return ev, true
}

func kindOK(k fieldKind, v json.RawMessage) bool {
	v = bytes.TrimSpace(v)
	if len(v) == 0 {
		return false
	}
	switch k {
	case kString:
		return v[0] == '"'
	case kBool:
		return string(v) == "true" || string(v) == "false"
	case kObject:
		return v[0] == '{'
	case kArray:
		return v[0] == '['
	case kInt:
		var n int64
		return json.Unmarshal(v, &n) == nil
	}
	return true
}

func isEmpty(v json.RawMessage) bool {
	switch string(bytes.TrimSpace(v)) {
	case `""`, "0", "null", "false", "":
		return true
	}
	return false
}

// ---- helpers ----------------------------------------------------------------

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(errors.Join(errors.New("crypto/rand"), err))
	}
	return hex.EncodeToString(b)
}

var words = []string{"marmot", "quartz", "lantern", "falcon", "juniper", "cobalt", "walrus", "saffron"}

func codeWord() string {
	i, _ := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
	n, _ := rand.Int(rand.Reader, big.NewInt(9000))
	return fmt.Sprintf("%s%d", words[i.Int64()], 1000+n.Int64())
}
