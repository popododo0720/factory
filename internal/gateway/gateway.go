// Package gateway is the runner port: it accepts the WebSocket a pod dials,
// stores the records it sends and acks them, and tells each runner the state
// the control loop wants (Connected, Tell). Everything that arrives here
// comes from a pod and is untrusted: the agent has a shell in the container
// the runner runs in.
//
// Deliver and Credential (sketch/server.go), keepers, context_change and
// deltas for Stream come later.
//
//	gw := gateway.New(st, podAuth, loop.Wake)
//	http.Serve(runnerListener, gw) // its own listener, cluster-internal only
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/towire"
	"github.com/popododo0720/factory/proto/adapter"
	wire "github.com/popododo0720/factory/proto/api"
)

// Pod is who a runner connection is.
type Pod struct {
	Agent domain.AgentID
	Run   domain.PodRunID
}

// PodAuth turns the bearer token of a connecting runner into its Pod, or an
// error for an unknown or ended pod run. The implementation belongs to
// internal/api, next to Authenticate, so that a token becomes an identity in
// one place; cmd/factoryd passes it in.
type PodAuth func(ctx context.Context, bearer string) (Pod, error)

// Records is the part of the store the gateway writes to.
type Records interface {
	AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (ackedSeq int64, err error)
	EndPodRun(ctx context.Context, run domain.PodRunID, now time.Time, payload json.RawMessage) error
	// RunConnected: the run's runner is connected. Called once the hello is
	// written and before the connection is listed, so a run that Connected
	// lists is a run the store knows was connected.
	RunConnected(ctx context.Context, run domain.PodRunID, now time.Time) error
}

// ReasonBadMessage is the pod_stopped reason when the gateway ends a pod run
// for a message it refuses for what it says.
const ReasonBadMessage = "bad_message"

// readLimit: an adapter line may be adapter.MaxLineBytes long, and the
// envelope around it is small. The library's default (32 KiB) would cut the
// connection on the first large tool result, and again on every resend.
const readLimit = adapter.MaxLineBytes + 4<<10

// A runner may be quiet for hours: an idle agent has nothing to send. So the
// server does not time reads out; it pings, and a connection that does not
// answer within pingTimeout is dropped. An ack that cannot be written within
// writeTimeout drops the connection too. Either way the runner reconnects and
// resends from its last ack, which the store dedupes.
const (
	pingEvery    = 30 * time.Second
	pingTimeout  = 10 * time.Second
	writeTimeout = 10 * time.Second
)

// Gateway serves the runner port.
type Gateway struct {
	st   Records
	auth PodAuth
	wake func()
	now  func() time.Time

	pingEvery, pingTimeout, writeTimeout time.Duration // tests shorten them
	beforeTell                           func()        // tests: runs after a Tell is taken, before its token check

	mu    sync.Mutex
	conns map[domain.PodRunID]*conn // one per pod run: the newest

	serving sync.WaitGroup // ServeHTTP calls, with their goroutines
}

// conn is one runner connection as Tell sees it.
type conn struct {
	agent    domain.AgentID
	ws       *websocket.Conn
	bearer   string              // its pod token, checked again before each write of a Tell
	want     runnerwire.ToRunner // what Tell asked for last; zero = nothing
	sent     runnerwire.ToRunner // what was written last
	credWant runnerwire.ToRunner
	credSent runnerwire.ToRunner
	kick     chan struct{} // room for one: want or credWant changed

	// cancel ends everything this connection does; done is closed when its
	// ServeHTTP has returned, with every goroutine it started. A newer
	// connection of the run cancels this one and waits for done before it
	// does anything, so no two connections of a run ever work at once.
	cancel context.CancelFunc
	done   chan struct{}
	// ready is set under the gateway's mu once the hello is written and
	// RunConnected has recorded the run: only then is c listed by Connected
	// and the loop woken, so no turn is dispatched to a connection whose
	// hello or record failed.
	ready bool
}

// New: wake is called when a runner connects or disconnects (the loop's
// Wake; a function that does nothing is fine).
func New(st Records, auth PodAuth, wake func()) *Gateway {
	return &Gateway{st: st, auth: auth, wake: wake, now: time.Now,
		pingEvery: pingEvery, pingTimeout: pingTimeout, writeTimeout: writeTimeout,
		conns: map[domain.PodRunID]*conn{}}
}

// Connected lists the pod runs whose runner is connected now: the newest
// connection of the run, once its hello is written and RunConnected has
// recorded the run.
func (g *Gateway) Connected() map[domain.PodRunID]domain.AgentID {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[domain.PodRunID]domain.AgentID, len(g.conns))
	for run := range g.conns {
		if c := g.listedConn(run); c != nil {
			out[run] = c.agent
		}
	}
	return out
}

