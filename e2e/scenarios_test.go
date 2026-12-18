//go:build unix

package e2e

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	wire "github.com/popododo0720/factory/proto/api"
)

// One turn of the fake adapter, as Stream gives it.
const oneTurn = "turn_input turn_state turn_state context step_start tool_start tool_end step_end step_start step_end turn_end turn_state"

// settled drops the second wait a turn may have, queued for pod_starting
// while its runner connects.
func settled(t *testing.T, recs []wire.Record) []wire.Record {
	t.Helper()
	if len(recs) > 3 && recs[2].Type == wire.RecordTurnState && state(t, recs[2]).Type == wire.TurnQueued {
		if r := state(t, recs[2]).Reason; r == nil || *r != "pod_starting" {
			t.Errorf("second wait %+v", state(t, recs[2]))
		}
		return append(recs[:2:2], recs[3:]...)
	}
	return recs
}

func state(t *testing.T, r wire.Record) wire.TurnState {
	t.Helper()
	var p wire.TurnStatePayload
	if r.Type != wire.RecordTurnState || json.Unmarshal(r.Payload, &p) != nil {
		t.Fatalf("not a turn_state: %+v", r)
	}
	return p.State
}

func finalText(t wire.Turn) string {
	if t.State.FinalText == nil {
		return ""
	}
	return *t.State.FinalText
}

func errText(t wire.Turn) string {
	if t.State.Error == nil {
		return ""
	}
	return *t.State.Error
}

// startedAt is when the turn ran, from its turn_state running record (a done
// turn's state has only its end).
func startedAt(t *testing.T, c *client, turn string) time.Time {
	t.Helper()
	for _, r := range c.stream(turn).all() {
		if r.Type == wire.RecordTurnState {
			if st := state(t, r); st.Type == wire.TurnRunning {
				return *st.StartedAt
			}
		}
	}
	t.Fatalf("turn %s never ran", turn)
	return time.Time{}
}

func ids(recs []wire.Record) []int64 {
	var out []int64
	for _, r := range recs {
		out = append(out, r.ID)
	}
	return out
}

func find(recs []wire.Record, typ string, nth int) wire.Record {
	for _, r := range recs {
		if r.Type == typ {
			if nth == 0 {
				return r
			}
			nth--
		}
	}
	return wire.Record{}
}

// E1: an answer streams. The records come in order, turn_end and the done
// turn_state are one commit, the stream closes after done, and the records
// arrive as they happen, not all at the end: the adapter holds the turn
// after step 1 until the stream has brought that step_end.
func TestE1AskStreams(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	hold := filepath.Join(t.TempDir(), "release")
	w.runner(ag, "-hold", hold)
	t1 := a.send(ag, "code word is plum", "k1")
	if t1.State.Type != wire.TurnQueued {
		t.Errorf("sent: %+v", t1.State)
	}
	s := a.stream(t1.ID)
	var recs []wire.Record
	for len(recs) == 0 || recs[len(recs)-1].Type != "step_end" {
		recs = append(recs, s.next()) // "no record": not streamed
	}
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recs = append(recs, s.all()...)
	recs = settled(t, recs)
	if got := types(recs); got != oneTurn {
		t.Fatalf("records %s", got)
	}
	n := len(recs)
	if st := []string{state(t, recs[1]).Type, state(t, recs[2]).Type, state(t, recs[n-1]).Type}; strings.Join(st, " ") != "queued running done" {
		t.Errorf("states %v", st)
	}
	if recs[n-1].ID != recs[n-2].ID+1 {
		t.Errorf("turn_state done is not right after turn_end: %v", ids(recs[n-2:]))
	}
	got := a.turn(t1.ID)
	var end struct{ Outcome, FinalText string }
	json.Unmarshal(recs[n-2].Payload, &struct {
		Outcome   *string `json:"outcome"`
		FinalText *string `json:"final_text"`
	}{&end.Outcome, &end.FinalText})
	if got.State.Outcome != "completed" || finalText(got) != end.FinalText || end.FinalText == "" {
		t.Errorf("turn %+v, turn_end %+v", got.State, end)
	}
}

