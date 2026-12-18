package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/proto/adapter"
)

var (
	t0  = time.Date(2026, 11, 25, 8, 0, 0, 0, time.UTC)
	pod = Pod{Agent: "ag_1", Run: "pr_9"}
)

type fixture struct {
	st    *store.Store
	gw    *Gateway
	srv   *httptest.Server
	ended atomic.Bool  // the token's run has ended, as PodAuth sees it
	wakes atomic.Int32 // calls of wake
	pings atomic.Int32 // pings its runners received (a runner answers each while it reads)
}

// newFixture serves a gateway on a real store. The one valid token is "tok".
func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	seed(t, st)
	f := &fixture{st: st}
	// The token's run is read from the store, as factoryd does: a run ended
	// there fails it.
	auth := func(ctx context.Context, bearer string) (Pod, error) {
		if bearer != "tok" || f.ended.Load() {
			return Pod{}, errors.New("unknown token")
		}
		if _, _, err := st.PodRunByTokenHash(ctx, make([]byte, store.HashLen)); err != nil {
			return Pod{}, err
		}
		return pod, nil
	}
	f.gw = New(st, auth, func() { f.wakes.Add(1) })
	f.srv = httptest.NewServer(f.gw)
	t.Cleanup(func() { f.srv.Close(); st.Close() })
	return f
}

func (f *fixture) dial(t *testing.T, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.srv.URL, "http"), &websocket.DialOptions{HTTPHeader: header,
		OnPingReceived: func(context.Context, []byte) bool { f.pings.Add(1); return true }})
}

// runner is one connection, as a runner holds it. hello is the server's
// first message: the seq stored when it connected, and the pod run.
type runner struct {
	t     *testing.T
	c     *websocket.Conn
	hello runnerwire.ToRunner
}

func (f *fixture) connect(t *testing.T) *runner {
	t.Helper()
	r := f.open(t)
	m, err := r.next()
	if err != nil || m.Type != runnerwire.TypeAck {
		t.Fatalf("want the hello, got %+v %v", m, err)
	}
	r.hello = m
	return r
}