// listedConn is the connection of run that the loop may use: the newest,
// once its hello is written and RunConnected has recorded the run; nil when
// there is none. Connected and Tell read connections only through it, so
// neither can see or use one the other does not. Callers hold mu.
func (g *Gateway) listedConn(run domain.PodRunID) *conn {
	if c := g.conns[run]; c != nil && c.ready {
		return c
	}
	return nil
}

// Tell makes want the state the runner of that run is told. It never
// blocks: each connection has room for one state waiting to be written, and
// a newer one replaces it. The connection's own goroutine writes it, with
// the ack's write timeout, and a failed write closes the connection. Nothing
// is written when that connection was already told the same; a new
// connection has been told nothing. No runner connected, or its newest
// connection not listed yet: nothing.
//
// Right before each write, not when it queues, it reads the token again: a
// run that has ended, in this process or another (`factoryd pod-run`), gets
// no turn or stop, and its connection is closed instead. That narrows the
// window; it does not close it: a message that passed the check can still
// cross the end of the run, and the adapter may start that turn. Its records
// are refused and the runner stops at the 401 of its next dial, but what the
// adapter already did is not undone (control.Runners).
func (g *Gateway) Tell(run domain.PodRunID, want runnerwire.ToRunner) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.listedConn(run)
	if c == nil {
		// Not listed: the loop did not see this connection. It is woken when
		// the connection is listed and tells it what is true then.
		return
	}
	c.want = want
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func (g *Gateway) Deliver(run domain.PodRunID, cred runnerwire.ToRunner) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.listedConn(run)
	if c == nil {
		return
	}
	cred.Credential = bytes.Clone(cred.Credential)
	c.credWant = cred
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func sameTell(a, b runnerwire.ToRunner) bool {
	return a.Type == b.Type && a.TurnID == b.TurnID && a.SessionID == b.SessionID &&
		a.Input == b.Input && a.Model == b.Model && a.Instructions == b.Instructions
}

func sameCred(a, b runnerwire.ToRunner) bool {
	if a.Type != b.Type || a.LoginID != b.LoginID || !bytes.Equal(a.Credential, b.Credential) {
		return false
	}
	if a.ValidUntil == nil || b.ValidUntil == nil {
		return a.ValidUntil == b.ValidUntil
	}
	return a.ValidUntil.Equal(*b.ValidUntil)
}

// add makes c the connection of run, ending the one it replaces: a runner
// that reconnects before the server noticed its old connection die must not
// be refused. Outside the map's lock, it cancels the old one and waits until
// its ServeHTTP has returned. Its work in flight is cut off: a store either
// committed or did not ("not now": the runner resends from c's hello), a
// Tell is told again to c by the loop. The wait cannot be cancelled: the old
// one, in its own add, may still wait for an older one, and c must not work
// before that chain has returned. So no two connections of a run ever work
// at once, and c's hello is read after every older store. c is not listed by
// Connected yet (see ready).
func (g *Gateway) add(run domain.PodRunID, c *conn) {
	g.mu.Lock()
	old := g.conns[run]
	g.conns[run] = c
	unlisted := old != nil && old.ready // the run leaves Connected until c is listed
	g.mu.Unlock()
	if unlisted {
		g.wake()
	}
	if old != nil {
		old.cancel()
		<-old.done // not cancellable: c works only after old has returned
	}
}

// listed marks c ready, if it is still the run's connection, and wakes the
// loop, which may now dispatch to it.
func (g *Gateway) listed(run domain.PodRunID, c *conn) {
	g.mu.Lock()
	ok := g.conns[run] == c
	if ok {
		c.ready = true
	}
	g.mu.Unlock()
	if ok {
		g.wake()
	}
}

// Wait returns when every ServeHTTP call and its goroutines have returned.
// The http.Server does not wait for them (the connections are hijacked):
// cancel their context (http.Server.BaseContext), then Wait, then close the
// store.
func (g *Gateway) Wait() { g.serving.Wait() }

// unlist takes c out of Connected, as the first thing it does when it ends,
// and wakes the loop when c was listed. c stays the run's connection until
// remove: a newer one must still find it, and wait for it.
func (g *Gateway) unlist(run domain.PodRunID, c *conn) {
	g.mu.Lock()
	wasListed := g.conns[run] == c && c.ready
	c.ready = false
	g.mu.Unlock()
	if wasListed {
		g.wake()
	}
}

