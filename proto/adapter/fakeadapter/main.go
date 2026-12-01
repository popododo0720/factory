// Command fakeadapter is the reference adapter: no model, no harness, but it
// follows every rule of the adapter protocol and passes
// `factory adapter-test -- fakeadapter`.
//
// It "answers" by listing every input its session has seen, which is enough
// to show that a session continues across turns and restarts and that
// sessions do not share state.
//
// The -break flag makes it break one rule on purpose, or behave in a legal
// but awkward way. The conformance tests use it to prove that each rule is
// really checked; a real adapter has no such flag.
package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
)

var (
	breakMode  = flag.String("break", "", "break one protocol rule on purpose (tests only)")
	sleepChild = flag.Bool("sleep-child", false, "internal: be a long-running child process")
	exitAfter  = flag.String("exit-after", "", "exit 0 right after this turn ends, with stdin still open (tests only)")
	stepWait   = flag.Duration("step-wait", 50*time.Millisecond, "how long each of the turn's two pauses lasts, like a slow model (legal; end-to-end tests stop things mid-turn with it)")
	hold       = flag.String("hold", "", "the pause after step 1 lasts until this file exists (tests only: a test sees the turn half done without a clock)")
)

func main() {
	flag.Parse()
	if *sleepChild {
		if f := os.Getenv("FAKE_CHILD_PIDFILE"); f != "" {
			os.WriteFile(f, []byte(fmt.Sprint(os.Getpid())), 0o600)
		}
		time.Sleep(time.Hour)
		return
	}
	a := &fake{
		out:      bufio.NewWriter(os.Stdout),
		sessions: os.Getenv(adapter.EnvSessionDir),
		blobs:    os.Getenv(adapter.EnvBlobDir),
		memory:   map[string][]string{},
	}
	switch *breakMode {
	case "long-stderr": // legal: stderr is free-form
		fmt.Fprintln(os.Stderr, strings.Repeat("x", 1<<20))
	case "grandchild": // legal: a harness child that inherits stdout
		child := exec.Command(os.Args[0], "-sleep-child")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "fakeadapter:", err)
			os.Exit(1)
		}
	}
	switch *breakMode {
	case "no-ready":
	case "bad-protocol":
		a.emit(adapter.Event{Type: adapter.EvReady, Protocol: adapter.ProtocolVersion + 1})
	default:
		a.emit(adapter.Event{Type: adapter.EvReady, Protocol: adapter.ProtocolVersion})
	}

	var (
		running string        // turn id of the running turn, "" when idle
		cancel  chan struct{} // closed to abort the running turn
		done    = make(chan string)
	)
	if *breakMode == "no-read" {
		time.Sleep(time.Hour)
	}
	cmds := make(chan adapter.Command)
	go func() {
		defer close(cmds)
		s := bufio.NewScanner(os.Stdin)
		s.Buffer(make([]byte, 64*1024), 16<<20)
		for s.Scan() {
			var c adapter.Command
			if err := json.Unmarshal(s.Bytes(), &c); err != nil {
				fmt.Fprintln(os.Stderr, "fakeadapter: bad command:", err)
				continue
			}
			cmds <- c
		}
	}()
	for {
		select {
		case id := <-done:
			if id == *exitAfter {
				os.Exit(0)
			}
			if id == running {
				running, cancel = "", nil
			}
		case c, ok := <-cmds:
			if !ok {
				switch *breakMode {
				case "no-exit":
					time.Sleep(time.Hour)
				case "no-newline":
					a.mu.Lock()
					a.out.WriteString(`{"type":"note","turn_id":"late","kind":"retry"}`)
					a.out.Flush()
					a.mu.Unlock()
				}
				return
			}
			switch c.Type {
			case adapter.CmdTurn:
				running, cancel = c.TurnID, make(chan struct{})
				go func(c adapter.Command, cancel chan struct{}) {
					a.turn(c, cancel)
					done <- c.TurnID
				}(c, cancel)
			case adapter.CmdAbort:
				// An abort for a turn that is not running is ignored.
				if c.TurnID == running && cancel != nil && *breakMode != "ignore-abort" {
					close(cancel)
					cancel = nil
				}
			}
		}
	}
}

