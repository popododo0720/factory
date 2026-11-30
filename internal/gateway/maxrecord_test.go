package gateway

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/proto/adapter"
	wire "github.com/popododo0720/factory/proto/api"
)

// grows is the most bytes of JSON the server writes, stored and then sent,
// for one byte of an adapter line: U+2028 (three bytes) is written as
// \u2028 (six), which encoding/json does even without escaping for HTML.
const grows = 2

// sendRaw sends one record of the runner with ev as it is: json.Marshal
// would escape U+2028 already here, and the line would not fit the read
// limit.
func (r *runner) sendRaw(seq int64, ev string) {
	r.t.Helper()
	m := fmt.Sprintf(`{"pod_run":%q,"seq":%d,"at":"2026-11-25T08:00:00Z","event":%s}`, pod.Run, seq, ev)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.c.Write(ctx, websocket.MessageText, []byte(m)); err != nil {
		r.t.Fatal(err)
	}
}

// apiOn is a real API on st and a device token for it.
func apiOn(t *testing.T, st *store.Store) (url, token string) {
	t.Helper()
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}}, nil, nil)
	hs := httptest.NewServer(api.NewHandler(svc, ""))
	t.Cleanup(hs.Close)
	pr, err := svc.NewLocalPairing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var paired wire.Paired
	do(t, "POST", hs.URL+"/api/v1/pair", `{"code":"`+pr.Code+`","name":"laptop"}`, "", http.StatusCreated, &paired)
	return hs.URL, paired.Token
}

// recordsOf reads GET /api/v1/records?types=typ, every page, through a
// real API on st, and gives each record as the JSON it was sent as.
func recordsOf(t *testing.T, st *store.Store, typ string) []json.RawMessage {
	t.Helper()
	url, token := apiOn(t, st)
	var recs []json.RawMessage
	for after := int64(0); ; {
		var page struct {
			Records []json.RawMessage
			Next    int64
			End     bool
		}
		do(t, "GET", fmt.Sprintf("%s/api/v1/records?types=%s&after=%d", url, typ, after), "", token, http.StatusOK, &page)
		recs = append(recs, page.Records...)
		if page.End {
			return recs
		}
		after = page.Next
	}
}

// Rationale 4-6: the server writes no record as JSON larger than
// api.MaxRecordBytes. The largest is an adapter line of adapter.MaxLineBytes
// all U+2028, through the real gateway, store and GET /records: at most
// grows bytes for each of the line's, and grows times MaxLineBytes, with
// the record's other fields, is within MaxRecordBytes. Raising
// MaxLineBytes, or writing JSON larger, breaks this.
func TestTheLargestRecordFitsMaxRecordBytes(t *testing.T) {
	const fields = 1 << 10 // id, agent, turn, source, pod_run, seq, at, type
	if grows*adapter.MaxLineBytes+fields > wire.MaxRecordBytes {
		t.Fatalf("a line of %d bytes may take %d, over MaxRecordBytes %d", adapter.MaxLineBytes, grows*adapter.MaxLineBytes+fields, wire.MaxRecordBytes)
	}
	f := newFixture(t)
	r := f.connect(t)
	// U+2028 grows the most; "<" grew six times while the server escaped for
	// HTML.
	for i, c := range []string{"\u2028", "<"} {
		head := fmt.Sprintf(`{"type":"tool_end","turn_id":"tu_1","call_id":"c%d","result":"`, i)
		ev := head + strings.Repeat(c, (adapter.MaxLineBytes-len(head)-2)/len(c)) + `"}`
		r.sendRaw(int64(i+1), ev)
		if r.ack() != int64(i+1) {
			t.Fatal("not acked")
		}
		recs := recordsOf(t, f.st, "tool_end")
		if len(recs) != i+1 {
			t.Fatalf("%d tool_end", len(recs))
		}
		if n := len(recs[i]); n > grows*len(ev)+fields || n > wire.MaxRecordBytes {
			t.Errorf("%q: a record of %d bytes from a line of %d", c, n, len(ev))
		} else {
			t.Logf("%q: %d bytes from a line of %d: %.4f a byte", c, n, len(ev), float64(n)/float64(len(ev)))
		}
	}
	// The server's own record of the most of an adapter line: the turn_state
	// that copies a turn_end's final text.
	head := `{"type":"turn_end","turn_id":"tu_1","outcome":"completed","final_text":"`
	ev := head + strings.Repeat("\u2028", (adapter.MaxLineBytes-len(head)-2)/3) + `"}`
	r.sendRaw(3, ev)
	if r.ack() != 3 {
		t.Fatal("turn_end not acked")
	}
	recs := recordsOf(t, f.st, "turn_state")
	n := len(recs[len(recs)-1])
	if n > grows*len(ev)+fields || n > wire.MaxRecordBytes {
		t.Errorf("turn_state: a record of %d bytes from a line of %d", n, len(ev))
	} else {
		t.Logf("turn_state: %d bytes from a line of %d", n, len(ev))
	}
}

