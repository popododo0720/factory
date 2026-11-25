// Command fakeadapter is the reference adapter: no model, no harness, but it
// follows every rule of the adapter protocol and passes
// `factory adapter-test -- fakeadapter`.
//
// It "answers" by listing every input its session has seen, which is enough
// to show that a session continues across restarts and that sessions do not
// share state.
//
// The -break flag makes it break one rule on purpose. The conformance tests
// use it to prove that each rule is really checked; a real adapter has no
// such flag.
package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
)

var breakMode = flag.String("break", "", "break one protocol rule on purpose (tests only)")

func main() {
	flag.Parse()
	a := &fake{
		out:      bufio.NewWriter(os.Stdout),
		sessions: os.Getenv(adapter.EnvSessionDir),
		blobs:    os.Getenv(adapter.EnvBlobDir),
		memory:   map[string][]string{},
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
			if id == running {
				running, cancel = "", nil
			}
		case c, ok := <-cmds:
			if !ok {
				if *breakMode == "no-exit" {
					time.Sleep(time.Hour)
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
		a.emit(ev)
		if *breakMode == "double-turn-end" {
			a.emit(ev)
		}
	}
	// wait pauses like a model would and reports whether the turn was aborted.
	wait := func() bool {
		select {
		case <-cancel:
			end(adapter.Event{Outcome: adapter.OutcomeAborted})
			return true
		case <-time.After(20 * time.Millisecond):
			return false
		}
	}

	history, err := a.remember(c.SessionID, c.Input)
	if err != nil {
		end(adapter.Event{Outcome: adapter.OutcomeFailed, Error: err.Error()})
		return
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

	// Step 1: call a tool whose result carries a blob.
	if *breakMode == "unknown-field" {
		a.emitRaw([]byte(fmt.Sprintf(`{"type":"step_start","turn_id":%q,"step":1,"ts":"2026-11-25T00:00:00Z"}`, id)))
	} else {
		a.emit(adapter.Event{Type: adapter.EvStepStart, TurnID: id, Step: 1})
	}
	a.emit(adapter.Event{Type: adapter.EvDelta, TurnID: id, Step: 1, Channel: adapter.ChannelReasoning, Text: "Echo the input first."})
	if wait() {
		return
	}
	blob := "echo-" + id + ".txt"
	if *breakMode != "blob-missing" {
		if err := os.WriteFile(filepath.Join(a.blobs, blob), []byte(c.Input), 0o600); err != nil {
			end(adapter.Event{Outcome: adapter.OutcomeFailed, Error: err.Error()})
			return
		}
	}
	args, _ := json.Marshal(map[string]string{"text": c.Input})
	result, _ := json.Marshal(map[string]any{"saved": adapter.BlobFile{BlobFile: blob, MediaType: "text/plain"}})
	a.emit(adapter.Event{Type: adapter.EvToolStart, TurnID: id, Step: 1, CallID: id + "-call-1", Name: "echo", Args: args})
	endID := id + "-call-1"
	if *breakMode == "tool-unmatched" {
		endID = id + "-call-9"
	}
	a.emit(adapter.Event{Type: adapter.EvToolEnd, TurnID: id, CallID: endID, Result: result})
	a.emit(adapter.Event{Type: adapter.EvStepEnd, TurnID: id, Step: 1, Model: model, Reasoning: "Echo the input first.",
		Usage: &adapter.Usage{Input: 10, Output: 5}})
	if wait() {
		return
	}

	// Step 2: answer.
	answer := "Seen in this session: " + strings.Join(history, " | ")
	a.emit(adapter.Event{Type: adapter.EvStepStart, TurnID: id, Step: 2})
	a.emit(adapter.Event{Type: adapter.EvDelta, TurnID: id, Step: 2, Channel: adapter.ChannelText, Text: answer})
	a.emit(adapter.Event{Type: adapter.EvStepEnd, TurnID: id, Step: 2, Model: model, Text: answer,
		Usage: &adapter.Usage{Input: 20, Output: 8}})
	end(adapter.Event{Outcome: adapter.OutcomeCompleted, FinalText: answer})
}

// remember adds input to the session's history and returns the history.
// History lives in FACTORY_SESSION_DIR, one file per session, so it survives
// a restart of the process.
func (a *fake) remember(session, input string) ([]string, error) {
	switch *breakMode {
	case "forget-session": // in memory only: lost on restart
		a.memory[session] = append(a.memory[session], input)
		return a.memory[session], nil
	case "leak-session": // one history for all sessions
		session = "all"
	}
	path := filepath.Join(a.sessions, hex.EncodeToString([]byte(session))+".json")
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