type fake struct {
	mu       sync.Mutex
	out      *bufio.Writer
	sessions string // FACTORY_SESSION_DIR
	blobs    string // FACTORY_BLOB_DIR
	memory   map[string][]string
	model    string // first model seen, for -break=stale-model
}

func (a *fake) emit(ev adapter.Event) {
	b, _ := json.Marshal(ev)
	a.emitRaw(b)
}

func (a *fake) emitRaw(b []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.out.Write(b)
	a.out.WriteByte('\n')
	a.out.Flush()
}

func (a *fake) turn(c adapter.Command, cancel chan struct{}) {
	id := c.TurnID
	end := func(ev adapter.Event) {
		ev.Type, ev.TurnID = adapter.EvTurnEnd, id
		if *breakMode == "retry-on-completed" && ev.Outcome == adapter.OutcomeCompleted {
			b, _ := json.Marshal(ev)
			a.emitRaw(append(b[:len(b)-1], []byte(`,"retry_after_s":0}`)...))
			return
		}
		a.emit(ev)
		if *breakMode == "double-turn-end" {
			a.emit(ev)
		}
	}
	// wait pauses like a model would and reports whether the turn was aborted.
	// A held pause lasts until the -hold file exists, the others -step-wait.
	stop := make(chan struct{}) // the turn has returned: nothing of it looks for the file
	defer close(stop)
	wait := func(held bool) bool {
		ignoreAbort := *breakMode == "abort-only-before-step"
		var over <-chan struct{}
		switch {
		case held:
			over = released(*hold, stop)
		case ignoreAbort:
			time.Sleep(50 * time.Millisecond)
			return false
		default:
			paused := make(chan struct{})
			time.AfterFunc(*stepWait, func() { close(paused) })
			over = paused
		}
		if ignoreAbort {
			<-over
			return false
		}
		select {
		case <-cancel:
			end(adapter.Event{Outcome: adapter.OutcomeAborted})
			return true
		case <-over:
			return false
		}
	}
	if *breakMode == "close-stdout" {
		os.Stdout.Close()
		time.Sleep(time.Hour)
	}
	if *breakMode == "long-stderr" {
		fmt.Fprintln(os.Stderr, strings.Repeat("y", 1<<20))
	}

	history, err := a.remember(c.SessionID, c.Input)
	if err != nil {
		end(adapter.Event{Outcome: adapter.OutcomeFailed, Error: err.Error()})
		return
	}
	if *breakMode == "fresh-each-turn" {
		history = []string{c.Input}
	}
	if *breakMode == "bad-json" {
		a.emitRaw([]byte("thinking..."))
	}

	model := c.Model
	if *breakMode == "stale-model" {
		if a.model == "" {
			a.model = c.Model
		}
		model = a.model
	}
	if *breakMode != "no-context" {
		a.emit(adapter.Event{Type: adapter.EvContext, TurnID: id, Model: model,
			SystemPrompt: "You are the reference fake adapter.\n\n" + c.Instructions,
			Tools:        json.RawMessage(`[{"name":"echo","description":"repeat the input"}]`)})
	}
	answer := "Seen in this session: " + strings.Join(history, " | ")
	if *breakMode == "no-steps" {
		end(adapter.Event{Outcome: adapter.OutcomeCompleted, FinalText: answer})
		return
	}
	if *breakMode == "abort-only-before-step" {
		select {
		case <-cancel:
			end(adapter.Event{Outcome: adapter.OutcomeAborted})
			return
		default:
		}
	}

	// Step 1: call a tool whose result carries a blob.
	if *breakMode == "unknown-field" {
		a.emitRaw([]byte(fmt.Sprintf(`{"type":"step_start","turn_id":%q,"step":1,"ts":"2026-11-25T00:00:00Z"}`, id)))
	} else {
		a.emit(adapter.Event{Type: adapter.EvStepStart, TurnID: id, Step: 1})
	}
	a.emit(adapter.Event{Type: adapter.EvDelta, TurnID: id, Step: 1, Channel: adapter.ChannelReasoning, Text: "Echo the input first."})
	if wait(false) {
		return
	}
	blob := "echo-" + id + ".txt"
	blobPath := filepath.Join(a.blobs, blob)
	switch *breakMode {
	case "blob-missing":
	case "blob-too-big": // one byte over, sparse
		os.WriteFile(blobPath, nil, 0o600)
		os.Truncate(blobPath, adapter.MaxBlobBytes+1)
	case "blob-symlink":
		outside := filepath.Join(filepath.Dir(a.blobs), "outside-"+id+".txt")
		os.WriteFile(outside, []byte(c.Input), 0o600)
		os.Symlink(outside, blobPath)
	default:
		if err := os.WriteFile(blobPath, []byte(c.Input), 0o600); err != nil {
			end(adapter.Event{Outcome: adapter.OutcomeFailed, Error: err.Error()})
			return
		}
	}
	args, _ := json.Marshal(map[string]string{"text": c.Input})
	result, _ := json.Marshal(map[string]any{"saved": adapter.BlobFile{BlobFile: blob, MediaType: "text/plain"}})
	switch *breakMode {
	case "blob-big-number": // a missing blob next to a number no float64 holds
		os.Remove(blobPath)
		result = []byte(`{"n":1e400,"saved":{"blob_file":"` + blob + `","media_type":"text/plain"}}`)
	case "blob-like-data": // legal: ordinary data that merely has a blob_file key
		result = []byte(`{"saved":{"blob_file":"` + blob + `","media_type":"text/plain"},"meta":{"blob_file":"not/a/ref","size":3}}`)
	}
	a.emit(adapter.Event{Type: adapter.EvToolStart, TurnID: id, Step: 1, CallID: id + "-call-1", Name: "echo", Args: args})
	endID := id + "-call-1"
	if *breakMode == "tool-unmatched" {
		endID = id + "-call-9"
	}
	a.emit(adapter.Event{Type: adapter.EvToolEnd, TurnID: id, CallID: endID, Result: result})
	stepEnd := adapter.Event{Type: adapter.EvStepEnd, TurnID: id, Step: 1, Model: model, Reasoning: "Echo the input first.",
		Usage: &adapter.Usage{Input: 10, Output: 5}}
	if *breakMode == "step-model" {
		stepEnd.Model = model + "-other"
	}
	if *breakMode == "usage-empty" {
		b, _ := json.Marshal(stepEnd)
		a.emitRaw([]byte(strings.Replace(string(b), `"usage":{"input":10,"output":5}`, `"usage":{}`, 1)))
	} else {
		a.emit(stepEnd)
	}
	if wait(*hold != "") {
		return
	}

	// Step 2: answer.
	a.emit(adapter.Event{Type: adapter.EvStepStart, TurnID: id, Step: 2})
	a.emit(adapter.Event{Type: adapter.EvDelta, TurnID: id, Step: 2, Channel: adapter.ChannelText, Text: answer})
	a.emit(adapter.Event{Type: adapter.EvStepEnd, TurnID: id, Step: 2, Model: model, Text: answer,
		Usage: &adapter.Usage{Input: 20, Output: 8}})
	end(adapter.Event{Outcome: adapter.OutcomeCompleted, FinalText: answer})
}

