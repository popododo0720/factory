package adapter

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	RuleOptions            = "options" // the run itself was set up wrong; not an adapter rule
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
	// Env is added to the adapter's environment: secrets the harness needs
	// and FACTORY_CREDENTIAL_FILE. Other FACTORY_* names are refused; the
	// parent's FACTORY_* variables are never passed on.
	Env []string
	// Models are two model identifiers the harness accepts, in the form the
	// server sends them. The run switches between them.
	// Default: "conformance-model-a", "conformance-model-b".
	Models [2]string
	// Timeouts. Defaults: ready 30s, turn 5m, abort 30s, exit 10s.
	ReadyTimeout time.Duration
	TurnTimeout  time.Duration
	AbortTimeout time.Duration
	ExitTimeout  time.Duration
	// Log, when set, receives the transcript: "> " lines sent, "< " lines
	// received, "! " the adapter's stderr. The run waits for each Write:
	// one that blocks holds the run, and Conformance does not return
	// before it does, Stop or not (review #162 r1).
	Log io.Writer
	// Hold is the command line that runs Hold in a process of its own: the
	// caller's own executable and the argument that makes its main call
	// Hold with the arguments after it. The adapter's command line is
	// appended. Required on unix: an adapter is started only under a
	// holder.
	Hold []string
	// Stop, when closed, ends the run: the adapter's process group is
	// killed at once, and no other adapter starts (one whose start was
	// already under way is killed as soon as it has started). A group
	// whose leader has exited was killed then, Stop or not. The group is
	// killed whatever the run is waiting for; Conformance then returns
	// soon (once a Write to Log that blocks has returned), with violations
	// that say nothing about the adapter.
	Stop <-chan struct{}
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

// Conformance runs the scripted conversation of SPEC.md section 7 against
// an adapter command and reports every rule it breaks. No violations means
// the adapter passes. A relative command path is taken from the caller's
// working directory.
func Conformance(adapterCmd []string, opt Options) []Violation {
	opt.defaults()
	c := &checker{opt: opt, ended: map[string]bool{}}
	if len(adapterCmd) == 0 {
		c.add(RuleOptions, "no adapter command given")
		return c.vs
	}
	bin, err := resolveCommand(adapterCmd[0])
	if err != nil {
		c.add(RuleOptions, "adapter command %q: %v", adapterCmd[0], err)
		return c.vs
	}
	c.bin = bin
	root, err := os.MkdirTemp("", "factory-adapter-test-")
	if err != nil {
		c.add(RuleOptions, "cannot create temp dir: %v", err)
		return c.vs
	}
	defer os.RemoveAll(root)
	c.root = root
	c.dirs = map[string]string{
		EnvAgentID:    "agent-conformance",
		EnvAgentName:  "conformance",
		EnvSessionDir: filepath.Join(root, "session"),
	}
	if err := os.Mkdir(c.dirs[EnvSessionDir], 0o700); err != nil {
		c.add(RuleOptions, "cannot create %s: %v", c.dirs[EnvSessionDir], err)
		return c.vs
	}
	if err := c.freshDirs(1); err != nil {
		c.add(RuleOptions, "%v", err)
		return c.vs
	}
	c.script(adapterCmd)
	return c.vs
}

// freshDirs gives the next adapter process a new, empty workspace and blob
// directory. Only FACTORY_SESSION_DIR carries over between processes.
func (c *checker) freshDirs(n int) error {
	for _, k := range []string{EnvWorkspace, EnvBlobDir} {
		dir := filepath.Join(c.root, fmt.Sprintf("%s-%d", strings.ToLower(strings.TrimPrefix(k, "FACTORY_")), n))
		if err := os.Mkdir(dir, 0o700); err != nil {
			return fmt.Errorf("cannot create %s: %v", dir, err)
		}
		c.dirs[k] = dir
	}
	env, err := adapterEnv(os.Environ(), c.dirs, c.opt.Env, runtime.GOOS == "windows")
	c.env = env
	return err
}