// remove forgets c, unless a newer connection has replaced it. It is the
// last thing c does, after done is closed.
func (g *Gateway) remove(run domain.PodRunID, c *conn) {
	g.mu.Lock()
	if g.conns[run] == c {
		delete(g.conns, run)
	}
	g.mu.Unlock()
}

// tells writes what Tell asks for until ctx ends.
func (g *Gateway) tells(ctx context.Context, c *conn) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.kick:
		}
		for {
			g.mu.Lock()
			credWant, credSent := c.credWant, c.credSent
			want, sent := c.want, c.sent
			g.mu.Unlock()
			needCred := credWant.Type != "" && !sameCred(credWant, credSent)
			needTell := want.Type != "" && !sameTell(want, sent)
			if !needCred && !needTell {
				break
			}
			next := want
			isCred := false
			if needCred {
				next = credWant
				isCred = true
			}
			if g.beforeTell != nil {
				g.beforeTell()
			}
			if _, err := g.auth(ctx, c.bearer); err != nil {
				c.ws.Close(websocket.StatusPolicyViolation, "the pod run has ended")
				return
			}
			if !g.write(ctx, c.ws, next) {
				c.ws.CloseNow()
				return
			}
			g.mu.Lock()
			if isCred {
				c.credSent = next
			} else {
				c.sent = next
			}
			g.mu.Unlock()
		}
	}
}

// ServeHTTP upgrades one runner connection. The token comes in the
// Authorization header only; without a valid one there is no upgrade. Per
// message: record(), store, ack. The first message on a connection is the
// server's: an ack of what is stored.
//
// Every message gets one of three answers (Shared 2026-11-25-control-loop
// §4): stored, and acked; not now: a store error or a seq gap closes the
// connection, nothing of the message is stored, and the runner resends from
// its last ack; or never: a message refused for what it says (not text, not
// a message decode reads, one record() refuses) would be refused again on
// every resend and hold back the spool behind it, so the pod run is ended
// (pod_stopped "bad_message", its Running turn with it) before the
// connection closes with 1008. The store gives the same answers.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.serving.Add(1)
	defer g.serving.Done()
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		http.Error(w, "no pod token", http.StatusUnauthorized)
		return
	}
	pod, err := g.auth(r.Context(), bearer)
	if err != nil {
		http.Error(w, "unknown pod token", http.StatusUnauthorized)
		return
	}
	hw := &hijacked{ResponseWriter: w}
	aw := http.ResponseWriter(hw)
	if !canHijack(w) {
		aw = w // Accept refuses it (501); hw would claim it can
	}
	c, err := websocket.Accept(aw, r, nil)
	if err != nil {
		return // Accept has answered
	}
	c.SetReadLimit(readLimit)
	ctx, cancel := context.WithCancel(r.Context())
	// Cancelling ends everything this connection does at once: the socket is
	// closed under the library, so a read, a write or a close handshake in
	// flight returns now instead of waiting for the peer.
	context.AfterFunc(ctx, func() { hw.conn.Close() })
	me := &conn{agent: pod.Agent, ws: c, bearer: bearer, kick: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	var work sync.WaitGroup // keepAlive and tells
	defer func() {
		g.unlist(pod.Run, me) // the loop stops seeing it first
		cancel()
		work.Wait()
		c.CloseNow()
		close(me.done)        // nothing of this connection runs any more
		g.remove(pod.Run, me) // only now can a newer connection not find it
	}()
	g.add(pod.Run, me) // waits until the older connection of the run has returned
	if ctx.Err() != nil {
		return // replaced while it waited
	}
	// Hello: the server speaks first, with the seq it has stored for this pod
	// run (0 for none; a nil batch stores nothing) and the pod run itself.
	// It is read after add, so no older connection stores after it.
	// A runner sends nothing before it, and stops when it is set up for
	// another pod run or its spool cannot continue from it, so a spool that
	// is not this run's cannot be mistaken for a resend.
	stored, err := g.st.AppendAdapterEvents(ctx, pod.Agent, pod.Run, nil)
	if err != nil {
		c.Close(websocket.StatusInternalError, "stored seq unknown; dial again")
		return
	}
	if !g.write(ctx, c, runnerwire.ToRunner{Type: runnerwire.TypeAck, AckSeq: stored, PodRun: string(pod.Run)}) {
		return // failed, or already replaced; never listed
	}
	if err := g.st.RunConnected(ctx, pod.Run, g.now()); err != nil {
		c.Close(websocket.StatusInternalError, "not recorded as connected; dial again")
		return // never listed: the runner dials again, or finds its token dead
	}
	g.listed(pod.Run, me)
	// Pings only now: their pongs are read by the loop below, and before the
	// hello the runner has nothing to answer (or this one waits in add).
	work.Add(2)
	go func() { defer work.Done(); g.keepAlive(ctx, c, bearer) }()
	go func() { defer work.Done(); g.tells(ctx, me) }()
	for {
		typ, data, err := c.Read(ctx)
		if errors.Is(err, websocket.ErrMessageTooBig) {
			// The library has closed with 1009. The runner would send the
			// same message again, and it would be too big again: never.
			g.never(ctx, c, pod, fmt.Errorf("a message longer than %d bytes", readLimit))
			return
		}
		if err != nil {
			return // closed or broken
		}
		if !g.handle(ctx, c, pod, typ, data) { // handled and closed
			return
		}
	}
}

