//go:build unix

package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

const adapterArg = "runner-test-adapter"

// The test binary is also the adapter: `<test binary> runner-test-adapter
// <mode> <command log>` runs testAdapter instead of the tests.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == adapterArg {
		testAdapter(os.Args[2], os.Args[3])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// testAdapter follows the protocol, and breaks it when the turn's input says
// so:
//
//	wait          start a step, then wait for abort (and end aborted) or stdin EOF
//	finish-on-abort  one whole step (context first, the step closed), then
//	              its turn_end, completed, only when the abort comes: a
//	              protocol-valid adapter whose work was done before the abort
//	ignore-abort  start a step, then never end
//	exit          start a step, then exit 3
//	wrong-id      print a step_start with another turn's id
//	twice         print a step_start with "step" twice
//	blob          write b-<turn>.txt (the turn id as bytes) in FACTORY_BLOB_DIR and
//	              refer to it in a tool_start and its tool_end, then complete
//	blob-symlink  the same with b-<turn>.txt a symlink
//	blob-half     write b-<turn>.txt and print a tool_start that refers to it
//	              and then to a file that is not there
//	blob-odd      write b-<turn>.txt and c-<turn>.txt and refer to them where a
//	              guess from the line would miss them, then complete
//	anything else one step that answers the input, completed; with input
//	              "pause ..." it prints the delta, and then the step_end,
//	              only when the test's gate lets it (pod.gate)
//
// Every command it reads is appended to the command log, and its pid to
// <command log>.pid. Modes:
//
//	no-ready      print nothing at all
//	close-stdout  close stdout, then sleep
//	linger        as ok, but at stdin EOF close stdout and sleep
func testAdapter(mode, cmdLog string) {
	pidf, _ := os.OpenFile(cmdLog+".pid", os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	fmt.Fprintln(pidf, os.Getpid())
	pidf.Close()
	switch mode {
	case "no-ready":
		time.Sleep(time.Hour)
	case "close-stdout":
		os.Stdout.Close()
		time.Sleep(time.Hour)
	}
	if mode == "linger" {
		defer func() {
			os.Stdout.Close()
			time.Sleep(time.Hour)
		}()
	}
	logf, _ := os.OpenFile(cmdLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	var mu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	emit := func(ev adapter.Event) {
		mu.Lock()
		enc.Encode(ev)
		mu.Unlock()
	}
	emit(adapter.Event{Type: adapter.EvReady, Protocol: adapter.ProtocolVersion})
	aborts := map[string]chan struct{}{}
	s := bufio.NewScanner(os.Stdin)
	s.Buffer(nil, 32<<20)
	for s.Scan() {
		logf.Write(append(s.Bytes(), '\n'))
		var c adapter.Command
		json.Unmarshal(s.Bytes(), &c)
		switch c.Type {
		case adapter.CmdAbort:
			if ch := aborts[c.TurnID]; ch != nil {
				close(ch)
				delete(aborts, c.TurnID)
			}
		case adapter.CmdTurn:
			id := c.TurnID
			ab := make(chan struct{})
			aborts[id] = ab
			step := func() { emit(adapter.Event{Type: adapter.EvStepStart, TurnID: id, Step: 1}) }
			switch c.Input {
			case "wait":
				emit(adapter.Event{Type: adapter.EvContext, TurnID: id, Model: c.Model})
				step()
				go func() {
					<-ab
					emit(adapter.Event{Type: adapter.EvTurnEnd, TurnID: id, Outcome: adapter.OutcomeAborted})
				}()
			case "finish-on-abort": // done before the abort came, only its turn_end late
				emit(adapter.Event{Type: adapter.EvContext, TurnID: id, Model: c.Model})
				step()
				emit(adapter.Event{Type: adapter.EvStepEnd, TurnID: id, Step: 1, Text: "done"})
				go func() {
					<-ab
					emit(adapter.Event{Type: adapter.EvTurnEnd, TurnID: id, Outcome: adapter.OutcomeCompleted, FinalText: "done"})
				}()
			case "ignore-abort":
				step()
			case "exit":
				step()
				os.Exit(3)
			case "wrong-id":
				emit(adapter.Event{Type: adapter.EvStepStart, TurnID: "someone-else", Step: 1})
			case "blob", "blob-symlink":
				name := "b-" + id + ".txt"
				p := filepath.Join(os.Getenv(adapter.EnvBlobDir), name)
				if c.Input == "blob" {
					os.WriteFile(p, []byte(id), 0o600)
				} else {
					os.WriteFile(p+".real", []byte(id), 0o600)
					os.Symlink(p+".real", p)
				}
				ref := `{"blob_file":"` + name + `","media_type":"text/plain"}`
				mu.Lock()
				// Numbers, escapes and key order the runner must keep.
				fmt.Printf(`{"type":"tool_start","turn_id":%q,"step":1,"call_id":"c1","name":"shot","args":{"z":1e400,"a":"<\u00e9>","f":%s}}`+"\n", id, ref)
				fmt.Printf(`{"type":"tool_end","turn_id":%q,"call_id":"c1","result":[{"saved":%s},{"blob_file":"x","size":3}]}`+"\n", id, ref)
				mu.Unlock()
				emit(adapter.Event{Type: adapter.EvTurnEnd, TurnID: id, Outcome: adapter.OutcomeCompleted, FinalText: "saved"})
			case "blob-half":
				name := "b-" + id + ".txt"
				os.WriteFile(filepath.Join(os.Getenv(adapter.EnvBlobDir), name), []byte(id), 0o600)
				mu.Lock()
				fmt.Printf(`{"type":"tool_start","turn_id":%q,"step":1,"call_id":"c1","name":"shot","args":{"f":{"blob_file":%q,"media_type":"text/plain"},"g":{"blob_file":"missing.txt","media_type":"text/plain"}}}`+"\n", id, name)
				mu.Unlock()
			case "blob-odd":
				dir := os.Getenv(adapter.EnvBlobDir)
				os.WriteFile(filepath.Join(dir, "b-"+id+".txt"), []byte(id), 0o600)
				os.WriteFile(filepath.Join(dir, "c-"+id+".txt"), []byte("c-"+id), 0o600)
				mu.Lock()
				// b under a key that decodes as the next one does (U+FFFD);
				// c inside an object shaped like a server reference.
				fmt.Printf(`{"type":"tool_start","turn_id":%q,"step":1,"call_id":"c1","name":"shot","args":{"\ud800":{"blob_file":"b-%s.txt","media_type":"text/plain"},"\ufffd":1,"o":{"blob":"%s","media_type":{"blob_file":"c-%s.txt","media_type":"text/plain"},"bytes":1}}}`+"\n", id, id, strings.Repeat("ab", 32), id)
				mu.Unlock()
				emit(adapter.Event{Type: adapter.EvTurnEnd, TurnID: id, Outcome: adapter.OutcomeCompleted, FinalText: "saved"})
			case "twice":
				mu.Lock()
				fmt.Printf(`{"type":"step_start","turn_id":%q,"step":1,"step":2}`+"\n", id)
				mu.Unlock()
			default:
				pause := func() {}
				if strings.HasPrefix(c.Input, "pause") {
					// Dialed before the first line, so the gate's accept
					// never waits for it.
					addr, _ := os.ReadFile(cmdLog + ".gate")
					g, err := net.Dial("tcp", string(addr))
					if err != nil {
						os.Exit(4)
					}
					r := bufio.NewReader(g)
					pause = func() {
						if _, err := r.ReadString('\n'); err != nil {
							os.Exit(4)
						}
					}
				}
				emit(adapter.Event{Type: adapter.EvContext, TurnID: id, Model: c.Model, SystemPrompt: "<sys>"})
				step()
				pause()
				emit(adapter.Event{Type: adapter.EvDelta, TurnID: id, Step: 1, Channel: adapter.ChannelText, Text: c.Input})
				pause()
				emit(adapter.Event{Type: adapter.EvStepEnd, TurnID: id, Step: 1, Text: c.Input})
				emit(adapter.Event{Type: adapter.EvTurnEnd, TurnID: id, Outcome: adapter.OutcomeCompleted, FinalText: c.Input})
			}
		}
	}
}

// fakeServer is the runner port as the gateway runs it: it says hello with
// what it has stored, refuses what the gateway refuses (decode and record in
// internal/gateway, with adapter.CheckLine on the event), keeps one copy of
// each seq, and acks unless told not to. tell sends to the live connection.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	conn    *websocket.Conn
	conns   int
	noAck   bool
	hello   func(stored int64) int64 // what the hello says; nil = the truth
	seen    func(seq int64)          // called with each seq received, in order, outside mu; nil = none
	records []runnerwire.FromRunner  // stored, seq 1..n
	sends   []int64                  // every seq received, resends included
	order   []int64                  // every seq received, deltas (0) included
	deltas  []runnerwire.FromRunner
	bad     []string // why a message was refused

	blobs      map[string][]byte // uploaded, by sha256
	puts       int               // every upload, repeats and refusals included
	blobStatus func() int        // the answer to the next upload; nil = 201
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/blobs/"); ok {
		f.putBlob(w, r, name)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() {
		c.CloseNow()
		f.mu.Lock()
		if f.conn == c {
			f.conn = nil
		}
		f.mu.Unlock()
	}()
	c.SetReadLimit(readLimit)
	f.mu.Lock()
	stored := int64(len(f.records))
	if f.hello != nil {
		stored = f.hello(stored)
	}
	f.conns++
	f.mu.Unlock()
	b, _ := json.Marshal(runnerwire.ToRunner{Type: runnerwire.TypeAck, AckSeq: stored, PodRun: "pr_9"}) // the token's
	if c.Write(r.Context(), websocket.MessageText, b) != nil {
		return
	}
	f.mu.Lock()
	f.conn = c
	f.mu.Unlock()
	for {
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		m, why := check(data)
		f.mu.Lock()
		if why != "" {
			f.bad = append(f.bad, why)
			f.mu.Unlock()
			c.Close(websocket.StatusPolicyViolation, "refused")
			return
		}
		f.order = append(f.order, m.Seq)
		if seen := f.seen; seen != nil {
			f.mu.Unlock()
			seen(m.Seq)
			f.mu.Lock()
		}
		if m.Seq == 0 {
			f.deltas = append(f.deltas, m)
			f.mu.Unlock()
			continue
		}
		f.sends = append(f.sends, m.Seq)
		for _, ref := range blobRefs.FindAllSubmatch(m.Event, -1) {
			if f.blobs[string(ref[1])] == nil {
				f.bad = append(f.bad, fmt.Sprintf("record %d names blob %s, not uploaded", m.Seq, ref[1]))
			}
		}
		n := int64(len(f.records))
		switch {
		case m.Seq == n+1:
			f.records = append(f.records, m)
		case m.Seq > n+1:
			f.bad = append(f.bad, fmt.Sprintf("seq gap: %d after %d", m.Seq, n))
			f.mu.Unlock()
			c.Close(websocket.StatusPolicyViolation, "gap")
			return
		}
		noAck, acked := f.noAck, int64(len(f.records))
		f.mu.Unlock()
		if !noAck {
			b, _ := json.Marshal(runnerwire.ToRunner{Type: runnerwire.TypeAck, AckSeq: acked})
			c.Write(r.Context(), websocket.MessageText, b)
		}
	}
}

// blobRefs finds the server references in a record.
var blobRefs = regexp.MustCompile(`"blob":"([0-9a-f]{64})"`)

// putBlob is gateway.Blobs, short: PUT /blobs/<sha256> of those bytes.
func (f *fakeServer) putBlob(w http.ResponseWriter, r *http.Request, name string) {
	b, err := io.ReadAll(r.Body)
	sum := sha256.Sum256(b)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	code := http.StatusCreated
	if f.blobStatus != nil {
		code = f.blobStatus()
	}
	switch {
	case r.Method != http.MethodPut || err != nil || hex.EncodeToString(sum[:]) != name || r.ContentLength != int64(len(b)):
		f.bad = append(f.bad, "a bad upload of "+name)
		code = http.StatusBadRequest
	case code/100 == 2:
		if f.blobs == nil {
			f.blobs = map[string][]byte{}
		}
		f.blobs[name] = b
	}
	w.WriteHeader(code)
}

// check is the gateway's decode and record, with adapter.CheckLine.
func check(data []byte) (runnerwire.FromRunner, string) {
	var m runnerwire.FromRunner
	var keys map[string]json.RawMessage
	if json.Unmarshal(data, &keys) != nil || len(keys) != 4 || keys["pod_run"] == nil || keys["seq"] == nil || keys["at"] == nil || keys["event"] == nil {
		return m, fmt.Sprintf("envelope: %.200s", data)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err.Error()
	}
	ev, vs := adapter.CheckLine(m.Event)
	switch {
	case len(vs) > 0:
		return m, fmt.Sprint(vs)
	case m.PodRun != "pr_9":
		return m, "pod run " + m.PodRun
	case (m.Seq == 0) != (ev.Type == adapter.EvDelta):
		return m, fmt.Sprintf("seq %d for %s", m.Seq, ev.Type)
	case ev.Type == adapter.EvReady:
		return m, "ready"
	case m.At.IsZero():
		return m, "no time"
	}
	return m, ""
}

func (f *fakeServer) url() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") }

func (f *fakeServer) tell(m runnerwire.ToRunner) {
	f.t.Helper()
	b, _ := json.Marshal(m)
	eventually(f.t, "a connection to tell "+m.TurnID, func() bool {
		f.mu.Lock()
		c := f.conn
		f.mu.Unlock()
		return c != nil && c.Write(context.Background(), websocket.MessageText, b) == nil
	})
}

func (f *fakeServer) drop() {
	f.mu.Lock()
	c := f.conn
	f.conn = nil
	f.mu.Unlock()
	if c != nil {
		c.CloseNow()
	}
}

type ev struct {
	Type, TurnID, Outcome, Error, FinalText string
}

// events decodes the stored records, in seq order.
func (f *fakeServer) events() []ev {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ev
	for _, m := range f.records {
		var e adapter.Event
		json.Unmarshal(m.Event, &e)
		out = append(out, ev{e.Type, e.TurnID, e.Outcome, e.Error, e.FinalText})
	}
	return out
}

func (f *fakeServer) turnEnds(turn string) []ev {
	var out []ev
	for _, e := range f.events() {
		if e.Type == adapter.EvTurnEnd && e.TurnID == turn {
			out = append(out, e)
		}
	}
	return out
}

// waitEnd waits for turn's turn_end and returns it; there must be exactly one.
func (f *fakeServer) waitEnd(turn string) ev {
	f.t.Helper()
	eventually(f.t, "turn_end of "+turn, func() bool { return len(f.turnEnds(turn)) > 0 })
	time.Sleep(50 * time.Millisecond) // a second one would show up by now
	ends := f.turnEnds(turn)
	if len(ends) != 1 {
		f.t.Fatalf("%d turn_end for %s: %+v", len(ends), turn, ends)
	}
	return ends[0]
}

func (f *fakeServer) noRefusals() {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bad) > 0 {
		f.t.Fatalf("server refused: %q", f.bad)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	if !soon(ok) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// soon reports whether ok holds within eventually's bound, for a test that
// has to clean up before it fails.
func soon(ok func() bool) bool {
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return false
}

// pod is one pod run's disk: the spool and the adapter's command log outlive
// runner processes.
type pod struct {
	t         *testing.T
	spool     string
	blobs     string // BlobDir
	cmdLog    string
	mode      string
	serverURL string
	adapter   []string // nil: this test binary as testAdapter
	cfg       Config   // timings
	logs      *syncBuf
	// accepting, when set, is told each time a gate's hook, holding the
	// gate's lock, is about to wait in Accept (TestGateCleanupWhileAccepting).
	accepting chan<- struct{}
	gateLn    net.Listener // the gate's, for a test that has to let its hook go
}

// gateBreakEnv, set in a test binary's environment, breaks one path of the
// gate test on purpose: TestGateWaitsEndWithTheirDiagnosis runs
// TestGateCleanupWhileAccepting so, once per path.
const gateBreakEnv = "FACTORY_TEST_GATE_BREAK"

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newPod(t *testing.T, serverURL string) *pod {
	d := t.TempDir()
	os.Mkdir(filepath.Join(d, "blobs"), 0o700)
	return &pod{t: t, spool: filepath.Join(d, "spool"), blobs: filepath.Join(d, "blobs"), cmdLog: filepath.Join(d, "commands"), mode: "ok", serverURL: serverURL,
		cfg: Config{StopGrace: 300 * time.Millisecond, ReadyTimeout: 5 * time.Second, ExitGrace: time.Second}, logs: &syncBuf{}}
}

func (p *pod) config() Config {
	cfg := p.cfg
	cfg.RunnerURL, cfg.Token, cfg.PodRun, cfg.SpoolDir, cfg.BlobDir, cfg.Log = p.serverURL, "tok", "pr_9", p.spool, p.blobs, p.logs
	cfg.Adapter = []string{os.Args[0], adapterArg, p.mode, p.cmdLog}
	if p.adapter != nil {
		cfg.Adapter = p.adapter
	}
	return cfg
}

// start runs RunAgent until the returned stop is called; stop returns its error.
func (p *pod) start() (stop func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunAgent(ctx, p.config()) }()
	var once sync.Once
	var err error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-done:
			case <-time.After(15 * time.Second):
				err = errors.New("RunAgent did not return")
			}
		})
		return err
	}
	p.t.Cleanup(func() {
		stop()
		if p.t.Failed() {
			p.t.Logf("runner log:\n%s", p.logs.String())
		}
	})
	return stop
}

