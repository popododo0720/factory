package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/popododo0720/factory/proto/api"
)

var t0 = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

// turnRec is one record of turn tu_1 of ag_1, ms after t0, as the stream
// sends its data.
func turnRec(id int64, ms int, source, typ, payload string) string {
	extra := ""
	if source == "adapter" {
		extra = fmt.Sprintf(`"pod_run":"pr_1","seq":%d,`, id)
	}
	return fmt.Sprintf(`{"id":%d,"agent":"ag_1","turn":"tu_1","source":%q,%s"at":%q,"type":%q,"payload":%s}`,
		id, source, extra, t0.Add(time.Duration(ms)*time.Millisecond).Format(time.RFC3339Nano), typ, payload)
}

func done(outcome, text, errText string) string {
	return fmt.Sprintf(`{"state":{"type":"done","outcome":%q,"final_text":%q,"error":%q,"ended_at":"2026-11-30T00:00:05Z"}}`, outcome, text, errText)
}

// aTurn is the records of one turn, cli.md's example.
func aTurn(final string) []string {
	return []string{
		turnRec(1, 0, "server", "turn_input", `{"from":{"type":"user","device":"dv_1"},"session":"se_1","input":"hi"}`),
		turnRec(2, 1, "server", "turn_state", `{"state":{"type":"queued","reason":"pod_starting"}}`),
		turnRec(3, 312, "server", "turn_state", `{"state":{"type":"running","started_at":"2026-11-30T00:00:00.312Z"}}`),
		turnRec(4, 320, "adapter", "context", `{"model":"m1","tools":[{"name":"a"},{"name":"b"}]}`),
		turnRec(5, 321, "adapter", "step_start", `{"step":1}`),
		turnRec(6, 1121, "adapter", "tool_start", `{"step":1,"call_id":"c1","name":"bash"}`),
		turnRec(7, 1921, "adapter", "tool_end", `{"step":1,"call_id":"c1","result":"ok"}`),
		turnRec(8, 4521, "adapter", "step_end", `{"step":1,"usage":{"input":1200,"output":80,"cost_usd":0.0031}}`),
		turnRec(9, 4530, "adapter", "turn_end", `{"outcome":"completed","final_text":"4"}`),
		turnRec(10, 4531, "server", "turn_state", done("completed", final, "")),
	}
}

// dial is what one dial of the stream gets: records (data lines) and then
// the end of the stream, or a status and body instead.
type dial struct {
	records []string
	status  int
	body    string
}