// abortTries is how many turns the abort check runs before it fails.
const abortTries = 3

type checker struct {
	opt   Options
	root  string            // temporary directory of this run
	bin   string            // absolute adapter path
	dirs  map[string]string // FACTORY_* values the checker owns
	env   []string
	vs    []Violation
	ended map[string]bool // turn ids that already ended, to recognise late lines
	logMu sync.Mutex      // stderr is logged from its own goroutine
}

func (c *checker) add(rule, format string, a ...any) {
	c.vs = append(c.vs, Violation{Rule: rule, Detail: fmt.Sprintf(format, a...)})
}

func (c *checker) log(prefix string, b []byte) {
	if c.opt.Log != nil {
		c.logMu.Lock()
		defer c.logMu.Unlock()
		fmt.Fprintf(c.opt.Log, "%s%s\n", prefix, b)
	}
}

func (c *checker) script(argv []string) {
	word := codeWord()
	// Session A, turn 2 and the abort turns 3 (also in their abort command)
	// use ids of the longest allowed length (SPEC.md section 3).
	sessA, sessB, sessC := maxID("sess-"+randHex(4)+"-"), "sess-"+randHex(4), "sess-"+randHex(4)
	instr := func(n int) string { return fmt.Sprintf("conformance-instructions-%s-%d", randHex(4), n) }
	m := c.opt.Models
	recall := "What was the code word I asked you to remember? Reply with the word only."

	// First process.
	p, ok := c.start(argv)
	if !ok {
		return
	}
	defer p.cleanup() // this process's: p is the second one later (review #136 r1)
	t1 := Command{Type: CmdTurn, TurnID: "turn-1", SessionID: sessA, Model: m[0], Instructions: instr(1),
		Input: fmt.Sprintf("Remember this code word: %s. Reply with OK.", word)}
	if _, ok := c.wantCompleted(p, t1); !ok {
		return
	}
	// An abort for a turn that already ended must be ignored.
	if err := p.send(Command{Type: CmdAbort, TurnID: t1.TurnID}, time.Now().Add(c.opt.TurnTimeout)); err != nil {
		c.sendFailed(p, t1.TurnID, "abort", c.opt.TurnTimeout, RuleTurnEnd, err)
		return
	}
	// Same session, same process, other model and instructions.
	t2 := Command{Type: CmdTurn, TurnID: maxID("turn-2-"), SessionID: sessA, Model: m[1], Instructions: instr(2), Input: recall}
	if r, ok := c.wantCompleted(p, t2); !ok {
		return
	} else if r.completed && !mentions(r.end.FinalText, word) {
		c.add(RuleSessionResume, "%s: session %s did not remember %q in the next turn; final_text %q",
			t2.TurnID, sessA, word, clip(r.end.FinalText))
	}
	// Abort while the first step runs. A turn may legally finish before the
	// abort reaches the adapter, so only a turn that never ends aborted in
	// abortTries attempts fails.
	var tried []string
	for i := range abortTries {
		t3 := Command{Type: CmdTurn, TurnID: maxID(fmt.Sprintf("turn-3.%d-", i+1)), SessionID: maxID(fmt.Sprintf("%s-%d-", sessB, i+1)),
			Model: m[0], Instructions: instr(3), Input: "Write a 3000-word essay on the history of bridges."}
		r, ok := c.runTurn(p, t3, true)
		if !ok {
			return
		}
		if r.aborted && r.end.Outcome == OutcomeAborted {
			tried = nil
			break
		}
		if !r.aborted {
			tried = append(tried, fmt.Sprintf("%s ended %q before its first step_start", t3.TurnID, r.end.Outcome))
		} else {
			tried = append(tried, fmt.Sprintf("%s ended %q after an abort sent during step 1", t3.TurnID, r.end.Outcome))
		}
	}
	if tried != nil {
		c.add(RuleAbort, "no turn ended %q in %d tries: %s", OutcomeAborted, abortTries, strings.Join(tried, "; "))
	}
	c.stop(p)

	// Second process with the same FACTORY_SESSION_DIR only: the session
	// must continue.
	if err := c.freshDirs(2); err != nil {
		c.add(RuleOptions, "%v", err)
		return
	}
	p, ok = c.start(argv)
	if !ok {
		return
	}
	defer p.cleanup()
	t4 := Command{Type: CmdTurn, TurnID: "turn-4", SessionID: sessA, Model: m[0], Instructions: instr(4), Input: recall}
	if r, ok := c.wantCompleted(p, t4); !ok {
		return
	} else if r.completed && !mentions(r.end.FinalText, word) {
		c.add(RuleSessionResume, "%s: after a restart, session %s did not remember %q; final_text %q",
			t4.TurnID, sessA, word, clip(r.end.FinalText))
	}
	t5 := Command{Type: CmdTurn, TurnID: "turn-5", SessionID: sessC, Model: m[0], Instructions: instr(5), Input: recall}
	if r, ok := c.wantCompleted(p, t5); !ok {
		return
	} else if r.completed && mentions(r.end.FinalText, word) {
		c.add(RuleSessionIsolated, "%s: new session %s knows the code word %q of session %s", t5.TurnID, sessC, word, sessA)
	}
	c.stop(p)
}