// open dials and reads nothing, not even the hello.
func (f *fixture) open(t *testing.T) *runner {
	t.Helper()
	c, _, err := f.dial(t, http.Header{"Authorization": {"Bearer tok"}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(1 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return &runner{t: t, c: c}
}

// first is the first message of r (the hello, or the close), read in the
// background so the test can check it has not come yet.
type first struct {
	m   runnerwire.ToRunner
	err error
}

func (r *runner) first() <-chan first {
	ch := make(chan first, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, b, err := r.c.Read(ctx)
		var m runnerwire.ToRunner
		if err == nil {
			err = json.Unmarshal(b, &m)
		}
		ch <- first{m, err}
	}()
	return ch
}

// none: nothing on ch for a while.
func none(t *testing.T, what string, ch <-chan first) {
	t.Helper()
	select {
	case f := <-ch:
		t.Fatalf("%s came too early: %+v %v", what, f.m, f.err)
	case <-time.After(200 * time.Millisecond):
	}
}

func line(seq int64, typ string) json.RawMessage {
	if typ == adapter.EvDelta {
		return json.RawMessage(fmt.Sprintf(`{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x%d"}`, seq))
	}
	if typ == adapter.EvNote {
		return json.RawMessage(fmt.Sprintf(`{"type":"note","turn_id":"tu_1","kind":"retry","detail":"n%d"}`, seq))
	}
	return json.RawMessage(fmt.Sprintf(`{"type":%q,"turn_id":"tu_1","step":%d}`, typ, seq))
}

func msg(seq int64, event json.RawMessage) runnerwire.FromRunner {
	return runnerwire.FromRunner{PodRun: string(pod.Run), Seq: seq, At: t0.Add(time.Duration(seq) * time.Second), Event: event}
}

func (r *runner) send(m runnerwire.FromRunner) {
	r.t.Helper()
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.c.Write(ctx, websocket.MessageText, b); err != nil {
		r.t.Fatal(err)
	}
}

// next reads the next message from the server: an ack, or the close.
func (r *runner) next() (runnerwire.ToRunner, error) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, b, err := r.c.Read(ctx)
	if err != nil {
		return runnerwire.ToRunner{}, err
	}
	var m runnerwire.ToRunner
	if err := json.Unmarshal(b, &m); err != nil {
		r.t.Fatal(err)
	}
	return m, nil
}

func (r *runner) ack() int64 {
	r.t.Helper()
	m, err := r.next()
	if err != nil || m.Type != runnerwire.TypeAck {
		r.t.Fatalf("want an ack, got %+v %v", m, err)
	}
	return m.AckSeq
}

// gone: the connection ends, with or without a close frame, and delivers
// nothing more.
func (r *runner) gone() {
	r.t.Helper()
	if m, err := r.next(); err == nil {
		r.t.Fatalf("want the connection gone, got %+v", m)
	}
}

// closed: the server closes with code, and sends no ack before.
func (r *runner) closed(code websocket.StatusCode) {
	r.t.Helper()
	m, err := r.next()
	if got := websocket.CloseStatus(err); got != code {
		r.t.Fatalf("want close %v, got %+v %v", code, m, err)
	}
}

// records are the adapter records stored (not seed's), every page.
func (f *fixture) records(t *testing.T) []domain.Event {
	t.Helper()
	var out []domain.Event
	for after := int64(0); ; {
		evs, next, err := f.st.EventsAfter(context.Background(), after, store.EventFilter{}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, slices.DeleteFunc(evs, func(e domain.Event) bool { return e.Source != domain.SourceAdapter })...)
		if next == after {
			return out
		}
		after = next
	}
}

// A runner that reconnects and resends 1..N leaves N records, acked N.
func TestResendAfterReconnectIsStoredOnce(t *testing.T) {
	f := newFixture(t)
	const n = 5
	for round := range 2 {
		r := f.connect(t)
		for seq := int64(1); seq <= n; seq++ {
			r.send(msg(seq, line(seq, adapter.EvStepStart)))
			want := seq
			if round == 1 {
				want = n // acks are cumulative: all n are stored
			}
			if got := r.ack(); got != want {
				t.Fatalf("round %d: ack %d after seq %d, want %d", round, got, seq, want)
			}
		}
		r.c.Close(websocket.StatusNormalClosure, "")
	}
	evs := f.records(t)
	if len(evs) != n {
		t.Fatalf("%d records, want %d", len(evs), n)
	}
	for i, e := range evs {
		if e.Agent != pod.Agent || e.PodRun != pod.Run || e.Seq != int64(i+1) || e.Turn != "tu_1" ||
			e.Type != adapter.EvStepStart || e.Source != domain.SourceAdapter || !e.At.Equal(t0.Add(time.Duration(i+1)*time.Second)) ||
			string(e.Payload) != fmt.Sprintf(`{"step":%d}`, i+1) {
			t.Errorf("record %d: %+v %s", i, e, e.Payload)
		}
	}
}

// The server speaks first on every connection: an ack of the seq stored for
// the pod run, naming the pod run of the token, before the runner has sent
// anything. Later acks name no pod run.
func TestHelloIsTheStoredSeq(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	if r.hello.AckSeq != 0 || r.hello.PodRun != string(pod.Run) {
		t.Fatalf("hello %+v on an empty store, want seq 0 of %s", r.hello, pod.Run)
	}
	for seq := int64(1); seq <= 3; seq++ {
		r.send(msg(seq, line(seq, adapter.EvStepStart)))
		if m, err := r.next(); err != nil || m.Type != runnerwire.TypeAck || m.AckSeq != seq || m.PodRun != "" {
			t.Fatalf("ack %+v %v", m, err)
		}
	}
	r.c.Close(websocket.StatusNormalClosure, "")
	if r := f.connect(t); r.hello.AckSeq != 3 || r.hello.PodRun != string(pod.Run) {
		t.Fatalf("hello %+v after storing 3, want seq 3 of %s", r.hello, pod.Run)
	}
}

// The server stored 5..7 of a 5..9 batch and the connection broke: the runner
// resends 5..9 and only 8 and 9 are added.
func TestResendAfterPartialStore(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	for seq := int64(1); seq <= 7; seq++ {
		r.send(msg(seq, line(seq, adapter.EvNote)))
		r.ack()
	}
	r.c.CloseNow()
	r = f.connect(t)
	var acks []int64
	for seq := int64(5); seq <= 9; seq++ {
		r.send(msg(seq, line(seq, adapter.EvNote)))
		acks = append(acks, r.ack())
	}
	if fmt.Sprint(acks) != "[7 7 7 8 9]" {
		t.Errorf("acks %v", acks)
	}
	if n := len(f.records(t)); n != 9 {
		t.Errorf("%d records, want 9", n)
	}
}

// Deltas are taken, not stored and not acked; the numbering goes on.
func TestDeltasAreLiveOnly(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	r.send(msg(1, line(1, adapter.EvStepStart)))
	r.ack()
	r.send(msg(0, line(0, adapter.EvDelta)))
	r.send(msg(0, line(0, adapter.EvDelta)))
	r.send(msg(2, line(2, adapter.EvStepEnd)))
	if got := r.ack(); got != 2 { // the next message after the deltas
		t.Errorf("ack %d, want 2", got)
	}
	if n := len(f.records(t)); n != 2 {
		t.Errorf("%d records, want 2", n)
	}
}

// A line longer than the library's 32 KiB default is stored; a message longer
// than an adapter line may be closes the connection with 1009, and ends the
// pod run: it would be too big again on every resend.
func TestLongLines(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	big := json.RawMessage(`{"type":"tool_end","turn_id":"tu_1","call_id":"c1","result":"` + strings.Repeat("a", 1<<20) + `"}`)
	r.send(msg(1, big))
	if r.ack() != 1 {
		t.Fatal("big line not acked")
	}
	tooBig := json.RawMessage(`{"type":"tool_end","turn_id":"tu_1","call_id":"c2","result":"` + strings.Repeat("a", adapter.MaxLineBytes+8<<10) + `"}`)
	r.send(msg(2, tooBig))
	r.closed(websocket.StatusMessageTooBig)
	if evs := f.records(t); len(evs) != 1 || len(evs[0].Payload) < 1<<20 {
		t.Errorf("%d records", len(evs))
	}
	eventually(t, "pod_stopped bad_message", func() bool {
		evs, _, _ := f.st.EventsAfter(context.Background(), 0, store.EventFilter{Types: []string{"pod_stopped"}}, 10)
		return len(evs) == 1 && string(evs[0].Payload) == `{"pod_run":"`+string(pod.Run)+`","reason":"bad_message"}`
	})
}

// A message at the read limit, so a full-size adapter line in its envelope, is
// taken.
func TestFullSizeLineFits(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	head := `{"type":"tool_end","turn_id":"tu_1","call_id":"c1","result":"`
	ev := json.RawMessage(head + strings.Repeat("a", adapter.MaxLineBytes-len(head)-2) + `"}`)
	if len(ev) != adapter.MaxLineBytes {
		t.Fatalf("line of %d bytes", len(ev))
	}
	// Read whole, then refused for its pod run, with a reason that fits.
	for _, run := range []string{strings.Repeat("p", 100), strings.Repeat("é", 100)} {
		g := newFixture(t)
		r := g.connect(t)
		r.send(runnerwire.FromRunner{PodRun: run, Seq: 1, At: t0, Event: ev})
		r.closed(websocket.StatusPolicyViolation)
	}
	r.send(msg(1, ev))
	if r.ack() != 1 {
		t.Error("full-size line not acked")
	}
}

// No upgrade without a valid token in the Authorization header.
func TestTokenOnlyInTheHeader(t *testing.T) {
	f := newFixture(t)
	for name, h := range map[string]http.Header{
		"none":      nil,
		"unknown":   {"Authorization": {"Bearer nope"}},
		"no scheme": {"Authorization": {"tok"}},
		"empty":     {"Authorization": {"Bearer "}},
		"cookie":    {"Cookie": {"token=tok"}},
	} {
		c, resp, err := f.dial(t, h)
		if err == nil {
			c.CloseNow()
		}
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: %v", name, err)
		}
	}
	u := strings.Replace(f.srv.URL, "http", "ws", 1) + "/?token=tok"
	if c, _, err := websocket.Dial(context.Background(), u, nil); err == nil {
		c.CloseNow()
		t.Error("token in the URL accepted")
	}
}

// A message refused for what it says can never be stored: the pod run ends
// (pod_stopped "bad_message", its Running turn Failed), nothing of it is
// stored, and the connection closes with 1008. A seq gap is "not now": the
// connection closes, and the run lives on.
func TestRefusedMessages(t *testing.T) {
	text := func(m runnerwire.FromRunner) (websocket.MessageType, []byte) {
		b, _ := json.Marshal(m)
		return websocket.MessageText, b
	}
	type tc struct {
		typ   websocket.MessageType
		data  []byte
		never bool
	}
	mk := func(m runnerwire.FromRunner, never bool) tc { typ, b := text(m); return tc{typ, b, never} }
	for name, c := range map[string]tc{
		"gap":           mk(msg(2, line(2, adapter.EvNote)), false),
		"other pod run": mk(runnerwire.FromRunner{PodRun: "pr_8", Seq: 1, At: t0, Event: line(1, adapter.EvNote)}, true),
		"not an object": mk(msg(1, json.RawMessage(`[1]`)), true),
		"time too late": mk(runnerwire.FromRunner{PodRun: string(pod.Run), Seq: 1, At: time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC), Event: line(1, adapter.EvNote)}, true),
		"binary":        {websocket.MessageBinary, []byte(`{}`), true},
		"cut off":       {websocket.MessageText, []byte(`{"seq":`), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r := f.connect(t)
			if err := r.c.Write(context.Background(), c.typ, c.data); err != nil {
				t.Fatal(err)
			}
			if c.never {
				r.closed(websocket.StatusPolicyViolation)
			} else {
				r.closed(websocket.StatusInternalError)
			}
			if n := len(f.records(t)); n != 0 {
				t.Errorf("%d records", n)
			}
			tu, err := f.st.Turn(context.Background(), "tu_1")
			if err != nil {
				t.Fatal(err)
			}
			done, ended := tu.State.(domain.Done)
			if ended != c.never || ended && done.Outcome != domain.Failed {
				t.Errorf("tu_1 %+v", tu.State)
			}
			evs, _, _ := f.st.EventsAfter(context.Background(), 0, store.EventFilter{Types: []string{"pod_stopped"}}, 10)
			if c.never && (len(evs) != 1 || string(evs[0].Payload) != `{"pod_run":"`+string(pod.Run)+`","reason":"bad_message"}`) {
				t.Errorf("pod_stopped %+v", evs)
			}
			if !c.never {
				f.connect(t) // the run lives on
			}
		})
	}
}