// streamServer answers GET /api/v1/turns/tu_1/stream with dials, one after
// the other (the last again), and the routes of script; it keeps the
// Last-Event-ID of each dial.
func streamServer(t *testing.T, routes map[string]answer, dials ...dial) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ids []string
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/turns/tu_1/stream" {
			mu.Lock()
			d := dials[min(len(ids), len(dials)-1)]
			ids = append(ids, r.Header.Get("Last-Event-ID"))
			mu.Unlock()
			if d.status != 0 {
				w.WriteHeader(d.status)
				io.WriteString(w, d.body)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, ": hello\n\n")
			for _, data := range d.records {
				var head struct{ ID int64 }
				json.Unmarshal([]byte(data), &head)
				fmt.Fprintf(w, "event: record\nid: %d\ndata: %s\n\n", head.ID, data)
			}
			return
		}
		a, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			a = answer{http.StatusNotFound, `{"error":{"code":"not_found","message":"no such thing"}}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	}))
	t.Cleanup(hs.Close)
	return hs.URL, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), ids...) }
}

// fast shortens the waits between dials for one test.
func fast(t *testing.T) {
	first, most := streamFirstWait, streamMaxWait
	streamFirstWait, streamMaxWait = 10*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { streamFirstWait, streamMaxWait = first, most })
}

var askRoutes = map[string]answer{
	"GET /api/v1/agents/ag_1":        {200, agentJSON("ag_1", "lead", "m", "")},
	"POST /api/v1/agents/ag_1/turns": {201, turnJSON("tu_1", `{"type":"queued","reason":""}`)},
	"GET /api/v1/turns/tu_1":         {200, turnJSON("tu_1", stDone4)},
}

// stDone4 is the done state of aTurn("4").
const stDone4 = `{"type":"done","outcome":"completed","final_text":"4","error":"","ended_at":"2026-11-30T00:00:05Z"}`

// ask: stdout is final_text and a line break only; the records go to
// stderr, one line each, in cli.md's shape.
func TestAsk(t *testing.T) {
	srv, _ := streamServer(t, askRoutes, dial{records: aTurn("4")})
	code, out, errs := cli(t, connected(t, srv), "ask", "ag_1", "hi")
	if code != exitOK || out != "4\n" {
		t.Fatalf("exit %d, stdout %q; stderr:\n%s", code, out, errs)
	}
	want := `tu_1  lead (ag_1)  se_1
+0.000  input     user dv_1
+0.001  queued    pod_starting
+0.312  running
+0.320  context   m1  tools 2
+0.321  step 1
+1.121    tool c1  bash
+1.921    tool c1  end  0.800s
+4.521  step 1 end  4.200s  in 1200  out 80  $0.0031
+4.530  turn_end  completed
+4.531  done      completed
`
	if errs != want {
		t.Errorf("stderr:\n%s\nwant:\n%s", errs, want)
	}
}

// A stream that breaks is dialled again from the last record (Last-Event-ID):
// no record missing, none twice. Unavailable and a proxy's page in between
// are waited out, each told on stderr (rationale §9 E4: the server killed
// and started again mid-turn).
func TestAskWaitsForTheServer(t *testing.T) {
	fast(t)
	all := aTurn("4")
	srv, ids := streamServer(t, askRoutes,
		dial{records: all[:5]},
		dial{status: 503, body: `{"error":{"code":"unavailable","message":"starting"}}`},
		dial{status: 502, body: `<html>bad gateway</html>`},
		dial{records: all[5:7]},
		dial{records: all[7:]})
	code, out, errs := cli(t, connected(t, srv), "ask", "ag_1", "hi")
	if code != exitOK || out != "4\n" {
		t.Fatalf("exit %d, stdout %q; stderr:\n%s", code, out, errs)
	}
	if got := strings.Join(ids(), ","); got != ",5,5,5,7" {
		t.Errorf("Last-Event-ID of each dial: %s", got)
	}
	var lines int
	for _, l := range strings.Split(errs, "\n") {
		if strings.HasPrefix(l, "+") {
			lines++
		}
	}
	if lines != len(all) || strings.Count(errs, "again in") != 4 {
		t.Errorf("%d record lines for %d records; stderr:\n%s", lines, len(all), errs)
	}
}

// A turn that does not complete: 1, its outcome and error on stderr,
// nothing on stdout. --json prints the done Turn, also then.
func TestAskATurnThatFailed(t *testing.T) {
	recs := append(aTurn("")[:9], turnRec(10, 4531, "server", "turn_state", done("failed", "half", "pod gone")))
	srv, _ := streamServer(t, askRoutes, dial{records: recs})
	code, out, errs := cli(t, connected(t, srv), "ask", "ag_1", "hi")
	if code != exitNo || out != "" || !strings.Contains(errs, "factory: turn not completed: tu_1 failed: pod gone") {
		t.Errorf("exit %d, stdout %q; stderr:\n%s", code, out, errs)
	}
	routes := map[string]answer{}
	for k, v := range askRoutes {
		routes[k] = v
	}
	routes["GET /api/v1/turns/tu_1"] = answer{200, turnJSON("tu_1", `{"type":"done","outcome":"failed","final_text":"half","error":"pod gone","ended_at":"2026-11-30T00:00:05Z"}`)}
	srv, _ = streamServer(t, routes, dial{records: recs})
	code, out, _ = cli(t, connected(t, srv), "ask", "ag_1", "hi", "--json")
	var turn wire.Turn
	if strict(t, out, &turn); code != exitNo || turn.State.Outcome != "failed" {
		t.Errorf("--json: exit %d, %q", code, out)
	}
	srv, _ = streamServer(t, askRoutes, dial{records: aTurn("4")})
	if code, out, _ = cli(t, connected(t, srv), "ask", "ag_1", "hi", "--json"); code != exitOK || !strings.Contains(out, `"id":"tu_1"`) {
		t.Errorf("--json completed: exit %d, %q", code, out)
	}
}

// What the stream sends is taken only when it is the API's: a record of
// another turn, one sent twice, one that is not whole, a turn_state that
// is not whole: 4, and no second dial (it would get the same). An
// ErrorResponse ends it as any call: 404 is 1, unauthenticated 3.
func TestAskRefusesABadStream(t *testing.T) {
	fast(t)
	all := aTurn("4")
	for why, d := range map[string][]dial{
		"another turn":         {{records: []string{strings.Replace(all[0], `"turn":"tu_1"`, `"turn":"tu_2"`, 1)}}},
		"a record twice":       {{records: all[:3]}, {records: all[2:]}},
		"an id that goes back": {{records: []string{all[1], all[0]}}},
		"no at":                {{records: []string{strings.Replace(all[0], `"at":`, `"x":`, 1)}}},
		"an adapter's no seq":  {{records: []string{all[0], strings.Replace(all[3], `"seq":4,`, ``, 1)}}},
		"a done without error": {{records: []string{all[0], strings.Replace(all[9], `,"error":""`, ``, 1)}}},
		"a done with a reason": {{records: []string{all[0], strings.Replace(all[9], `"type":"done",`, `"type":"done","reason":null,`, 1)}}},
		"not UTF-8":            {{records: []string{strings.Replace(all[0], "hi", "h\xff", 1)}}},
		// review #75 r1
		"another agent":       {{records: []string{all[0], strings.Replace(all[1], `"agent":"ag_1"`, `"agent":"ag_2"`, 1)}}},
		"a payload not an {}": {{records: []string{all[0], strings.Replace(all[4], `{"step":1}`, `[]`, 1)}}},
		"a line too long":     {{records: []string{strings.Repeat("x", maxSSELine+1)}}},
		// Only the server writes a turn_state (review #75 r2, r3).
		"a turn_state from the adapter": {{records: []string{all[0], turnRec(2, 1, "adapter", "turn_state", done("completed", "the adapter's", ""))}}},
		"a turn_state derived":          {{records: []string{all[0], strings.Replace(all[9], `"source":"server"`, `"source":"derived"`, 1)}}},
		"a second done":                 {{records: append(append([]string{}, all...), turnRec(11, 4600, "server", "turn_state", done("completed", "5", "")))}},
		"an event too long":             {{records: []string{strings.Repeat("x", maxSSELine/2) + "\ndata: " + strings.Repeat("x", maxSSELine/2)}}},
	} {
		srv, ids := streamServer(t, askRoutes, d...)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // a stream dialled again and again ends
		code, out, errs := cliCtx(ctx, connected(t, srv), "ask", "ag_1", "hi")
		cancel()
		if code != exitNoAnswer || out != "" {
			t.Errorf("%s: exit %d, stdout %q; stderr:\n%s", why, code, out, errs)
		}
		if n := len(ids()); n != len(d) {
			t.Errorf("%s: %d dials, want %d", why, n, len(d))
		}
	}
	// --json: the done Turn's GET is the turn that was sent, done as its
	// stream said (review #75 r1).
	for why, got := range map[string]string{
		"another agent":      strings.Replace(turnJSON("tu_1", stDone4), `"agent":"ag_1"`, `"agent":"ag_2"`, 1),
		"another input":      strings.Replace(turnJSON("tu_1", stDone4), `"input":"hi"`, `"input":"ho"`, 1),
		"another session":    strings.Replace(turnJSON("tu_1", stDone4), `"session":"se_1"`, `"session":"se_2"`, 1),
		"another sender":     strings.Replace(turnJSON("tu_1", stDone4), `"dv_1"`, `"dv_2"`, 1),
		"another final_text": turnJSON("tu_1", strings.Replace(stDone4, `"final_text":"4"`, `"final_text":"5"`, 1)),
		"another outcome":    turnJSON("tu_1", strings.Replace(stDone4, `"completed"`, `"failed"`, 1)),
		"another ended_at":   turnJSON("tu_1", strings.Replace(stDone4, `05Z`, `06Z`, 1)),
		"not done":           turnJSON("tu_1", stRunning),
	} {
		routes := map[string]answer{}
		for k, v := range askRoutes {
			routes[k] = v
		}
		routes["GET /api/v1/turns/tu_1"] = answer{200, got}
		srv, _ := streamServer(t, routes, dial{records: all})
		if code, out, errs := cli(t, connected(t, srv), "ask", "ag_1", "hi", "--json"); code != exitNoAnswer || out != "" {
			t.Errorf("--json, %s: exit %d, stdout %q; stderr:\n%s", why, code, out, errs)
		}
	}
	for status, code := range map[string]int{
		`{"error":{"code":"not_found","message":"no such turn"}}`:         exitNo,
		`{"error":{"code":"unauthenticated","message":"device revoked"}}`: exitNotConnected,
	} {
		srv, _ := streamServer(t, askRoutes, dial{status: 404, body: status})
		if got, _, errs := cli(t, connected(t, srv), "ask", "ag_1", "hi"); got != code {
			t.Errorf("%s: exit %d, want %d; %s", status, got, code, errs)
		}
	}
}

// The POST is sent again, with the same key, while it gets no answer: one
// turn. When none of sendTries gets one: 4, and stderr names the key and
// the command that sends it again.
func TestAskSendsAgainWithTheSameKey(t *testing.T) {
	// The first may have made the turn, the others reached no server: the
	// key is still named (review #75 r1).
	var hs *httptest.Server
	hs = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			io.Copy(io.Discard, r.Body)
			hs.Listener.Close() // the next dials are refused
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return
		}
		a := askRoutes[r.Method+" "+r.URL.Path]
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	}))
	// The flags are given false: the again command has their values
	// (review #75 r2).
	p := connected(t, hs.URL)
	code, _, errs := cli(t, p, "ask", "ag_1", "hi", "--key", "k1", "--new=false", "--no-wait=false", "--json=false")
	hs.Close()
	if code != exitNoAnswer || !strings.Contains(errs, "server was not reached") ||
		!strings.HasSuffix(errs, "factory ask --key k1 --server "+hs.URL+" --token-hash "+tokenHash("tok")+" -- ag_1 hi\n") {
		t.Errorf("one lost, then unreached: exit %d; stderr:\n%s", code, errs)
	}
	// Another connection: 3, and what was given is not repeated (it may be
	// a secret); a --token-hash that is not a hash: 2, not repeated either
	// (review #75 r3).
	code, _, errs = cli(t, p, "ask", "--key", "k1", "--server", "http://me:pw-secret@elsewhere", "--", "ag_1", "hi")
	if code != exitNotConnected || strings.Contains(errs, "pw-secret") || !strings.Contains(errs, "("+hs.URL+", token "+tokenHash("tok")+") is not the one the turn was sent with") ||
		!strings.Contains(errs, "factory connect makes a new token") {
		t.Errorf("another server: exit %d; stderr:\n%s", code, errs)
	}
	for _, h := range []string{"tok-secret", strings.ToUpper(tokenHash("tok")), tokenHash("tok") + "0"} {
		if code, _, errs = cli(t, p, "ask", "--key", "k1", "--token-hash", h, "--", "ag_1", "hi"); code != exitUsage || strings.Contains(errs, h) {
			t.Errorf("--token-hash %s: exit %d; stderr:\n%s", h, code, errs)
		}
	}
	for _, lost := range []int{1, sendTries} {
		var mu sync.Mutex
		var keys []string
		srv, _ := streamServer(t, askRoutes, dial{records: aTurn("4")})
		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				var req wire.SendRequest
				json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				keys = append(keys, req.Key)
				n := len(keys)
				mu.Unlock()
				if n <= lost { // the answer is lost: the connection drops
					c, _, _ := w.(http.Hijacker).Hijack()
					c.Close()
					return
				}
			}
			resp, err := http.Get(srv + r.URL.Path) // the rest as srv answers
			if r.Method == "POST" {
				w.WriteHeader(201)
				io.WriteString(w, strings.Replace(askRoutes["POST /api/v1/agents/ag_1/turns"].body, `"input":"hi"`, `"input":"it's me"`, 1))
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
			w.WriteHeader(resp.StatusCode)
			io.Copy(w, resp.Body)
		}))
		code, out, errs := cli(t, connected(t, hs.URL), "ask", "ag_1", "it's me")
		hs.Close()
		if lost < sendTries {
			if code != exitOK || out != "4\n" || len(keys) != lost+1 || keys[0] != keys[lost] || len(keys[0]) != 32 {
				t.Errorf("lost %d: exit %d, %q; keys %q; stderr:\n%s", lost, code, out, keys, errs)
			}
			continue
		}
		want := fmt.Sprintf("factory ask --key %s --server %s --token-hash %s -- ag_1 'it'\\''s me'\n", keys[0], hs.URL, tokenHash("tok"))
		if code != exitNoAnswer || len(keys) != sendTries || keys[0] != keys[sendTries-1] || !strings.HasSuffix(errs, want) {
			t.Errorf("lost all: exit %d; keys %q; stderr:\n%s\nwant it to end %q", code, keys, errs, want)
		}
	}
}

// cancelOnSignal: a context that ends when the server says the moment has
// come (a value on seen), not after a while: under load the CLI may not
// have got there yet (F3: a cancel 200 ms after the start came while the
// agent was still being looked up, before the POST). Time is only the
// bound of the wait: a signal that never comes fails the test then, and
// the context ends so the command returns (review #129 r1: without it the
// test hung to the package's timeout). The test checks missed() after the
// command, since 130 and its hints come from that cancel too.
func cancelOnSignal(t *testing.T, seen <-chan struct{}) (ctx context.Context, missed func() bool) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var late atomic.Bool
	go func() {
		select {
		case <-seen:
		case <-ctx.Done():
		case <-time.After(signalBound):
			late.Store(true)
		}
		cancel()
	}()
	return ctx, late.Load
}

// signalBound: how long cancelOnSignal waits for the server's signal before
// the test fails.
const signalBound = 10 * time.Second

// tell tells cancelOnSignal, once; a second time is dropped.
func tell(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// Interrupted while it waits: 130, the turn goes on, and stderr says how
// to follow it and stop it.
func TestAskInterrupted(t *testing.T) {
	hold, streamed := make(chan struct{}), make(chan struct{}, 1)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/turns/tu_1/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: record\nid: 1\ndata: %s\n\n", aTurn("")[0])
			w.(http.Flusher).Flush()
			tell(streamed) // ask follows the turn: interrupted now, it goes on
			select {
			case <-hold:
			case <-r.Context().Done():
			}
			return
		}
		a := askRoutes[r.Method+" "+r.URL.Path]
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	}))
	defer hs.Close()
	defer close(hold)
	ctx, missed := cancelOnSignal(t, streamed)
	code, out, errs := cliCtx(ctx, connected(t, hs.URL), "ask", "ag_1", "hi")
	if missed() {
		t.Fatalf("the stream's first record was not flushed in %v (exit %d; stderr:\n%s)", signalBound, code, errs)
	}
	if code != exitInterrupted || out != "" || !strings.Contains(errs, "factory log tu_1") || !strings.Contains(errs, "factory abort tu_1") {
		t.Errorf("exit %d, stdout %q; stderr:\n%s", code, out, errs)
	}
}

// Interrupted while the POST is out: 130, and stderr names the key and the
// command that sends it again, as when the answer is lost (review #73 r1).
func TestAskInterruptedWhileSending(t *testing.T) {
	posted := make(chan struct{}, 1)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			io.Copy(io.Discard, r.Body)
			tell(posted) // the whole request is here and no answer has gone: "while sending"
			<-r.Context().Done()
			return
		}
		a := askRoutes[r.Method+" "+r.URL.Path]
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	}))
	defer hs.Close()
	ctx, missed := cancelOnSignal(t, posted)
	code, _, errs := cliCtx(ctx, connected(t, hs.URL), "ask", "ag_1", "hi", "--key", "k1")
	if missed() {
		t.Fatalf("the POST did not reach the server in %v (exit %d; stderr:\n%s)", signalBound, code, errs)
	}
	if code != exitInterrupted || !strings.HasSuffix(errs, "factory ask --key k1 --server "+hs.URL+" --token-hash "+tokenHash("tok")+" -- ag_1 hi\n") {
		t.Errorf("exit %d; stderr:\n%s", code, errs)
	}
	// The message from stdin: the again command reads it there too, and
	// stderr says so (review #75 r2).
	p := connected(t, hs.URL)
	p.stdin = strings.NewReader("line 1\nline 2\n")
	ctx, missed = cancelOnSignal(t, posted)
	code, _, errs = cliCtx(ctx, p, "ask", "ag_1", "-", "--key", "k1")
	if missed() {
		t.Fatalf("stdin: the POST did not reach the server in %v (exit %d; stderr:\n%s)", signalBound, code, errs)
	}
	if code != exitInterrupted || !strings.Contains(errs, "Give it the same message on stdin.") || !strings.HasSuffix(errs, " -- ag_1 -\n") {
		t.Errorf("stdin: exit %d; stderr:\n%s", code, errs)
	}
}

func TestAskArgs(t *testing.T) {
	srv, _ := streamServer(t, askRoutes, dial{records: aTurn("4")})
	p := connected(t, srv)
	for _, args := range [][]string{{"ask", "ag_1"}, {"ask", "ag_1", ""}, {"ask", "", "hi"}, {"ask", "ag_1", "hi", "--key", "bad key"},
		{"ask", "ag_1", "hi", "--key", ""}, {"ask", "ag_1", "h\xffi"}} {
		if code, _, errs := cli(t, p, args...); code != exitUsage {
			t.Errorf("%q: exit %d, %s", args, code, errs)
		}
	}
	p.stdin = strings.NewReader("hi")
	if code, out, errs := cli(t, p, "ask", "ag_1", "-", "--key", "k1", "--no-wait"); code != exitOK || out != "tu_1\n" {
		t.Errorf("stdin, --no-wait: exit %d, %q, %s", code, out, errs)
	}
	p.stdin = strings.NewReader("")
	if code, _, _ := cli(t, p, "ask", "ag_1", "-"); code != exitUsage {
		t.Errorf("an empty stdin: exit %d", code)
	}
}

// log: a line a record, the totals, a blank line and the answer; --json a
// Record a line, as the API sends it.
func TestLog(t *testing.T) {
	all := aTurn("4")
	srv, _ := streamServer(t, nil, dial{records: all})
	p := connected(t, srv)
	code, out, errs := cli(t, p, "log", "tu_1")
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, errs)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if n := len(lines); n != 1+len(all)+3 || lines[0] != "tu_1  ag_1  se_1" ||
		lines[n-3] != "steps 1  tool calls 1  in 1200  out 80  $0.0031  waited 0.321s  total 4.531s" || lines[n-2] != "" || lines[n-1] != "4" {
		t.Errorf("log:\n%s", out)
	}
	code, out, _ = cli(t, p, "log", "tu_1", "--json")
	jl := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != exitOK || len(jl) != len(all) {
		t.Fatalf("--json: exit %d, %d lines", code, len(jl))
	}
	for i, l := range jl {
		var r wire.Record
		if strict(t, l, &r); r.ID != int64(i+1) {
			t.Errorf("line %d is record %d", i, r.ID)
		}
	}
	recs := append(all[:9], turnRec(10, 4531, "server", "turn_state", done("failed", "", "pod gone")))
	srv, _ = streamServer(t, nil, dial{records: recs})
	if code, out, _ := cli(t, connected(t, srv), "log", "tu_1"); code != exitOK || !strings.HasSuffix(out, "\n\nerror: pod gone\n") {
		t.Errorf("a failed turn: exit %d\n%s", code, out)
	}
	for _, args := range [][]string{{"log"}, {"log", ""}, {"log", "a", "b"}} {
		do(t, p, exitUsage, args...)
	}
	// The turn's agent is its first record's: a record of another is 4,
	// in both modes (review #75 r1).
	other := append(append([]string{}, all[:3]...), strings.Replace(all[3], `"agent":"ag_1"`, `"agent":"ag_2"`, 1))
	srv, _ = streamServer(t, nil, dial{records: other})
	for _, args := range [][]string{{"log", "tu_1"}, {"log", "tu_1", "--json"}} {
		if code, out, errs := cli(t, connected(t, srv), args...); code != exitNoAnswer || strings.Contains(out, `"ag_2"`) {
			t.Errorf("%q, another agent: exit %d\n%s%s", args, code, out, errs)
		}
	}
	// A turn_state the server did not write is neither printed nor passed:
	// 4 (review #75 r3).
	derived := append(append([]string{}, all[:9]...), strings.Replace(all[9], `"source":"server"`, `"source":"derived"`, 1))
	srv, ids := streamServer(t, nil, dial{records: derived})
	if code, out, errs := cli(t, connected(t, srv), "log", "tu_1", "--json"); code != exitNoAnswer || strings.Contains(out, `"derived"`) || len(ids()) != 1 {
		t.Errorf("a derived turn_state: exit %d, %d dials\n%s%s", code, len(ids()), out, errs)
	}
	// --json passes a payload as stored: no HTML escaping (review #75 r1,
	// as #64 r4).
	stored := append(append([]string{}, all[:3]...), turnRec(4, 320, "adapter", "note", `{"kind":"x","detail":"<old>&"}`), all[9])
	srv, _ = streamServer(t, nil, dial{records: stored})
	if code, out, _ := cli(t, connected(t, srv), "log", "tu_1", "--json"); code != exitOK || !strings.Contains(out, `"detail":"<old>&"`) {
		t.Errorf("--json, <old>&: exit %d\n%s", code, out)
	}
}

// A record type the printer does not know, or a payload it cannot read,
// is its type alone; a control character in a value is quoted.
func TestPrinterUnknown(t *testing.T) {
	var b strings.Builder
	p := &printer{w: &b}
	for i, r := range []string{
		turnRec(1, 0, "server", "turn_input", `{"from":{"type":"user","device":"dv_1"},"session":"se_1","input":"hi"}`),
		turnRec(2, 10, "server", "something_new", `{}`),
		turnRec(3, 20, "adapter", "step_start", `"not an object"`),
		turnRec(4, 30, "adapter", "note", `{"kind":"retry","detail":"a\nb"}`),
	} {
		var x wire.Record
		if err := json.Unmarshal([]byte(r), &x); err != nil {
			t.Fatal(i, err)
		}
		p.record(x)
	}
	want := "tu_1  ag_1  se_1\n+0.000  input     user dv_1\n+0.010  something_new\n+0.020  step_start\n+0.030  note      retry  " + strconv.Quote("a\nb") + "\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

// The command stderr gives when the answers are lost sends the same turn
// again on a real server: one turn, though a second agent took the name
// meanwhile, the message starting with "-", --no-wait and --json kept.
// On another connection (another server, another device) it is 3 and
// sends nothing (review #75 r1).
func TestAskAgainReachesTheTurn(t *testing.T) {
	s := newServer(t)
	p := paired(t, s)
	do(t, p, exitOK, "agent", "create", "lead", "--harness", "pi", "--model", "m")
	var lose atomic.Bool
	lose.Store(true)
	var mu sync.Mutex
	var made []string // the turns the server answered each POST with
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, s.url+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/turns") {
			var turn wire.Turn
			json.Unmarshal(body, &turn)
			mu.Lock()
			made = append(made, turn.ID)
			mu.Unlock()
			if lose.Load() { // stored, and the answer lost
				c, _, _ := w.(http.Hijacker).Hijack()
				c.Close()
				return
			}
		}
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		w.Write(body)
	}))
	defer proxy.Close()
	c := mustConn(t, p)
	c.Server = proxy.URL
	if err := saveConn(p.env, c); err != nil {
		t.Fatal(err)
	}
	const msg = "-1 + 1 is?"
	_, errs := do(t, p, exitNoAnswer, "ask", "lead", "--no-wait", "--json", "--", msg)
	lines := strings.Split(strings.TrimSuffix(errs, "\n"), "\n")
	cmd, ok := strings.CutPrefix(lines[len(lines)-1], "factory:   ")
	if !ok {
		t.Fatalf("no command on stderr:\n%s", errs)
	}
	// The words a POSIX shell makes of it.
	words, err := exec.Command("sh", "-c", `factory() { printf '%s\0' "$@"; }; `+cmd).Output()
	if err != nil {
		t.Fatal(cmd, err)
	}
	args := strings.Split(strings.TrimSuffix(string(words), "\x00"), "\x00")

	lead := agents(t, p)["lead"].ID
	do(t, p, exitOK, "agent", "create", "lead", "--parent", lead, "--harness", "pi", "--model", "m") // the name is two agents' now
	if code, _, errs := cli(t, p, "ask", "lead", "hi", "--no-wait"); code != exitNo {
		t.Fatalf("lead is not two agents' name: exit %d, %s", code, errs)
	}
	// Another connection: another server; another device's token, saved
	// with this device's id or given in FACTORY_TOKEN, which has no device
	// to compare (review #75 r2).
	other := mustConn(t, paired(t, s)).Token
	viaEnv := func(server, token string) *testProc {
		q := testEnv(t)
		q.vars["FACTORY_SERVER_URL"], q.vars["FACTORY_TOKEN"] = server, token
		return q
	}
	for why, q := range map[string]*testProc{
		"another server":                  connectedAs(t, conn{Server: s.url, Token: c.Token, Device: c.Device}),
		"another device's token":          connectedAs(t, conn{Server: proxy.URL, Token: other, Device: c.Device}),
		"another device's token, env var": viaEnv(proxy.URL, other),
	} {
		mu.Lock()
		before := len(made)
		mu.Unlock()
		if code, out, errs := cli(t, q, args...); code != exitNotConnected || out != "" || !strings.Contains(errs, "is not the one the turn was sent with") {
			t.Errorf("%s: exit %d, %q, %s", why, code, out, errs)
		}
		if mu.Lock(); len(made) != before {
			t.Errorf("%s: a POST was sent", why)
		}
		mu.Unlock()
	}

	lose.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // without --no-wait it would wait: no runner
	defer cancel()
	code, out, errs := cliCtx(ctx, viaEnv(proxy.URL, c.Token), args...) // this token, given in FACTORY_TOKEN
	if code != exitOK {
		t.Fatalf("again: exit %d; %s", code, errs)
	}
	var turn wire.Turn
	strict(t, out, &turn)
	mu.Lock()
	defer mu.Unlock()
	if turn.Input != msg || turn.Agent != lead || len(made) != sendTries+1 || turn.ID == "" {
		t.Fatalf("again: %+v; the server made %q", turn, made)
	}
	for _, id := range made {
		if id != turn.ID {
			t.Errorf("the server made %q, again got %s", made, turn.ID)
		}
	}
}