// maxID pads prefix to an id of MaxIDLen bytes.
func maxID(prefix string) string { return prefix + strings.Repeat("x", MaxIDLen-len(prefix)) }

// wantCompleted runs a turn that must complete with at least one step.
// ok is false when the script cannot go on.
func (c *checker) wantCompleted(p *proc, cmd Command) (turnResult, bool) {
	r, ok := c.runTurn(p, cmd, false)
	if !ok {
		return r, false
	}
	switch {
	case r.end.Outcome != OutcomeCompleted:
		c.add(RuleTurnCompleted, "%s: outcome %q (error %q), want %q", cmd.TurnID, r.end.Outcome, r.end.Error, OutcomeCompleted)
	case r.steps == 0:
		c.add(RuleTurnCompleted, "%s: completed without a single step", cmd.TurnID)
	default:
		r.completed = true
	}
	return r, true
}

// mentions reports whether text contains word, ignoring case and anything
// that is not a letter or digit.
func mentions(text, word string) bool {
	norm := func(s string) string {
		return strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
				return r
			case r >= 'A' && r <= 'Z':
				return r + 'a' - 'A'
			}
			return -1
		}, s)
	}
	return strings.Contains(norm(text), norm(word))
}

// unexpected records a well-formed line that arrived outside its turn.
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
	end       Event
	steps     int64
	aborted   bool // abort was sent
	completed bool // set by wantCompleted
}

