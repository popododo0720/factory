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
	st  *store.Store
	gw  *Gateway
	srv *httptest.Server
}

// newFixture serves a gateway on a real store. The one valid token is "tok".
func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	seed(t, st)
	auth := func(_ context.Context, bearer string) (Pod, error) {
		if bearer != "tok" {
			return Pod{}, errors.New("unknown token")
		}
		return pod, nil
	}
	f := &fixture{st: st, gw: New(st, auth)}
	f.srv = httptest.NewServer(f.gw)
	t.Cleanup(func() { f.srv.Close(); st.Close() })
	return f
}

func (f *fixture) dial(t *testing.T, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.srv.URL, "http"), &websocket.DialOptions{HTTPHeader: header})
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
	c, _, err := f.dial(t, http.Header{"Authorization": {"Bearer tok"}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(1 << 20)
	t.Cleanup(func() { c.CloseNow() })
	r := &runner{t: t, c: c}
	m, err := r.next()
	if err != nil || m.Type != runnerwire.TypeAck {
		t.Fatalf("want the hello, got %+v %v", m, err)
	}
	r.hello = m
	return r
}

func line(seq int64, typ string) json.RawMessage {
	if typ == adapter.EvDelta {
		return json.RawMessage(fmt.Sprintf(`{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x%d"}`, seq))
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
// than an adapter line may be closes the connection with 1009.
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
	r.send(runnerwire.FromRunner{PodRun: strings.Repeat("p", 100), Seq: 1, At: t0, Event: ev})
	r.closed(websocket.StatusPolicyViolation) // read whole, then refused for its pod run, with a reason
	r = f.connect(t)
	r.send(runnerwire.FromRunner{PodRun: strings.Repeat("é", 100), Seq: 1, At: t0, Event: ev})
	r.closed(websocket.StatusPolicyViolation)
	r = f.connect(t)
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

// What record refuses closes the connection and stores nothing; a seq gap too.
func TestRefusedMessagesCloseAndStoreNothing(t *testing.T) {
	for name, c := range map[string]struct {
		m    runnerwire.FromRunner
		code websocket.StatusCode
	}{
		"other pod run": {runnerwire.FromRunner{PodRun: "pr_8", Seq: 1, At: t0, Event: line(1, adapter.EvNote)}, websocket.StatusPolicyViolation},
		"gap":           {msg(2, line(2, adapter.EvNote)), websocket.StatusInternalError},
		"not an object": {msg(1, json.RawMessage(`[1]`)), websocket.StatusPolicyViolation},
		"time too late": {runnerwire.FromRunner{PodRun: string(pod.Run), Seq: 1, At: time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC), Event: line(1, adapter.EvNote)}, websocket.StatusInternalError},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r := f.connect(t)
			r.send(c.m)
			r.closed(c.code)
			if n := len(f.records(t)); n != 0 {
				t.Errorf("%d records", n)
			}
		})
	}
	f := newFixture(t)
	r := f.connect(t)
	if err := r.c.Write(context.Background(), websocket.MessageBinary, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	r.closed(websocket.StatusUnsupportedData)
	r = f.connect(t)
	r.c.Write(context.Background(), websocket.MessageText, []byte(`{"seq":`))
	r.closed(websocket.StatusPolicyViolation)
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
		{"every other field kept, known or not, zero or not",
			ok(3, `{"type":"tool_end","turn_id":"tu_1","call_id":"c1","is_error":false,"result":{"n":1.50,"e":1e3,"s":"<a&b>"},"future":null,"input":0}`),
			false, `{"call_id":"c1","future":null,"input":0,"is_error":false,"result":{"n":1.50,"e":1e3,"s":"<a&b>"}}`},
		{"context with an empty prompt", ok(1, `{"type":"context","turn_id":"tu_1","system_prompt":"","tools":[]}`), false, `{"system_prompt":"","tools":[]}`},
		{"turn_end", ok(9, `{"type":"turn_end","turn_id":"t.41_a-b","outcome":"completed"}`), false, `{"outcome":"completed"}`},
		{"delta", ok(0, `{"type":"delta","turn_id":"tu_1","step":1,"text":"x"}`), true, ""},
		{"other pod run", runnerwire.FromRunner{PodRun: "pr_8", Seq: 1, At: t0, Event: json.RawMessage(`{"type":"note","turn_id":"tu_1"}`)}, false, ""},
		{"no pod run", runnerwire.FromRunner{Seq: 1, At: t0, Event: json.RawMessage(`{"type":"note","turn_id":"tu_1"}`)}, false, ""},
		{"no event", ok(1, ``), false, ""},
		{"event null", ok(1, `null`), false, ""},
		{"event an array", ok(1, `[{"type":"note","turn_id":"tu_1"}]`), false, ""},
		{"event a string", ok(1, `"note"`), false, ""},
		{"no type", ok(1, `{"turn_id":"tu_1"}`), false, ""},
		{"type not a string", ok(1, `{"type":1,"turn_id":"tu_1"}`), false, ""},
		{"type null", ok(1, `{"type":null,"turn_id":"tu_1"}`), false, ""},
		{"no turn_id", ok(1, `{"type":"note"}`), false, ""},
		{"turn_id null", ok(1, `{"type":"note","turn_id":null}`), false, ""},
		{"turn_id not an id", ok(1, `{"type":"note","turn_id":"../x"}`), false, ""},
		{"turn_id too long", ok(1, `{"type":"note","turn_id":"`+strings.Repeat("a", adapter.MaxIDLen+1)+`"}`), false, ""},
		{"ready", ok(1, `{"type":"ready","turn_id":"tu_1","protocol":1}`), false, ""},
		{"unknown type", ok(1, `{"type":"turn","turn_id":"tu_1"}`), false, ""},
		{"delta with a seq", ok(4, `{"type":"delta","turn_id":"tu_1"}`), false, ""},
		{"record without a seq", ok(0, `{"type":"note","turn_id":"tu_1"}`), false, ""},
		{"negative seq", ok(-1, `{"type":"note","turn_id":"tu_1"}`), false, ""},
		{"negative seq, delta", ok(-1, `{"type":"delta","turn_id":"tu_1"}`), false, ""},
		{"type twice", ok(1, `{"type":"delta","type":"note","turn_id":"tu_1"}`), false, ""},
		{"turn_id twice", ok(1, `{"type":"note","turn_id":"tu_1","turn_id":"tu_2"}`), false, ""},
		{"no time", runnerwire.FromRunner{PodRun: string(pod.Run), Seq: 1, Event: json.RawMessage(`{"type":"note","turn_id":"tu_1"}`)}, false, ""},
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
	const ev = `{"type":"note","turn_id":"tu_1"}`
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
		"seq null":         `{"pod_run":"pr_9","seq":null,"at":"2026-11-25T08:00:00Z","event":{"type":"delta","turn_id":"tu_1"}}`,
		"at null":          `{"pod_run":"pr_9","seq":0,"at":null,"event":{"type":"delta","turn_id":"tu_1"}}`,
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
		"two seqs":         `{"pod_run":"pr_9","seq":2,"seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"note","turn_id":"tu_1"}}`,
		"two types":        `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"delta","type":"note","turn_id":"tu_1"}}`,
		"two turns":        `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"note","turn_id":"tu_2","turn_id":"tu_1"}}`,
		"two other fields": `{"pod_run":"pr_9","seq":1,"at":"2026-11-25T08:00:00Z","event":{"type":"note","turn_id":"tu_1","text":"a","text":"b"}}`,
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
// however long it is quiet.
func TestUnansweredPingDropsTheConnection(t *testing.T) {
	f := newFixture(t)
	f.gw.pingEvery, f.gw.pingTimeout = 20*time.Millisecond, 20*time.Millisecond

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
	time.Sleep(200 * time.Millisecond) // ten pings
	live.send(msg(2, line(2, adapter.EvNote)))
	if a, b := <-acks, <-acks; a != 1 || b != 2 {
		t.Errorf("acks %d %d from a quiet runner that answers pings", a, b)
	}

	dead := f.connect(t) // never reads, so never answers
	time.Sleep(200 * time.Millisecond)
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