// Review #73 r1: a Turn answer (GET /turns/{id}, abort) is at most
// api.MaxTurnBytes, and the CLI reads one that large. The largest done
// state is a turn_end of adapter.MaxLineBytes all U+2028 in final_text,
// through the real gateway and store; the CLI's abort of that turn, run as
// a process against the real API, takes it in both modes. A Turn answer
// was read up to the 16 MiB of other answers, and this one is 32 MiB.
func TestTheLargestTurnFitsMaxTurnBytes(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	head := `{"type":"turn_end","turn_id":"tu_1","outcome":"completed","final_text":"`
	n := (adapter.MaxLineBytes - len(head) - 2) / 3
	r.sendRaw(1, head+strings.Repeat("\u2028", n)+`"}`)
	if r.ack() != 1 {
		t.Fatal("turn_end not acked")
	}
	url, token := apiOn(t, f.st)
	req, _ := http.NewRequest("GET", url+"/api/v1/turns/tu_1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || len(raw) > wire.MaxTurnBytes || len(raw) < 32<<20 {
		t.Fatalf("GET /turns/tu_1: %s, %d bytes (MaxTurnBytes %d), %v", resp.Status, len(raw), wire.MaxTurnBytes, err)
	}
	t.Logf("the Turn is %d bytes", len(raw))
	bin := filepath.Join(t.TempDir(), "factory")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/factory").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"abort", "tu_1"}, {"abort", "tu_1", "--json"}} {
		cmd := exec.Command(bin, args...)
		cmd.Env = []string{"FACTORY_SERVER_URL=" + url, "FACTORY_TOKEN=" + token}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, stderr.String())
		}
		if len(args) == 2 {
			if string(out) != "tu_1 already done (completed)\n" {
				t.Errorf("%v: %q", args, out)
			}
			continue
		}
		var turn wire.Turn
		if err := json.Unmarshal(out, &turn); err != nil || turn.State.FinalText == nil || len([]rune(*turn.State.FinalText)) != n {
			t.Errorf("%v: %d bytes, %v", args, len(out), err)
		}
	}
}