// E2: a second message continues the conversation; a new session does not.
// The second turn runs after the first is done.
func TestE2Conversation(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	w.runner(ag)
	t1 := a.waitDone(a.send(ag, "code word is plum", "").ID)
	t2 := a.waitDone(a.send(ag, "what was it?", "").ID)
	t3 := a.waitDone(a.send(ag, "anything?", "", "new").ID)
	if t2.Session != t1.Session || !strings.Contains(finalText(t2), "code word is plum") {
		t.Errorf("t2 %s %q", t2.Session, finalText(t2))
	}
	if t3.Session == t1.Session || strings.Contains(finalText(t3), "plum") {
		t.Errorf("t3 %s %q", t3.Session, finalText(t3))
	}
	if started := startedAt(t, a, t2.ID); started.Before(*t1.State.EndedAt) {
		t.Errorf("t2 started %v before t1 ended %v", started, t1.State.EndedAt)
	}
}

// E3: a second device's Follow shows the first device's turn: its input and
// states, once each, in order; no adapter records, nothing from before.
func TestE3Follow(t *testing.T) {
	w := start(t)
	a, b := w.pair("laptop"), w.pair("phone")
	ag := a.spawn("lead")
	w.runner(ag)
	// The runner is connected once a turn of it is done. Before that, a turn
	// waits for the pod (queued, pod_starting) however long the runner takes
	// to start: under load longer than the 200 ms this test once slept.
	if warm := a.waitDone(a.send(ag, "warm up", "").ID); warm.State.Outcome != "completed" {
		t.Fatalf("warm-up turn: %+v", warm.State)
	}
	f := b.follow("turn_input,turn_state")
	tu := a.send(ag, "hi", "")
	recs := []wire.Record{f.next(), f.next(), f.next(), f.next()}
	if types(recs) != "turn_input turn_state turn_state turn_state" {
		t.Fatalf("follow %s", types(recs))
	}
	var in wire.TurnInputPayload
	json.Unmarshal(recs[0].Payload, &in)
	if in.From.Device != a.device || recs[0].Turn != tu.ID {
		t.Errorf("turn_input %+v", in)
	}
	for i, want := range []string{"queued", "running", "done"} {
		if st := state(t, recs[i+1]); st.Type != want || recs[i+1].Turn != tu.ID {
			t.Errorf("state %d: %+v", i, st)
		}
	}
	select {
	case r := <-f.recs:
		t.Errorf("more: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
}

// E4: the same key twice is one turn; another message with it is refused;
// twenty at once with a new key make one turn; the adapter saw two.
func TestE4Key(t *testing.T) {
	w := start(t)
	a, b := w.pair("laptop"), w.pair("phone")
	ag := a.spawn("lead")
	f := b.follow("turn_input")
	first, st := a.trySend(ag, "once", "k1")
	again, st2 := a.trySend(ag, "once", "k1")
	if st != http.StatusCreated || st2 != http.StatusOK || again.ID != first.ID {
		t.Fatalf("%d %d %s %s", st, st2, first.ID, again.ID)
	}
	if st, body := a.raw("POST", "/api/v1/agents/"+ag+"/turns", `{"input":"other","key":"k1"}`); st != http.StatusConflict || !strings.Contains(string(body), `"key_reused"`) {
		t.Errorf("reused: %d %s", st, body)
	}
	var mu sync.Mutex
	codes := map[int]int{}
	turns := map[string]bool{}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tu, st := a.trySend(ag, "once", "k2")
			mu.Lock()
			codes[st]++
			turns[tu.ID] = true
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[http.StatusCreated] != 1 || codes[http.StatusOK] != 19 || len(turns) != 1 {
		t.Errorf("codes %v turns %v", codes, turns)
	}
	if recs := []wire.Record{f.next(), f.next()}; recs[0].Turn != first.ID || !turns[recs[1].Turn] {
		t.Errorf("follow %+v", recs)
	}
	w.runner(ag)
	last := a.waitDone(a.send(ag, "next", "").ID)
	if n := strings.Count(finalText(last), "once"); n != 2 {
		t.Errorf("the adapter saw %d: %q", n, finalText(last))
	}
	select {
	case r := <-f.recs:
		if r.Turn == first.ID || turns[r.Turn] {
			t.Errorf("a third turn_input of the keyed turns: %+v", r)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

// E5: a stream cut and resumed with Last-Event-ID misses nothing and repeats
// nothing; the same for Follow.
func TestE5Resume(t *testing.T) {
	w := start(t)
	a, b := w.pair("laptop"), w.pair("phone")
	ag := a.spawn("lead")
	w.runner(ag, "-step-wait", "1s")
	f := b.follow("turn_state")
	tu := a.send(ag, "hi", "")
	s := a.stream(tu.ID)
	head := []wire.Record{s.next(), s.next(), s.next(), s.next()}
	s.close()
	tail := a.stream(tu.ID, itoa(head[3].ID)).all()
	whole := a.stream(tu.ID).all()
	if got, want := append(ids(head), ids(tail)...), ids(whole); !equal(got, want) {
		t.Errorf("resumed %v, whole %v", got, want)
	}
	var after []int64 // what f saw after its first record, up to the turn's done
	first := f.next()
	for {
		r := f.next()
		after = append(after, r.ID)
		if state(t, r).Type == "done" {
			break
		}
	}
	f.close()
	rest := b.follow("turn_state", itoa(first.ID))
	var resumed []int64
	for {
		r := rest.next()
		resumed = append(resumed, r.ID)
		if state(t, r).Type == "done" {
			break
		}
	}
	if !equal(resumed, after) {
		t.Errorf("follow resumed %v, want %v", resumed, after)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func equal(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// E6: a server killed mid-turn and started again: the turn completes, no
// record is lost, the times are the runner's, devices still work, and a
// Follow resumes. SIGTERM stops the server at once with streams open.
func TestE6ServerRestart(t *testing.T) {
	w := start(t)
	a, b := w.pair("laptop"), w.pair("phone")
	ag := a.spawn("lead")
	w.runner(ag, "-step-wait", "2s")
	f := b.follow("turn_state")
	tu := a.send(ag, "hi", "")
	a.stream(tu.ID).until("tool_start")
	lastSeen := f.next().ID
	for state(t, f.next()).Type != "running" {
	}
	w.killServer()
	for _, addr := range []string{w.api, w.runnerPort} { // still the world's (world)
		if ln, err := net.Listen("tcp", addr); err == nil {
			ln.Close()
			t.Errorf("%s was free while the server was down", addr)
		}
	}
	down := 3 * time.Second // FACTORY_E2E_DOWN=5m for the by-hand run of the design (inside LostAfter)
	if d, err := time.ParseDuration(os.Getenv("FACTORY_E2E_DOWN")); err == nil {
		down = d
	}
	time.Sleep(down)
	restart := time.Now()
	w.startServer()
	recs := settled(t, a.stream(tu.ID).all())
	if got := types(recs); got != oneTurn {
		t.Fatalf("records %s", got)
	}
	got := a.turn(tu.ID)
	if got.State.Outcome != "completed" {
		t.Errorf("turn %+v", got.State)
	}
	step2, end := find(recs, "step_start", 1), find(recs, "turn_end", 0)
	if !step2.At.Before(restart) || !end.At.Before(restart) {
		t.Errorf("times from the server: step %v, end %v, restart %v", step2.At, end.At, restart)
	}
	if d := step2.At.Sub(find(recs, "step_end", 0).At); d < 1500*time.Millisecond || d > 3*time.Second {
		t.Errorf("between the steps %v, want about 2s", d)
	}
	if d := got.State.EndedAt.Sub(startedAt(t, a, tu.ID)); d < 3*time.Second || d > 6*time.Second || !got.State.EndedAt.Before(restart) {
		t.Errorf("turn took %v, ended %v", d, got.State.EndedAt)
	}
	f2 := b.follow("turn_state", itoa(lastSeen))
	for {
		if r := f2.next(); r.Turn == tu.ID && state(t, r).Type == "done" {
			break
		}
	}
	a.follow("turn_state")
	if d := w.stopServer(syscall.SIGTERM); d > 5*time.Second {
		t.Errorf("SIGTERM took %v", d)
	}
}

// E7: revoking a device closes its streams at once; the other device's stay
// open and see device_revoked.
func TestE7Revoke(t *testing.T) {
	w := start(t)
	a, b := w.pair("laptop"), w.pair("phone")
	fa, fb := a.follow("device_revoked"), b.follow("device_revoked")
	if st := a.call("DELETE", "/api/v1/devices/"+b.device, nil, nil); st/100 != 2 {
		t.Fatalf("revoke: %d", st)
	}
	select {
	case <-fb.closed:
	case <-time.After(2 * time.Second):
		t.Error("B's follow still open")
	}
	if st := b.call("GET", "/api/v1/agents", nil, nil); st != http.StatusUnauthorized {
		t.Errorf("B after revoke: %d", st)
	}
	if r := fa.next(); r.Type != "device_revoked" {
		t.Errorf("A got %+v", r)
	}
}

// E8: a pod token is scoped to its own subtree and cannot manage devices
// or touch other roots; a device token gets no runner connection.
func TestE8PodToken(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	other := a.spawn("other")
	r := w.podRun(ag)
	pod := &client{w: w, token: r.getEnv("FACTORY_TOKEN")}
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/v1/pairings", `{}`},
		{"GET", "/api/v1/devices", ""},
		{"POST", "/api/v1/agents/" + ag + "/turns", `{"input":"hi"}`},
		{"POST", "/api/v1/agents/" + other + "/turns", `{"input":"hi"}`},
		{"GET", "/api/v1/agents/" + other, ""},
		{"GET", "/api/v1/records?agent=" + other, ""},
	} {
		if st, _ := pod.raw(c.method, c.path, c.body); st != http.StatusForbidden {
			t.Errorf("%s %s: %d", c.method, c.path, st)
		}
	}
	var list wire.AgentList
	if st := pod.call("GET", "/api/v1/agents", nil, &list); st != http.StatusOK || len(list.Agents) != 1 || list.Agents[0].ID != ag {
		t.Errorf("pod GET /agents: %d %+v", st, list.Agents)
	}
	f := pod.open("/api/v1/follow", "0")
	if ev := f.next(); ev.Agent != ag {
		t.Errorf("pod /follow first event: %+v, want agent %s", ev, ag)
	}
	f.close()
	req, _ := http.NewRequest("GET", "http://"+w.runnerPort+"/", nil)
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := calls.Do(req)
	if err != nil {
		t.Fatalf("device token on the runner port: %v", err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("device token on the runner port: %d, %v", resp.StatusCode, err)
	}
}

// E8b: a parent agent sends an async turn to its child and the child reports
// back upward asynchronously via POST /api/v1/report; both complete end-to-end.
func TestE8bAgentAsyncEscalation(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	lead := a.spawn("lead")
	var child wire.Agent
	if st := a.call("POST", "/api/v1/agents", map[string]any{
		"parent":   lead,
		"name":     "worker",
		"lifetime": map[string]any{"type": "standing", "pod": "on_demand"},
	}, &child); st != http.StatusCreated {
		t.Fatalf("spawn child: %d", st)
	}
	leadRun := w.runner(lead)
	childRun := w.runner(child.ID)
	leadPod := &client{w: w, token: leadRun.getEnv("FACTORY_TOKEN")}
	childPod := &client{w: w, token: childRun.getEnv("FACTORY_TOKEN")}

	var down wire.Turn
	if st := leadPod.call("POST", "/api/v1/agents/"+child.ID+"/turns", map[string]any{"input": "do work", "async": true}, &down); st != http.StatusCreated {
		t.Fatalf("parent async send: %d", st)
	}
	if !down.Async || down.From.Type != wire.PrincipalAgent || down.From.Agent != lead {
		t.Fatalf("down turn: %+v", down)
	}
	if done := a.waitDone(down.ID); done.State.Outcome != wire.OutcomeCompleted {
		t.Fatalf("down done: %+v", done.State)
	}

	var rep wire.Turn
	if st := childPod.call("POST", "/api/v1/report", map[string]any{"input": "done work", "key": "r1"}, &rep); st != http.StatusCreated {
		t.Fatalf("child report: %d", st)
	}
	if !rep.Async || rep.Agent != lead || rep.From.Type != wire.PrincipalAgent || rep.From.Agent != child.ID {
		t.Fatalf("report turn: %+v", rep)
	}
	if done := a.waitDone(rep.ID); done.State.Outcome != wire.OutcomeCompleted {
		t.Fatalf("report done: %+v", done.State)
	}
}

// E9: a pairing code works once.
func TestE9CodeOnce(t *testing.T) {
	w := start(t)
	out, err := runCmd(bin.factoryd, "pair", "--db", w.db)
	if err != nil {
		t.Fatal(err)
	}
	code, _, _ := strings.Cut(strings.TrimPrefix(out, "code:"), "\n")
	c := &client{w: w}
	body := wire.PairRequest{Code: strings.TrimSpace(code), Name: "one"}
	if st := c.call("POST", "/api/v1/pair", body, nil); st/100 != 2 {
		t.Fatalf("first: %d", st)
	}
	body.Name = "two"
	if st := c.call("POST", "/api/v1/pair", body, nil); st/100 == 2 {
		t.Errorf("second: %d", st)
	}
}

// E10: a running turn is aborted: the runner stops it, the turn ends
// aborted without waiting for the step, and the next turn runs.
func TestE10AbortRunning(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	w.runner(ag, "-step-wait", "5s")
	tu := a.send(ag, "hi", "")
	a.stream(tu.ID).until("step_start")
	asked := time.Now()
	if got := a.abort(tu.ID); got.State.Type != wire.TurnRunning {
		t.Errorf("after abort: %+v", got.State)
	}
	done := a.waitDone(tu.ID)
	if done.State.Outcome != "aborted" || time.Since(asked) > 4*time.Second {
		t.Errorf("%+v after %v", done.State, time.Since(asked))
	}
	if next := a.waitDone(a.send(ag, "again", "").ID); next.State.Outcome != "completed" {
		t.Errorf("next %+v", next.State)
	}
}

// E11: a Running turn its runner never received is aborted (R2): the
// runner ends it itself, aborted, with one turn_end, without waiting for the
// grace; the adapter never sees it. A turn runs only while its runner is
// connected, so the runner is made deaf: what the server sends it is
// dropped, the turn is told and lost; after the abort the connection is
// cut, and the runner dials again and is told "stop".
func TestE11AbortNeverReceived(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	f := w.front()
	r := w.podRun(ag)
	r.setEnv("FACTORY_RUNNER_URL", "ws://"+f.ln)
	r.start()
	if first := a.waitDone(a.send(ag, "first", "").ID); first.State.Outcome != "completed" {
		t.Fatalf("first %+v", first.State)
	}
	f.deafen()
	tu := a.send(ag, "secret input", "")
	for deadline := time.Now().Add(10 * time.Second); a.turn(tu.ID).State.Type != wire.TurnRunning; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never running: %+v", a.turn(tu.ID).State)
		}
	}
	asked := time.Now()
	a.abort(tu.ID)
	f.cut()
	done := a.waitDone(tu.ID)
	if done.State.Outcome != "aborted" || time.Since(asked) > 10*time.Second {
		t.Errorf("%+v after %v", done.State, time.Since(asked))
	}
	recs := a.stream(tu.ID).all()
	if got, want := types(recs), "turn_input turn_state turn_state turn_abort turn_end turn_state"; got != want {
		t.Errorf("records %s, want %s (one turn_end, nothing from the adapter)", got, want)
	}
	if next := a.waitDone(a.send(ag, "next", "").ID); next.State.Outcome != "completed" || strings.Contains(finalText(next), "secret") {
		t.Errorf("next %+v %q", next.State, finalText(next))
	}
	select {
	case <-r.done:
		t.Errorf("the runner exited (%d)", r.exit)
	default:
	}
}

// E11, Queued: a turn aborted before any runner connected never reaches
// the adapter.
func TestE11AbortQueued(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	r := w.podRun(ag)
	tu := a.send(ag, "secret input", "")
	if got := a.abort(tu.ID); got.State.Outcome != "aborted" {
		t.Errorf("abort: %+v", got.State)
	}
	r.start()
	if next := a.waitDone(a.send(ag, "next", "").ID); next.State.Outcome != "completed" || strings.Contains(finalText(next), "secret") {
		t.Errorf("next %+v %q", next.State, finalText(next))
	}
}

// E12: a runner killed mid-turn and started again: the turn fails with
// "runner restarted", it has one turn_end, the stored records stay and the
// seqs go on; the next turn continues the conversation.
func TestE12RunnerRestart(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	r := w.runner(ag, "-step-wait", "2s")
	tu := a.send(ag, "first", "")
	before := a.stream(tu.ID).until("tool_start")
	r.kill()
	r.start()
	done := a.waitDone(tu.ID)
	if done.State.Outcome != "failed" || !strings.Contains(errText(done), "runner restarted") {
		t.Errorf("%+v %q", done.State, errText(done))
	}
	recs := a.stream(tu.ID).all()
	if n := strings.Count(types(recs), "turn_end"); n != 1 {
		t.Errorf("%d turn_ends: %s", n, types(recs))
	}
	var seqs []int64
	for _, rec := range recs {
		if rec.Source == "adapter" {
			seqs = append(seqs, rec.Seq)
		}
	}
	for i := range seqs {
		if seqs[i] != int64(i+1) {
			t.Errorf("seqs %v", seqs)
			break
		}
	}
	if len(recs) < len(before) {
		t.Errorf("records lost: %d before, %d after", len(before), len(recs))
	}
	next := a.waitDone(a.send(ag, "second", "").ID)
	if next.State.Outcome != "completed" || !strings.Contains(finalText(next), "first") || !strings.Contains(finalText(next), "second") {
		t.Errorf("next %+v %q", next.State, finalText(next))
	}
}

// E13: an adapter that breaks the spec fails its turn with the rule's id;
// the line is not stored, and the pod run lives on.
func TestE13BadAdapter(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	w.runner(ag, "-break", "bad-json")
	tu := a.waitDone(a.send(ag, "hi", "").ID)
	if tu.State.Outcome != "failed" || !strings.Contains(errText(tu), "line.json") {
		t.Errorf("%+v %q", tu.State, errText(tu))
	}
	var adapterRecs []wire.Record
	for _, rec := range a.stream(tu.ID).all() {
		if rec.Source == "adapter" {
			adapterRecs = append(adapterRecs, rec)
		}
	}
	if types(adapterRecs) != "turn_end" { // the runner's own: the bad line and what came after are not
		t.Errorf("adapter records %s", types(adapterRecs))
	}
	if next := a.waitDone(a.send(ag, "again", "").ID); next.State.Type != wire.TurnDone {
		t.Errorf("the run did not take another turn: %+v", next.State)
	}
}

// E14: a runner started on another spool directory stops with exit code 4
// and sends nothing.
func TestE14OtherSpool(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	r := w.runner(ag)
	tu := a.waitDone(a.send(ag, "hi", "").ID)
	n := len(a.stream(tu.ID).all())
	r.kill()
	other := filepath.Join(w.dir, "other-spool")
	os.MkdirAll(other, 0o700)
	r.setEnv("FACTORY_SPOOL_DIR", other)
	r.start()
	if code := r.wait(); code != 4 {
		t.Errorf("exit %d, want 4", code)
	}
	if m := len(a.stream(tu.ID).all()); m != n {
		t.Errorf("records %d -> %d", n, m)
	}
}