// gate lets a "pause" turn's adapter go on: it prints its delta once the
// server has received step_start (seq 2), and its step_end once the server has
// received the delta. A delta that a later record overtakes is dropped
// (TestStaleDeltasAreDropped), so where the delta lands is left to no timing.
// Call before start. Its address is in <command log>.gate (a unix socket's
// path there could pass the length limit).
func (p *pod) gate(srv *fakeServer) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		p.t.Fatal(err)
	}
	p.gateLn = ln
	var (
		mu   sync.Mutex // c and done, between the hook and the cleanup
		c    net.Conn
		done bool
	)
	p.t.Cleanup(func() {
		if os.Getenv(gateBreakEnv) != "cleanup-order" { // the wrong order, on purpose
			ln.Close() // first: a hook in Accept returns, and lets go of mu
		}
		mu.Lock()
		defer mu.Unlock()
		ln.Close()
		done = true
		if c != nil {
			c.Close() // the adapter reads EOF, not a hang
		}
	})
	if os.Getenv(gateBreakEnv) == "setup" { // the address file cannot be written
		os.Mkdir(p.cmdLog+".gate", 0o700)
	}
	if err := os.WriteFile(p.cmdLog+".gate", []byte(ln.Addr().String()), 0o600); err != nil {
		p.t.Fatal(err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.seen = func(seq int64) {
		if seq != 2 && seq != 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		if c == nil {
			if p.accepting != nil {
				p.accepting <- struct{}{}
			}
			var err error
			if c, err = ln.Accept(); err != nil { // dialed before its first line
				done = true
				return
			}
		}
		c.Write([]byte("\n"))
		if seq == 0 { // the last it waits for
			c.Close()
			done = true
		}
	}
}

// dialGate connects to p's gate as the adapter does and closes that
// connection when owner ends, whatever became of the test that called it:
// the one way a test makes a gate connection (TestGateConnectionsAreMadeByDialGate;
// review #118 r1 and #119 r1 both found one left open). owner may be a test
// above the caller's, which keeps the connection after the caller's subtest
// ended. Errors are returned, not failed on: owner may not be the calling
// goroutine's test.
func dialGate(owner *testing.T, p *pod) (net.Conn, error) {
	addr, err := os.ReadFile(p.cmdLog + ".gate")
	if err != nil {
		return nil, err
	}
	g, err := net.Dial("tcp", string(addr))
	if err != nil {
		return nil, err
	}
	owner.Cleanup(func() { g.Close() })
	return g, nil
}

// commands returns the turn ids of the commands of type typ the adapters read.
func (p *pod) commands(typ string) []string {
	b, _ := os.ReadFile(p.cmdLog)
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var c adapter.Command
		if json.Unmarshal([]byte(l), &c) == nil && c.Type == typ {
			out = append(out, c.TurnID)
		}
	}
	return out
}

// pids returns the pids of the adapters this pod started.
func (p *pod) pids() []int {
	b, _ := os.ReadFile(p.cmdLog + ".pid")
	var out []int
	for _, f := range strings.Fields(string(b)) {
		var pid int
		fmt.Sscan(f, &pid)
		out = append(out, pid)
	}
	return out
}

// noAdapterLeft fails unless every adapter this pod started is gone and
// reaped (a zombie still answers signal 0).
func (p *pod) noAdapterLeft() {
	p.t.Helper()
	pids := p.pids()
	if len(pids) == 0 {
		p.t.Fatal("no adapter started")
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			p.t.Errorf("adapter %d is still there: %v", pid, err)
		}
	}
}

func turn(id, input string) runnerwire.ToRunner {
	return runnerwire.ToRunner{Type: runnerwire.TypeTurn, TurnID: id, SessionID: "se_1", Input: input, Model: "m/a"}
}

func stopTurn(id string) runnerwire.ToRunner {
	return runnerwire.ToRunner{Type: runnerwire.TypeStop, TurnID: id}
}

func types(evs []ev) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

// newServerFor serves h and returns its WebSocket URL.
func newServerFor(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}