// Rationale 4-6 (b): a context_change between the two snapshots that grow
// the most, names of control characters (one byte of a name is six of
// JSON) all different on each side, through the real gateway, store and
// GET /records, is at most 300 KiB: it lists names up to a size and counts
// the rest, so it is never a page alone and never near MaxRecordBytes.
// The bound keeps context_from and context_to (rationale 4-8, D2b).
func TestTheLargestContextChange(t *testing.T) {
	var names []string
	for i := 1; i < 0x20; i++ {
		names = append(names, string(rune(i)))
		for j := 1; j < 0x20; j++ {
			names = append(names, string([]rune{rune(i), rune(j)}))
			for k := 1; k < 0x20; k++ {
				names = append(names, string([]rune{rune(i), rune(j), rune(k)}))
			}
		}
	}
	line := func(model, prefix string) string {
		tools := make([]map[string]string, len(names))
		for i, n := range names {
			tools[i] = map[string]string{"name": prefix + n}
		}
		b, _ := json.Marshal(map[string]any{"type": "context", "turn_id": "tu_1", "model": model, "system_prompt": prefix, "tools": tools})
		return string(b)
	}
	f := newFixture(t)
	r := f.connect(t)
	r.sendRaw(1, line(strings.Repeat("\x01", 256), ""))
	r.sendRaw(2, line(strings.Repeat("\x02", 256), "\x7f"))
	if r.ack() != 1 || r.ack() != 2 {
		t.Fatal("not acked")
	}
	recs := recordsOf(t, f.st, wire.RecordContextChange)
	if len(recs) != 1 {
		t.Fatalf("%d context_change", len(recs))
	}
	var c struct {
		ID      int64
		Payload wire.ContextChangePayload
	}
	if err := json.Unmarshal(recs[0], &c); err != nil || c.Payload.ToolsAddedOmitted == 0 || c.Payload.ToolsRemovedOmitted == 0 || c.Payload.ModelTo == "" {
		t.Fatalf("%v: %+v", err, c.Payload.ToolsAddedOmitted)
	}
	if c.Payload.ContextTo != c.ID-1 || c.Payload.ContextFrom < 1 || c.Payload.ContextFrom >= c.Payload.ContextTo {
		t.Errorf("record %d: context_from %d, context_to %d", c.ID, c.Payload.ContextFrom, c.Payload.ContextTo)
	}
	if n := len(recs[0]); n > 300<<10 {
		t.Errorf("a context_change of %d bytes", n)
	} else {
		t.Logf("a context_change of %d bytes: %d and %d names listed, %d and %d counted", n,
			len(c.Payload.ToolsAdded), len(c.Payload.ToolsRemoved), c.Payload.ToolsAddedOmitted, c.Payload.ToolsRemovedOmitted)
	}
}

// Review #66 r1: a context_change stored before the bound, by an earlier
// factoryd (every tool name of two snapshots, written with HTML escaping:
// 37,748,807 bytes for two lists of 3 MiB of "<"), is sent bounded, within
// 300 KiB and without HTML escaping, and the record after it is read too. Records are append-only, so
// the bound is applied on the way out (towire.Record). It had no
// context_from or context_to and is sent without them.
func TestAContextChangeStoredBeforeTheBound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "factory.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	seed(t, st)
	names := func(c string) []string {
		var ns []string
		for i := range 3 {
			ns = append(ns, fmt.Sprintf("%d", i)+strings.Repeat(c, 1<<20))
		}
		return ns
	}
	old, _ := json.Marshal(wire.ContextChangePayload{ToolsAdded: append(names("<"), "<x>"), ToolsRemoved: names(">"),
		ModelFrom: strings.Repeat("a", 1000), ModelTo: "m2"}) // as factoryd wrote it before: json.Marshal
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, r := range []struct{ typ, payload string }{{wire.RecordContextChange, string(old)}, {"note_after", `{"a":"<"}`}} {
		src := "derived"
		if r.typ != wire.RecordContextChange {
			src = "server"
		}
		if _, err := db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', 'tu_1', ?, 1, ?, ?)`, src, r.typ, []byte(r.payload)); err != nil {
			t.Fatal(err)
		}
	}
	recs := recordsOf(t, st, wire.RecordContextChange+",note_after")
	if len(recs) != 2 || !strings.Contains(string(recs[1]), `"note_after"`) {
		t.Fatalf("%d records", len(recs))
	}
	var c struct{ Payload wire.ContextChangePayload }
	if err := json.Unmarshal(recs[0], &c); err != nil || len(recs[0]) > 300<<10 ||
		c.Payload.ToolsAddedOmitted+len(c.Payload.ToolsAdded) != 4 || !strings.Contains(string(recs[0]), `"<x>"`) || c.Payload.ToolsRemovedOmitted+len(c.Payload.ToolsRemoved) != 3 ||
		!c.Payload.ModelOmitted || c.Payload.ModelFrom != "" || strings.Contains(string(recs[0]), `"context_from"`) || strings.Contains(string(recs[0]), `"context_to"`) {
		t.Errorf("stored %d bytes, sent %d: %+v %v %.300s", len(old), len(recs[0]), c.Payload.ToolsAddedOmitted, err, recs[0])
	} else {
		t.Logf("stored %d bytes, sent %d", len(old), len(recs[0]))
	}
}