// handle stores one message and acks it, and says whether to read on.
func (g *Gateway) handle(ctx context.Context, c *websocket.Conn, pod Pod, typ websocket.MessageType, data []byte) bool {
	if typ != websocket.MessageText {
		g.never(ctx, c, pod, errors.New("text messages only"))
		return false
	}
	m, err := decode(data)
	if err != nil {
		g.never(ctx, c, pod, err)
		return false
	}
	e, live, err := record(pod, m)
	if err != nil {
		g.never(ctx, c, pod, err)
		return false
	}
	if live {
		return true // deltas reach Stream once it exists
	}
	acked, err := g.st.AppendAdapterEvents(ctx, pod.Agent, pod.Run, []domain.Event{e})
	if err != nil {
		c.Close(websocket.StatusInternalError, "not stored; resend from the last ack")
		return false
	}
	return g.write(ctx, c, runnerwire.ToRunner{Type: runnerwire.TypeAck, AckSeq: acked})
}

// never ends the pod run for a message that can never be stored, then
// closes with 1008. If the run cannot be ended now, the connection closes
// as "not now": the runner sends the same message again, and it is tried
// again. A Tell after the end is not written: tells checks the token.
func (g *Gateway) never(ctx context.Context, c *websocket.Conn, pod Pod, why error) {
	payload, _ := towire.JSON(wire.PodStoppedPayload{PodRun: string(pod.Run), Reason: ReasonBadMessage})
	if err := g.st.EndPodRun(ctx, pod.Run, g.now(), payload); err != nil {
		c.Close(websocket.StatusInternalError, "refused, and the pod run could not be ended; dial again")
		return
	}
	c.Close(websocket.StatusPolicyViolation, reason(fmt.Errorf("the pod run has ended: %w", why)))
}

func (g *Gateway) write(ctx context.Context, c *websocket.Conn, m runnerwire.ToRunner) bool {
	ack, _ := towire.JSON(m)
	wctx, done := context.WithTimeout(ctx, g.writeTimeout)
	defer done()
	return c.Write(wctx, websocket.MessageText, ack) == nil
}

// keepAlive pings until ctx ends, and drops the connection at the first ping
// that gets no answer in time. The pong is read by the Read in ServeHTTP.
// Before each ping it reads the token again and closes the connection when
// its pod run has ended: whoever ended it may be another process
// (`factoryd pod-run`), so no call could tell this one.
func (g *Gateway) keepAlive(ctx context.Context, c *websocket.Conn, bearer string) {
	t := time.NewTicker(g.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := g.auth(ctx, bearer); err != nil {
			c.Close(websocket.StatusPolicyViolation, "the pod run has ended")
			return
		}
		pctx, done := context.WithTimeout(ctx, g.pingTimeout)
		err := c.Ping(pctx)
		done()
		if err != nil {
			c.CloseNow()
			return
		}
	}
}

// envelopeKeys are the keys of a runnerwire.FromRunner, exactly: Go would
// also take "Seq" or "SEQ" for "seq".
var envelopeKeys = []string{"pod_run", "seq", "at", "event"}

// decode reads one message from a pod. Every key of envelopeKeys must be
// there once, spelled exactly, with a value that is not null, and nothing
// else: a message that says two things (two "seq", "seq" and "Seq") is
// refused, not read as one of them, and "seq":null is not read as seq 0.
func decode(data []byte) (runnerwire.FromRunner, error) {
	fields, err := objectFields(data)
	if err != nil {
		return runnerwire.FromRunner{}, fmt.Errorf("%w: message: %v", errMessage, err)
	}
	if len(fields) != len(envelopeKeys) {
		return runnerwire.FromRunner{}, fmt.Errorf("%w: message has %d keys, want %q", errMessage, len(fields), envelopeKeys)
	}
	for _, k := range envelopeKeys {
		v, ok := fields[k]
		if !ok || bytes.Equal(v, []byte("null")) {
			return runnerwire.FromRunner{}, fmt.Errorf("%w: message needs %q, not null", errMessage, k)
		}
	}
	var m runnerwire.FromRunner
	if err := json.Unmarshal(data, &m); err != nil {
		return runnerwire.FromRunner{}, fmt.Errorf("%w: message: %v", errMessage, err)
	}
	return m, nil
}