// released is closed once file exists; it stops looking when stop closes.
func released(file string, stop <-chan struct{}) <-chan struct{} {
	over := make(chan struct{})
	go func() {
		for {
			if _, err := os.Stat(file); err == nil {
				close(over)
				return
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return over
}

// remember adds input to the session's history and returns the history.
// History lives in FACTORY_SESSION_DIR, one file per session, so it survives
// a restart of the process.
func (a *fake) remember(session, input string) ([]string, error) {
	dir := a.sessions
	switch *breakMode {
	case "forget-session": // in memory only: lost on restart
		a.memory[session] = append(a.memory[session], input)
		return a.memory[session], nil
	case "leak-session": // one history for all sessions
		session = "all"
	case "session-elsewhere": // in the workspace, not FACTORY_SESSION_DIR
		dir = "."
	}
	// A valid session_id has no path separator and fits a file name (SPEC.md
	// section 3). The ids adapter-test sends are lowercase and not reserved
	// names, so this test adapter uses them as they are; a real one hashes.
	name := session
	if *breakMode == "hex-session-file" { // hex doubles a 128-byte id past the 255-byte name limit
		name = hex.EncodeToString([]byte(session))
	}
	path := filepath.Join(dir, name+".json")
	var history []string
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &history); err != nil {
			return nil, fmt.Errorf("session %s: %w", session, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	history = append(history, input)
	b, _ := json.Marshal(history)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return nil, err
	}
	return history, nil
}