// record, one rule per case.
func TestRecord(t *testing.T) {
	ok := func(seq int64, ev string) runnerwire.FromRunner { return msg(seq, json.RawMessage(ev)) }
	for _, c := range []struct {
		name    string
		m       runnerwire.FromRunner
		live    bool
		payload string // "" = refused
	}{
		{"step_start", ok(1, `{"type":"step_start","turn_id":"tu_1","step":1}`), false, `{"step":1}`},
		{"every field kept as sent, zero or not",
			ok(3, `{"type":"tool_end","turn_id":"tu_1","call_id":"c1","is_error":false,"result":{"n":1.50,"e":1e3,"s":"<a&b>"}}`),
			false, `{"call_id":"c1","is_error":false,"result":{"n":1.50,"e":1e3,"s":"<a&b>"}}`},
		{"context with an empty prompt", ok(1, `{"type":"context","turn_id":"tu_1","model":"m1","system_prompt":"","tools":[]}`), false, `{"model":"m1","system_prompt":"","tools":[]}`},
		// SPEC.md 2: no field the spec does not give the type. A newer spec's
		// field is refused, not kept: the server is upgraded first.
		{"a field no spec has", ok(3, `{"type":"tool_end","turn_id":"tu_1","call_id":"c1","future":null}`), false, ""},
		{"a field of another type", ok(3, `{"type":"tool_end","turn_id":"tu_1","call_id":"c1","input":0}`), false, ""},
		{"a required field missing", ok(1, `{"type":"step_start","turn_id":"tu_1"}`), false, ""},
		{"context without its model", ok(1, `{"type":"context","turn_id":"tu_1","system_prompt":"","tools":[]}`), false, ""},
		{"a field of the wrong type", ok(1, `{"type":"step_start","turn_id":"tu_1","step":"1"}`), false, ""},
		{"not UTF-8", ok(1, "{\"type\":\"note\",\"turn_id\":\"tu_1\",\"kind\":\"retry\",\"detail\":\"\xff\"}"), false, ""},
		{"an outcome the spec does not have", ok(1, `{"type":"turn_end","turn_id":"tu_1","outcome":"done"}`), false, ""},
		{"failed without an error", ok(1, `{"type":"turn_end","turn_id":"tu_1","outcome":"failed"}`), false, ""},
		{"delta without its channel", ok(0, `{"type":"delta","turn_id":"tu_1","step":1,"text":"x"}`), false, ""},
		{"turn_end", ok(9, `{"type":"turn_end","turn_id":"t.41_a-b","outcome":"completed"}`), false, `{"outcome":"completed"}`},
		{"delta", ok(0, `{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x"}`), true, ""},
		{"other pod run", runnerwire.FromRunner{PodRun: "pr_8", Seq: 1, At: t0, Event: json.RawMessage(`{"type":"note","turn_id":"tu_1","kind":"retry"}`)}, false, ""},
		{"no pod run", runnerwire.FromRunner{Seq: 1, At: t0, Event: json.RawMessage(`{"type":"note","turn_id":"tu_1","kind":"retry"}`)}, false, ""},
		{"no event", ok(1, ``), false, ""},
		{"event null", ok(1, `null`), false, ""},
		{"event an array", ok(1, `[{"type":"note","turn_id":"tu_1","kind":"retry"}]`), false, ""},
		{"event a string", ok(1, `"note"`), false, ""},
		{"no type", ok(1, `{"turn_id":"tu_1"}`), false, ""},
		{"type not a string", ok(1, `{"type":1,"turn_id":"tu_1"}`), false, ""},
		{"type null", ok(1, `{"type":null,"turn_id":"tu_1"}`), false, ""},
		{"no turn_id", ok(1, `{"type":"note"}`), false, ""},
		{"turn_id null", ok(1, `{"type":"note","turn_id":null}`), false, ""},
		{"turn_id not an id", ok(1, `{"type":"note","turn_id":"../x","kind":"retry"}`), false, ""},
		{"turn_id too long", ok(1, `{"type":"note","turn_id":"`+strings.Repeat("a", adapter.MaxIDLen+1)+`","kind":"retry"}`), false, ""},
		{"ready", ok(1, `{"type":"ready","protocol":1}`), false, ""},
		{"unknown type", ok(1, `{"type":"turn","turn_id":"tu_1"}`), false, ""},
		{"delta with a seq", ok(4, `{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x"}`), false, ""},
		{"record without a seq", ok(0, `{"type":"note","turn_id":"tu_1","kind":"retry"}`), false, ""},
		{"negative seq", ok(-1, `{"type":"note","turn_id":"tu_1","kind":"retry"}`), false, ""},
		{"negative seq, delta", ok(-1, `{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x"}`), false, ""},
		{"type twice", ok(1, `{"type":"delta","type":"note","turn_id":"tu_1","kind":"retry"}`), false, ""},
		{"turn_id twice", ok(1, `{"type":"note","turn_id":"tu_1","turn_id":"tu_2","kind":"retry"}`), false, ""},
		{"no time", runnerwire.FromRunner{PodRun: string(pod.Run), Seq: 1, Event: json.RawMessage(`{"type":"note","turn_id":"tu_1","kind":"retry"}`)}, false, ""},
		{"time not storable", runnerwire.FromRunner{PodRun: string(pod.Run), Seq: 1, At: time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC), Event: json.RawMessage(`{"type":"note","turn_id":"tu_1","kind":"retry"}`)}, false, ""},
	} {
		e, live, err := record(pod, c.m)
		switch {
		case c.live:
			if !live || err != nil {
				t.Errorf("%s: live %v, %v", c.name, live, err)
			}
		case c.payload == "":
			if err == nil || live || !errors.Is(err, errMessage) {
				t.Errorf("%s: accepted: %+v %s live=%v", c.name, e, e.Payload, live)
			}
		default:
			var typ, turn string
			json.Unmarshal(c.m.Event, &struct {
				T *string `json:"type"`
				U *string `json:"turn_id"`
			}{&typ, &turn})
			if err != nil || live || string(e.Payload) != c.payload || e.Type != typ || string(e.Turn) != turn ||
				e.Seq != c.m.Seq || !e.At.Equal(c.m.At) {
				t.Errorf("%s: %+v %s %v, want payload %s", c.name, e, e.Payload, err, c.payload)
			}
		}
	}
}