// objectFields reads one JSON object into its top-level fields, values as
// sent, and refuses anything else: not an object, a key twice, data after
// it. Linear in the input: each key is looked up once in a map.
func objectFields(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k := tok.(string) // inside an object the decoder yields only string keys
		if _, dup := fields[k]; dup {
			return nil, fmt.Errorf("key %q twice", k)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		fields[k] = v
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the object")
	}
	return fields, nil
}

// stored are the adapter line types that become records. "ready" never
// crosses this wire; "delta" is live only.
var stored = map[string]bool{
	adapter.EvStepStart: true, adapter.EvToolStart: true, adapter.EvToolEnd: true, adapter.EvStepEnd: true,
	adapter.EvContext: true, adapter.EvNote: true, adapter.EvTurnEnd: true,
}

var errMessage = errors.New("gateway")

// record is the one place a message from a pod is checked and becomes a
// domain.Event. Pure. live is true for a delta, which has no record.
//
//   - m.PodRun is the pod run of the token
//   - m.Event is a valid adapter line: adapter.CheckLine, the runner's own
//     check, finds nothing (SPEC.md 2 and 4: size, UTF-8, no key twice, the
//     fields its type has and no other). The pod is not trusted: an agent
//     in it can dial with the token and skip the runner (Shared
//     2026-11-26-runner, decision 4).
//   - m.Seq is 0 exactly when type is "delta"; never negative
//   - m.Seq >= 1: type is a stored type, and m.At is set and storable
//
// The Event has Seq, Turn, At, Type and Payload set. Payload is the object
// without "type" and "turn_id" (they are columns), every value as sent
// (number spelling, "<", inside args and result). A field that a newer spec
// adds is refused, not kept: the server is upgraded before the runner.
func record(pod Pod, m runnerwire.FromRunner) (e domain.Event, live bool, err error) {
	bad := func(format string, a ...any) (domain.Event, bool, error) {
		return domain.Event{}, false, fmt.Errorf("%w: seq %d: "+format, append([]any{errMessage, m.Seq}, a...)...)
	}
	if m.PodRun != string(pod.Run) {
		return bad("pod run %q is not this connection's", m.PodRun)
	}
	ev, vs := adapter.CheckLine(m.Event)
	if len(vs) > 0 {
		return bad("event: %s: %s", vs[0].Rule, vs[0].Detail)
	}
	typ, turn := ev.Type, ev.TurnID
	switch {
	case m.Seq < 0:
		return bad("negative seq")
	case (m.Seq == 0) != (typ == adapter.EvDelta):
		return bad("type %q: seq 0 is for deltas, and only for them", typ)
	case m.Seq == 0:
		return domain.Event{}, true, nil
	case !stored[typ]:
		return bad("type %q is not a record", typ)
	case m.At.IsZero():
		return bad("no time")
	case !time.Unix(0, m.At.UnixNano()).Equal(m.At):
		return bad("time %s is outside 1678-2262 and cannot be stored", m.At)
	}
	obj, err := objectFields(m.Event)
	if err != nil {
		return bad("event: %v", err)
	}
	delete(obj, "type")
	delete(obj, "turn_id")
	payload, err := towire.JSON(obj) // keep "<" as sent, not as \u003c
	if err != nil {
		return bad("payload: %v", err)
	}
	return domain.Event{Seq: m.Seq, Turn: domain.TurnID(turn), At: m.At, Type: typ, Payload: payload}, false, nil
}

// reason fits an error into a close frame, which holds 123 bytes of UTF-8;
// a longer one makes Close fail and the runner sees no reason at all.
func reason(err error) string {
	r := err.Error()
	if len(r) > 123 {
		r = strings.ToValidUTF8(r[:120], "") + "..."
	}
	return r
}

// hijacked keeps the connection that websocket.Accept hijacks, so that
// cancelling a connection can close its socket under the library.
type hijacked struct {
	http.ResponseWriter
	conn net.Conn
}

func (h *hijacked) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	h.conn = c
	return c, rw, err
}

// canHijack: w, or a writer it unwraps to, can hand over its connection, as
// websocket.Accept and http.ResponseController look for it.
func canHijack(w http.ResponseWriter) bool {
	for {
		switch t := w.(type) {
		case http.Hijacker:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return false
		}
	}
}