// Review #66 r2: a turn_state an earlier factoryd stored escaped for HTML
// (a final text of 7 MiB of "<": 44 MB) goes out unescaped, the same text
// within api.MaxRecordBytes, over GET /records and Follow, and so does the
// record after it.
func TestATurnStateStoredEscaped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "factory.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	seed(t, st)
	text := strings.Repeat("<", 7<<20)
	old, _ := json.Marshal(wire.TurnStatePayload{State: wire.TurnState{Type: "done", Outcome: "completed", FinalText: &text}}) // as factoryd wrote it before
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var before int64 // seed's records come first
	if err := db.QueryRow(`SELECT max(id) FROM events`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]string{{"turn_state", string(old)}, {"note_after", `{"a":"x"}`}} {
		if _, err := db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', 'tu_1', 'server', 1, ?, ?)`, r[0], []byte(r[1])); err != nil {
			t.Fatal(err)
		}
	}
	check := func(how string, all []json.RawMessage) {
		t.Helper()
		var recs []json.RawMessage
		for _, raw := range all {
			var r struct{ ID int64 }
			if json.Unmarshal(raw, &r) == nil && r.ID > before {
				recs = append(recs, raw)
			}
		}
		var r struct{ Payload wire.TurnStatePayload }
		if len(recs) != 2 || json.Unmarshal(recs[0], &r) != nil || r.Payload.State.FinalText == nil || *r.Payload.State.FinalText != text || len(recs[0]) > wire.MaxRecordBytes ||
			!strings.Contains(string(recs[1]), `"note_after"`) {
			t.Errorf("%s: %d records, the first %d bytes (stored %d)", how, len(recs), len(recs[0]), len(old))
		} else {
			t.Logf("%s: stored %d bytes, sent %d", how, len(old), len(recs[0]))
		}
	}
	check("GET /records", recordsOf(t, st, "turn_state,note_after"))
	check("Follow", follow(t, st, "turn_state,note_after", len(recordsOf(t, st, "turn_state,note_after"))))
}

// follow reads n records of GET /api/v1/follow?types=… from the first.
func follow(t *testing.T, st *store.Store, types string, n int) []json.RawMessage {
	t.Helper()
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}}, nil, nil)
	hs := httptest.NewServer(api.NewHandler(svc, ""))
	t.Cleanup(hs.Close)
	pr, _ := svc.NewLocalPairing(context.Background())
	var paired wire.Paired
	do(t, "POST", hs.URL+"/api/v1/pair", `{"code":"`+pr.Code+`","name":"phone"}`, "", http.StatusCreated, &paired)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", hs.URL+"/api/v1/follow?types="+types, nil)
	req.Header.Set("Authorization", "Bearer "+paired.Token)
	req.Header.Set("Last-Event-ID", "0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, wire.MaxRecordBytes+1<<20)
	var recs []json.RawMessage
	for len(recs) < n && sc.Scan() {
		if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			recs = append(recs, json.RawMessage(d))
		}
	}
	return recs
}

func do(t *testing.T, method, url, body, token string, want int, out any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s %s: %s", method, url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}