// decode takes each envelope key once, spelled exactly, and nothing else.
func TestDecode(t *testing.T) {
	const ev = `{"type":"note","turn_id":"tu_1","kind":"retry"}`
	good := `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":` + ev + `}`
	if m, err := decode([]byte(good)); err != nil || m.Seq != 1 || m.PodRun != "pr_9" || string(m.Event) != ev || !m.At.Equal(t0) {
		t.Fatalf("%+v %v", m, err)
	}
	for name, data := range map[string]string{
		"seq twice":        `{"pod_run":"pr_9","seq":1,"seq":2,"at":"2026-11-25T08:00:00Z","event":` + ev + `}`,
		"event twice":      `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":` + ev + `,"event":` + ev + `}`,
		"Seq for seq":      `{"pod_run":"pr_9","Seq":1,"at":"2026-11-25T08:00:00Z","event":` + ev + `}`,
		"seq and SEQ":      `{"pod_run":"pr_9","seq":1,"SEQ":2,"at":"2026-11-25T08:00:00Z","event":` + ev + `}`,
		"unknown key":      `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":` + ev + `,"agent":"ag_2"}`,
		"no seq":           `{"pod_run":"pr_9","at":"2026-11-25T08:00:00Z","event":` + ev + `}`,
		"not an object":    `[1]`,
		"two objects":      good + good,
		"broken":           `{"pod_run":`,
		"seq null":         `{"pod_run":"pr_9","seq":null,"at":"2026-11-25T08:00:00Z","event":{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x"}}`,
		"at null":          `{"pod_run":"pr_9","seq":0,"at":null,"event":{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x"}}`,
		"event null":       `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":null}`,
		"pod_run null":     `{"pod_run":null,"seq":1,"at":"2026-11-25T08:00:00Z","event":` + ev + `}`,
		"seq not a number": `{"pod_run":"pr_9","seq":"1","at":"2026-11-25T08:00:00Z","event":` + ev + `}`,
	} {
		if _, err := decode([]byte(data)); err == nil || !errors.Is(err, errMessage) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A message or an event that says two things is refused on the wire and
// stores nothing.
func TestDuplicateKeysAreRefused(t *testing.T) {
	for name, data := range map[string]string{
		"two seqs":         `{"pod_run":"pr_9","seq":2,"seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"note","turn_id":"tu_1","kind":"retry"}}`,
		"two types":        `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"delta","type":"note","turn_id":"tu_1","kind":"retry"}}`,
		"two turns":        `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"note","turn_id":"tu_2","turn_id":"tu_1","kind":"retry"}}`,
		"two other fields": `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"note","turn_id":"tu_1","kind":"retry","detail":"a","detail":"b"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r := f.connect(t)
			if err := r.c.Write(context.Background(), websocket.MessageText, []byte(data)); err != nil {
				t.Fatal(err)
			}
			r.closed(websocket.StatusPolicyViolation)
			if n := len(f.records(t)); n != 0 {
				t.Errorf("%d records", n)
			}
		})
	}
}

// The event itself is held to the adapter line limit, not only the message.
func TestEventLongerThanALineIsRefused(t *testing.T) {
	head := `{"type":"tool_end","turn_id":"tu_1","result":"`
	ev := json.RawMessage(head + strings.Repeat("a", adapter.MaxLineBytes-len(head)-1) + `"}`) // one byte over
	if len(ev) != adapter.MaxLineBytes+1 {
		t.Fatalf("event of %d bytes", len(ev))
	}
	if _, _, err := record(pod, msg(1, ev)); err == nil {
		t.Fatal("accepted")
	}
	f := newFixture(t)
	r := f.connect(t)
	r.send(msg(1, ev)) // fits the read limit with its envelope
	r.closed(websocket.StatusPolicyViolation)
	if n := len(f.records(t)); n != 0 {
		t.Errorf("%d records", n)
	}
}

// A runner that stops answering pings is dropped; one that answers stays,
// however long it is quiet. Both halves wait for what happened, not for a
// time: the answering runner for ten pings answered (the gateway sends the
// next only after the pong), with the real pong timeout (a 20 ms one dropped it when CI was busy); the
// silent runner for the gateway to have dropped it, and only then reads (a
// read answers pings).
func TestUnansweredPingDropsTheConnection(t *testing.T) {
	f := newFixture(t)
	f.gw.pingEvery = 20 * time.Millisecond

	live := f.connect(t)
	acks := make(chan int64, 4)
	go func() { // reading answers the pings
		for {
			_, m, err := live.c.Read(context.Background())
			if err != nil {
				close(acks)
				return
			}
			var a runnerwire.ToRunner
			json.Unmarshal(m, &a)
			acks <- a.AckSeq
		}
	}()
	live.send(msg(1, line(1, adapter.EvNote)))
	pinged := f.pings.Load()
	eventually(t, "ten pings answered", func() bool { return f.pings.Load() >= pinged+11 }) // the tenth answered before the eleventh came
	live.send(msg(2, line(2, adapter.EvNote)))
	if a, b := <-acks, <-acks; a != 1 || b != 2 {
		t.Errorf("acks %d %d from a quiet runner that answers pings", a, b)
	}

	g := newFixture(t)
	g.gw.pingEvery, g.gw.pingTimeout = 20*time.Millisecond, 20*time.Millisecond
	dead := g.connect(t) // never reads, so never answers
	eventually(t, "listed, then dropped", func() bool { return g.wakes.Load() == 2 })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := dead.c.Read(ctx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("silent runner still connected: %v", err)
	}
}

// Many keys cost linear time: 400k distinct keys (about 4 MiB) are read in
// well under a second. A quadratic duplicate check takes minutes here.
func TestManyKeysAreLinear(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"type":"note","turn_id":"tu_1"`)
	for i := range 400_000 {
		fmt.Fprintf(&b, `,"k%d":0`, i)
	}
	b.WriteString(`}`)
	start := time.Now()
	fields, err := objectFields([]byte(b.String()))
	if err != nil || len(fields) != 400_002 {
		t.Fatalf("%d fields, %v", len(fields), err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("400k keys took %v", d)
	}
}

// eventually waits for cond, failing after a few seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

func turnMsg(id string) runnerwire.ToRunner {
	return runnerwire.ToRunner{Type: runnerwire.TypeTurn, TurnID: id, SessionID: "se_1", Input: "x", Model: "m"}
}

// A connected runner is listed until it goes, and both wake the loop.
func TestConnected(t *testing.T) {
	f := newFixture(t)
	if len(f.gw.Connected()) != 0 {
		t.Fatal("connected before any runner")
	}
	r := f.connect(t)
	eventually(t, "listed", func() bool { return f.gw.Connected()[pod.Run] == pod.Agent })
	if f.wakes.Load() < 1 {
		t.Error("no wake on connect")
	}
	w := f.wakes.Load()
	r.c.Close(websocket.StatusNormalClosure, "")
	eventually(t, "gone", func() bool { return len(f.gw.Connected()) == 0 })
	eventually(t, "wake on disconnect", func() bool { return f.wakes.Load() > w })
}

// Tell writes a state once per connection: the same again writes nothing, a
// new one is written, and a new connection is told again.
func TestTell(t *testing.T) {
	f := newFixture(t)
	f.gw.Tell(pod.Run, turnMsg("tu_1")) // no runner: nothing, and no block
	r := f.connect(t)
	eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
	f.gw.Tell(pod.Run, turnMsg("tu_1"))
	if m, err := r.next(); err != nil || !sameTell(m, turnMsg("tu_1")) {
		t.Fatalf("%+v %v", m, err)
	}
	f.gw.Tell(pod.Run, turnMsg("tu_1"))
	stop := runnerwire.ToRunner{Type: runnerwire.TypeStop, TurnID: "tu_1"}
	f.gw.Tell(pod.Run, stop)
	if m, err := r.next(); err != nil || !sameTell(m, stop) {
		t.Fatalf("after the same again: %+v %v", m, err)
	}
	// A new connection replaces the old one, which is closed, and has been
	// told nothing.
	r2 := f.connect(t)
	r.gone()
	eventually(t, "replaced", func() bool {
		f.gw.mu.Lock()
		defer f.gw.mu.Unlock()
		c := f.gw.conns[pod.Run]
		// listed too: the runner reads its hello before the gateway lists
		// it, and a Tell before that is dropped (Tell, listedConn).
		return c != nil && c.ready && sameTell(c.want, runnerwire.ToRunner{})
	})
	f.gw.Tell(pod.Run, stop)
	if m, err := r2.next(); err != nil || !sameTell(m, stop) {
		t.Fatalf("new connection: %+v %v", m, err)
	}
	if len(f.gw.Connected()) != 1 {
		t.Error("the old connection's end removed the new one")
	}
}

// Tell never waits for a runner that does not read.
func TestTellDoesNotBlock(t *testing.T) {
	f := newFixture(t)
	f.connect(t) // never reads
	eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
	start := time.Now()
	for i := range 10000 {
		f.gw.Tell(pod.Run, turnMsg(fmt.Sprintf("tu_%d", i)))
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("10000 Tells took %v", d)
	}
}

// A newer connection of the run waits for the old one's work in flight (here
// a Tell being written): its hello comes after, and the old one does
// nothing more and is closed.
func TestReplacedConnectionStopsFirst(t *testing.T) {
	f := newFixture(t)
	hold, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	f.gw.beforeTell = func() {
		if held.CompareAndSwap(false, true) { // the first only; later ones pass
			close(hold)
			<-release
		}
	}
	r1 := f.connect(t)
	eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
	f.gw.Tell(pod.Run, turnMsg("tu_1"))
	<-hold // r1's write is in flight
	r2 := f.open(t)
	hello := r2.first()
	none(t, "the new connection's hello", hello)
	close(release)
	r1.gone() // the work in flight was cut: the old connection is told nothing
	if h := <-hello; h.err != nil || h.m.Type != runnerwire.TypeAck || h.m.AckSeq != 0 {
		t.Fatalf("hello %+v %v", h.m, h.err)
	}
	r2.send(msg(1, line(1, adapter.EvNote)))
	if r2.ack() != 1 {
		t.Error("the new connection's record")
	}
}

// holding blocks the first store of a record until released. Only the
// first: a store after it is not held up (sync.Once would hold it too, and
// hide a second connection storing out of turn).
type holding struct {
	Records
	held          atomic.Bool
	hold, release chan struct{}
}

func (h *holding) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, evs []domain.Event) (int64, error) {
	if len(evs) > 0 && h.held.CompareAndSwap(false, true) {
		close(h.hold)
		<-h.release
	}
	return h.Records.AppendAdapterEvents(ctx, agent, run, evs)
}

// Review #35 r2 (repeat: encode): with a store in flight on the oldest
// connection, the newer ones get no hello until it is done, however many
// overlap. The hello that comes is read after it (1, not 0), and only the
// newest connection works.
func TestReplacedConnectionStoresFirst(t *testing.T) {
	for _, n := range []int{2, 3} {
		t.Run(fmt.Sprintf("%d connections", n), func(t *testing.T) {
			f := newFixture(t)
			h := &holding{Records: f.st, hold: make(chan struct{}), release: make(chan struct{})}
			f.gw.st = h
			r1 := f.connect(t)
			r1.send(msg(1, line(1, adapter.EvNote)))
			<-h.hold // r1's store is in flight
			var rs []*runner
			var hellos []<-chan first
			for range n - 1 {
				r := f.open(t)
				rs, hellos = append(rs, r), append(hellos, r.first())
				// The map lists it before the older ones are retired: wait
				// for that, so the next one replaces this one.
				time.Sleep(50 * time.Millisecond)
			}
			// The middle ones are replaced while they wait: cut at once,
			// with no hello. The newest gets nothing yet.
			cut := make([]bool, len(hellos))
			for i, ch := range hellos[:len(hellos)-1] {
				select {
				case h := <-ch:
					if h.err == nil {
						t.Fatalf("connection %d's hello came too early: %+v", i+2, h.m)
					}
					cut[i] = true
				case <-time.After(200 * time.Millisecond):
				}
			}
			none(t, fmt.Sprintf("connection %d's hello", len(hellos)+1), hellos[len(hellos)-1])
			if stored, err := f.st.AppendAdapterEvents(context.Background(), pod.Agent, pod.Run, nil); err != nil || stored != 0 {
				t.Fatalf("stored %d %v while the old store was held", stored, err)
			}
			close(h.release)
			r1.gone() // its store in flight was cut or finished; either way it works no more
			stored, err := f.st.AppendAdapterEvents(context.Background(), pod.Agent, pod.Run, nil)
			if err != nil {
				t.Fatal(err)
			}
			// The middle ones are replaced: gone, maybe after their hello.
			for i, ch := range hellos[:len(hellos)-1] {
				if cut[i] {
					continue
				}
				if h := <-ch; h.err == nil {
					if h.m.AckSeq != stored {
						t.Errorf("connection %d: hello %+v, stored %d", i+2, h.m, stored)
					}
					rs[i].gone()
				}
			}
			last := rs[len(rs)-1]
			if h := <-hellos[len(hellos)-1]; h.err != nil || h.m.AckSeq != stored {
				t.Fatalf("the newest connection's hello: %+v %v, stored %d", h.m, h.err, stored)
			}
			for seq := stored + 1; seq <= 2; seq++ { // the runner resends from the hello
				last.send(msg(seq, line(seq, adapter.EvNote)))
				if last.ack() != seq {
					t.Errorf("the newest connection's record %d", seq)
				}
			}
			if got := len(f.records(t)); got != 2 {
				t.Errorf("%d records", got)
			}
		})
	}
}

// Wait returns only when the handlers, and their goroutines, have.
func TestWait(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	done := make(chan struct{})
	go func() { f.gw.Wait(); close(done) }()
	select {
	case <-done:
		t.Fatal("returned with a connection open")
	case <-time.After(100 * time.Millisecond):
	}
	r.c.CloseNow()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the connection closed")
	}
}

// A Tell is never written to the connection of a run that has ended, in
// the store, whether it ended before the Tell or after the Tell was queued
// and before its write: the connection closes with nothing on it.
func TestNoTellAfterTheEnd(t *testing.T) {
	end := func(t *testing.T, f *fixture) {
		t.Helper()
		if err := f.st.EndPodRun(context.Background(), pod.Run, t0.Add(time.Hour), json.RawMessage(`{"pod_run":"pr_9","reason":"replaced"}`)); err != nil {
			t.Error(err)
		}
	}
	t.Run("ended, then told", func(t *testing.T) {
		f := newFixture(t)
		r := f.connect(t)
		eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
		end(t, f)
		f.gw.Tell(pod.Run, turnMsg("tu_1"))
		r.closed(websocket.StatusPolicyViolation)
	})
	t.Run("told, then ended before the write", func(t *testing.T) {
		f := newFixture(t)
		f.gw.beforeTell = func() { end(t, f) }
		r := f.connect(t)
		eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
		f.gw.Tell(pod.Run, turnMsg("tu_1"))
		r.closed(websocket.StatusPolicyViolation)
	})
	t.Run("live: written", func(t *testing.T) {
		f := newFixture(t)
		var checks atomic.Int32
		f.gw.beforeTell = func() { checks.Add(1) }
		r := f.connect(t)
		eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
		f.gw.Tell(pod.Run, turnMsg("tu_1"))
		if m, err := r.next(); err != nil || !sameTell(m, turnMsg("tu_1")) || checks.Load() != 1 {
			t.Fatalf("%+v %v, %d checks", m, err, checks.Load())
		}
	})
}

func TestEndedRunLosesItsConnection(t *testing.T) {
	f := newFixture(t)
	f.gw.pingEvery = 20 * time.Millisecond
	r := f.connect(t)
	f.ended.Store(true)
	r.closed(websocket.StatusPolicyViolation)
	eventually(t, "gone", func() bool { return len(f.gw.Connected()) == 0 })
}

// helloStore makes the hello's read of the stored seq (a nil batch) wait
// for release and then fail, or pass, as told.
type helloStore struct {
	Records
	hold, release chan struct{}
	fail          atomic.Bool
}

func (h *helloStore) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, evs []domain.Event) (int64, error) {
	if evs == nil && h.hold != nil {
		close(h.hold)
		<-h.release
		h.hold = nil
	}
	if evs == nil && h.fail.Swap(false) {
		return 0, errors.New("stored seq unknown")
	}
	return h.Records.AppendAdapterEvents(ctx, agent, run, evs)
}

// Review #35 r3: a connection is listed by Connected, and the loop woken,
// only once its hello is written. Before, the loop could dispatch a turn to
// a connection whose hello then failed.
func TestListedOnlyAfterHello(t *testing.T) {
	f := newFixture(t)
	h := &helloStore{Records: f.st, hold: make(chan struct{}), release: make(chan struct{})}
	h.fail.Store(true)
	f.gw.st = h
	r := f.open(t)
	first := r.first()
	<-h.hold // the hello's read is in flight
	if n := len(f.gw.Connected()); n != 0 || f.wakes.Load() != 0 {
		t.Fatalf("listed before the hello: %d, %d wakes", n, f.wakes.Load())
	}
	close(h.release) // and it fails
	if got := <-first; websocket.CloseStatus(got.err) != websocket.StatusInternalError {
		t.Fatalf("want 1011, got %+v %v", got.m, got.err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(f.gw.Connected()); n != 0 || f.wakes.Load() != 0 {
		t.Fatalf("a failed hello was listed: %d, %d wakes", n, f.wakes.Load())
	}
	// The next dial says hello: listed, and the loop woken.
	f.connect(t)
	eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
	if f.wakes.Load() == 0 {
		t.Error("no wake")
	}
}

// Review #38 r1 (repeat: encode): a Tell to a connection that is not listed
// yet is dropped. The loop told the run it saw (the old connection); what it
// told must not reach the new one after its hello, when the turn may
// already be aborted. The loop is woken when the new one is listed and
// tells it what is true then.
func TestTellBeforeHelloIsDropped(t *testing.T) {
	f := newFixture(t)
	h := &helloStore{Records: f.st}
	f.gw.st = h
	f.connect(t) // A, listed
	eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
	h.hold, h.release = make(chan struct{}), make(chan struct{})
	b := f.open(t)
	hello := b.first()
	<-h.hold // B's hello is in flight
	f.gw.Tell(pod.Run, turnMsg("tu_1"))
	close(h.release)
	if got := <-hello; got.err != nil || got.m.Type != runnerwire.TypeAck {
		t.Fatalf("hello %+v %v", got.m, got.err)
	}
	next := b.first()
	none(t, "the Tell from before the hello", next)
	f.gw.Tell(pod.Run, turnMsg("tu_1")) // the loop, woken, tells again
	if got := <-next; got.err != nil || !sameTell(got.m, turnMsg("tu_1")) {
		t.Fatalf("after listing: %+v %v", got.m, got.err)
	}
}

// Review #38 r1: when a listed connection is replaced, the run leaves
// Connected, and the loop is woken even if the new one never says hello.
func TestReplacingAListedConnectionWakes(t *testing.T) {
	f := newFixture(t)
	h := &helloStore{Records: f.st}
	f.gw.st = h
	f.connect(t)
	eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
	before := f.wakes.Load()
	h.fail.Store(true)
	b := f.open(t)
	if got := <-b.first(); websocket.CloseStatus(got.err) != websocket.StatusInternalError {
		t.Fatalf("want 1011, got %+v %v", got.m, got.err)
	}
	eventually(t, "woken", func() bool { return f.wakes.Load() > before })
	if n := len(f.gw.Connected()); n != 0 {
		t.Errorf("%d listed", n)
	}
}

// cut holds the first store of a record until released, then fails it the
// way a store does whose context has ended.
type cut struct {
	Records
	held          atomic.Bool
	hold, release chan struct{}
}

func (c *cut) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, evs []domain.Event) (int64, error) {
	if len(evs) > 0 && c.held.CompareAndSwap(false, true) {
		close(c.hold)
		<-c.release
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	return c.Records.AppendAdapterEvents(ctx, agent, run, evs)
}

// A replaced connection whose store was cut does not close with a reason:
// Close would wait for its peer, up to five seconds, and the new
// connection's hello with it. This peer reads nothing, so it never answers.
func TestReplacedConnectionDoesNotWaitForItsPeer(t *testing.T) {
	f := newFixture(t)
	c := &cut{Records: f.st, hold: make(chan struct{}), release: make(chan struct{})}
	f.gw.st = c
	r1 := f.connect(t)
	r1.send(msg(1, line(1, adapter.EvNote)))
	<-c.hold
	r2 := f.open(t)
	hello := r2.first()
	time.Sleep(50 * time.Millisecond) // r2 has cancelled r1
	start := time.Now()
	close(c.release)
	h := <-hello
	if h.err != nil || h.m.Type != runnerwire.TypeAck || h.m.AckSeq != 0 {
		t.Fatalf("hello %+v %v", h.m, h.err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the hello came %v after the cut store: the old handler waited for its peer", d)
	}
}

// Review #40 r1 (repeat: encode, the replacement order of 35-r2): a
// connection that its runner closed is still the run's until it has
// stopped. Its Tell is held in the token check when the runner drops it; the
// runner dials again, and the new connection gets no hello until that Tell
// has returned. It leaves Connected at once.
func TestReconnectWaitsForADroppedConnection(t *testing.T) {
	f := newFixture(t)
	inTell, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.gw.beforeTell = func() {
		once.Do(func() { close(inTell); <-release })
	}
	r1 := f.connect(t)
	eventually(t, "listed", func() bool { _, ok := f.gw.Connected()[pod.Run]; return ok })
	f.gw.Tell(pod.Run, turnMsg("tu_1"))
	<-inTell
	r1.c.CloseNow()
	eventually(t, "the dropped connection unlisted", func() bool { _, ok := f.gw.Connected()[pod.Run]; return !ok })
	r2 := f.open(t)
	hello := r2.first()
	none(t, "the new connection's hello", hello)
	close(release)
	if h := <-hello; h.err != nil || h.m.Type != runnerwire.TypeAck {
		t.Fatalf("hello %+v %v", h.m, h.err)
	}
}

// Review #40 r1: a connection waiting for the one it replaces does not ping
// yet. Nothing reads its pongs until the hello, so a ping would time out and
// drop it before it could work.
func TestNoPingBeforeTheHello(t *testing.T) {
	f := newFixture(t)
	f.gw.pingEvery, f.gw.pingTimeout = 20*time.Millisecond, 20*time.Millisecond
	h := &holding{Records: f.st, hold: make(chan struct{}), release: make(chan struct{})}
	f.gw.st = h
	r1 := f.connect(t)
	r1.send(msg(1, line(1, adapter.EvNote)))
	<-h.hold // r1's store is in flight
	r2 := f.open(t)
	hello := r2.first()
	none(t, "the new connection's hello", hello) // many ping periods
	close(h.release)
	if m := <-hello; m.err != nil || m.m.Type != runnerwire.TypeAck {
		t.Fatalf("hello %+v %v", m.m, m.err)
	}
}

// Review #40 r1 should-fix: a close handshake that has already begun does
// not hold the next connection. r1's store fails, so its handler closes with
// 1011 and waits for an answer that this peer, reading nothing, never sends.
// r2 replaces it meanwhile and gets its hello at once, not after the
// library's five seconds.
func TestReplacingCutsACloseInFlight(t *testing.T) {
	f := newFixture(t)
	f.gw.st = failing{f.st}
	r1 := f.open(t) // reads nothing: not the hello, not the close
	time.Sleep(100 * time.Millisecond)
	r1.send(msg(1, line(1, adapter.EvNote)))
	time.Sleep(200 * time.Millisecond) // the 1011 close is in flight
	start := time.Now()
	r2 := f.open(t)
	if h := <-r2.first(); h.err != nil || h.m.Type != runnerwire.TypeAck {
		t.Fatalf("hello %+v %v", h.m, h.err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the hello came %v after the replacement: the old close waited for its peer", d)
	}
}

// failing stores nothing: every batch with records fails.
type failing struct{ Records }

func (f failing) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, evs []domain.Event) (int64, error) {
	if len(evs) > 0 {
		return 0, errors.New("test: not now")
	}
	return f.Records.AppendAdapterEvents(ctx, agent, run, evs)
}

// plainWriter hides every method of the server's writer but these: it cannot
// hand over its connection.
type plainWriter struct{ http.ResponseWriter }

// unwrapping hides Hijack too, but leads to a writer that has it.
type unwrapping struct{ w http.ResponseWriter }

func (u unwrapping) Header() http.Header         { return u.w.Header() }
func (u unwrapping) Write(b []byte) (int, error) { return u.w.Write(b) }
func (u unwrapping) WriteHeader(code int)        { u.w.WriteHeader(code) }
func (u unwrapping) Unwrap() http.ResponseWriter { return u.w }

// Review #44 r2: behind a writer that cannot hand over its connection, the
// upgrade is refused (501), not answered with a 101 that leads nowhere. One
// that leads to a writer that can, through Unwrap, is upgraded.
func TestUpgradeNeedsAWriterThatHijacks(t *testing.T) {
	f := newFixture(t)
	wrap := func(w http.ResponseWriter) http.ResponseWriter { return plainWriter{w} }
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.gw.ServeHTTP(wrap(w), r) })
	c, resp, err := f.dial(t, http.Header{"Authorization": {"Bearer tok"}})
	if err == nil {
		c.CloseNow()
	}
	if err == nil || resp == nil || resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("a writer that cannot hijack: %v %v", resp, err)
	}
	wrap = func(w http.ResponseWriter) http.ResponseWriter { return unwrapping{w} }
	f.connect(t) // the hello comes
}