// runTurn sends a turn and reads until its turn_end, checking the order
// rules. With abort, it sends an abort as soon as the first step starts.
// ok is false when the script cannot go on.
func (c *checker) runTurn(p *proc, cmd Command, abort bool) (turnResult, bool) {
	var r turnResult
	id := cmd.TurnID
	timeout := c.opt.TurnTimeout
	deadline := time.Now().Add(timeout)
	if err := p.send(cmd, deadline); err != nil {
		c.sendFailed(p, id, "turn command", timeout, RuleTurnEnd, err)
		return r, false
	}
	var (
		contexts  int
		model     string // model of the latest context
		openStep  int64  // 0 when no step is open
		openCalls = map[string]bool{}
		allCalls  = map[string]bool{}
	)
	for {
		ev, raw, st := p.next(time.Until(deadline))
		switch st {
		case gotTimeout:
			c.add(RuleTurnEnd, "%s: no turn_end within %s", id, timeout)
			return r, false
		case gotStop:
			if !p.broken {
				c.add(RuleProcessExit, "%s: adapter stopped during the turn: stdout closed or process ended (%s)", id, p.exitText())
			}
			return r, false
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
			if contexts == 0 && ev.Model != cmd.Model {
				c.add(RuleContextModel, "%s: first context has model %q, the turn asked for %q", id, ev.Model, cmd.Model)
			}
			if ev.SystemPrompt != "" && !strings.Contains(ev.SystemPrompt, cmd.Instructions) {
				c.add(RuleContextInstruction, "%s: system_prompt does not contain this turn's instructions %q", id, cmd.Instructions)
			}
			contexts++
			model = ev.Model
		case EvStepStart:
			if contexts == 0 {
				c.add(RuleContextFirst, "%s: step %d started before any context line", id, ev.Step)
				contexts = -1 // report once per turn
			}
			if openStep != 0 {
				c.add(RuleStepOrder, "%s: step %d started while step %d is open", id, ev.Step, openStep)
			}
			if ev.Step != r.steps+1 {
				c.add(RuleStepOrder, "%s: step %d started after step %d; steps count 1, 2, 3, ...", id, ev.Step, r.steps)
			}
			openStep, r.steps = ev.Step, ev.Step
			if abort && !r.aborted {
				timeout = c.opt.AbortTimeout
				deadline = time.Now().Add(timeout)
				if err := p.send(Command{Type: CmdAbort, TurnID: id}, deadline); err != nil {
					c.sendFailed(p, id, "abort", timeout, RuleAbort, err)
					return r, false
				}
				r.aborted = true
			}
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
			if ev.Model != "" && contexts > 0 && ev.Model != model {
				c.add(RuleContextModel, "%s: step %d was produced by %q but the latest context says %q; send a context when the model changes",
					id, ev.Step, ev.Model, model)
			}
			openStep = 0
		case EvNote:
		case EvTurnEnd:
			c.ended[id] = true
			r.end = ev
			if ev.Outcome != OutcomeAborted {
				if openStep != 0 {
					c.add(RuleStepOrder, "%s: turn ended with step %d open", id, openStep)
				}
				if len(openCalls) > 0 {
					c.add(RuleToolPair, "%s: turn ended with running tools %v", id, keys(openCalls))
				}
			}
			return r, true
		}
	}
}

// checkBlobs finds every blob reference (an object of exactly the keys
// blob_file and media_type) and checks that it names a regular file of at
// most MaxBlobBytes directly in FACTORY_BLOB_DIR. Numbers are kept as written, so any valid JSON can be
// walked.
func (c *checker) checkBlobs(turn, field string, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		c.add(RuleBlobFile, "%s: cannot read %s to look for blob references: %v", turn, field, err)
		return
	}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			_, hasFile := x["blob_file"]
			_, hasType := x["media_type"]
			if !hasFile || !hasType || len(x) != 2 {
				for _, e := range x {
					walk(e)
				}
				return
			}
			name, _ := x["blob_file"].(string)
			mt, _ := x["media_type"].(string)
			switch {
			case name == "" || !filepath.IsLocal(name) || filepath.Base(name) != name:
				c.add(RuleBlobFile, "%s: %s has blob_file %v; want a plain file name in FACTORY_BLOB_DIR", turn, field, x["blob_file"])
			case mt == "":
				c.add(RuleBlobFile, "%s: %s blob %s has no media_type string", turn, field, name)
			default:
				switch st, err := os.Lstat(filepath.Join(c.dirs[EnvBlobDir], name)); {
				case err != nil || !st.Mode().IsRegular():
					c.add(RuleBlobFile, "%s: %s refers to blob %s, which is not a regular file in FACTORY_BLOB_DIR", turn, field, name)
				case st.Size() > MaxBlobBytes:
					c.add(RuleBlobFile, "%s: %s refers to blob %s of %d bytes, more than MaxBlobBytes (%d)", turn, field, name, st.Size(), MaxBlobBytes)
				}
			}
		}
	}
	walk(v)
}

// ---- helpers ----------------------------------------------------------------

func keys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var words = []string{"marmot", "quartz", "lantern", "falcon", "juniper", "cobalt", "walrus", "saffron"}

func codeWord() string {
	i, _ := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
	n, _ := rand.Int(rand.Reader, big.NewInt(9000))
	return fmt.Sprintf("%s%d", words[i.Int64()], 1000+n.Int64())
}
