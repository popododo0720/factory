package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/openapidoc"
	"github.com/popododo0720/factory/proto/adapter"
	wire "github.com/popododo0720/factory/proto/api"
)

// lead makes the root agent "lead" as the human of a new fixture.
func lead(t *testing.T) (*fixture, domain.Principal, domain.Agent) {
	t.Helper()
	f := newFixture(t)
	_, _, by := f.first(t, "laptop")
	a, err := f.svc.Spawn(ctx, by, spawnReq(t, rootBody))
	if err != nil {
		t.Fatal(err)
	}
	return f, by, a
}

// A Send makes a queued turn with turn_input and turn_state on it, from the
// caller's device; Turn reads it back.
func TestSend(t *testing.T) {
	f, by, a := lead(t)
	f.clk.add(1)
	tu, created, err := f.svc.Send(ctx, by, a.ID, domain.CurrentSession{}, "hi\nthere", "", false)
	if err != nil || !created || !strings.HasPrefix(string(tu.ID), "tu_") || !strings.HasPrefix(string(tu.Session), "se_") ||
		tu.Agent != a.ID || tu.From != by || tu.Input != "hi\nthere" || tu.State != (domain.Queued{}) || !tu.CreatedAt.Equal(t0.Add(1)) {
		t.Fatalf("%+v %v, %v", tu, created, err)
	}
	if got, err := f.svc.Turn(ctx, by, tu.ID); err != nil || !reflect.DeepEqual(got, tu) {
		t.Errorf("Turn %+v, %v", got, err)
	}
	evs := f.records(t)
	in, st := evs[len(evs)-2], evs[len(evs)-1]
	if want := fmt.Sprintf(`{"from":{"type":"user","device":"%s"},"session":"%s","input":"hi\nthere"}`, mustDevice(t, by), tu.Session); in.Type != "turn_input" || string(in.Payload) != want || in.Turn != tu.ID || in.Agent != a.ID {
		t.Errorf("turn_input %+v %s", in, in.Payload)
	}
	if st.Type != "turn_state" || string(st.Payload) != `{"state":{"type":"queued","reason":""}}` || st.Turn != tu.ID {
		t.Errorf("turn_state %+v %s", st, st.Payload)
	}
	// The next one goes on in the same conversation; new starts another.
	next, _, _ := f.svc.Send(ctx, by, a.ID, domain.CurrentSession{}, "and", "", false)
	other, _, _ := f.svc.Send(ctx, by, a.ID, domain.NewSession{}, "else", "", false)
	this, _, _ := f.svc.Send(ctx, by, a.ID, domain.ThisSession{ID: tu.Session}, "back", "", false)
	if next.Session != tu.Session || other.Session == tu.Session || this.Session != tu.Session {
		t.Errorf("sessions %s %s %s %s", tu.Session, next.Session, other.Session, this.Session)
	}
	if _, err := f.svc.Turn(ctx, by, "tu_nope"); code(t, err) != wire.ErrNotFound {
		t.Errorf("unknown turn: %v", err)
	}
}

// A key answers a resend with the first turn; the same key for another
// message is key_reused; another device has keys of its own.
func TestSendKey(t *testing.T) {
	f, by, a := lead(t)
	first, created, err := f.svc.Send(ctx, by, a.ID, domain.NewSession{}, "hi", "k1", false)
	if err != nil || !created {
		t.Fatal(err)
	}
	n := len(f.records(t))
	again, created, err := f.svc.Send(ctx, by, a.ID, domain.CurrentSession{}, "hi", "k1", false)
	if err != nil || created || !reflect.DeepEqual(again, first) || len(f.records(t)) != n {
		t.Errorf("resend %+v %v, %v", again, created, err)
	}
	// The session of a repeat is not looked at: the first turn keeps its own.
	if again, created, err := f.svc.Send(ctx, by, a.ID, domain.ThisSession{ID: "se_nope"}, "hi", "k1", false); err != nil || created || again.Session != first.Session {
		t.Errorf("resend naming another session: %+v %v, %v", again, created, err)
	}
	b, err := f.svc.Spawn(ctx, by, spawnReq(t, strings.Replace(rootBody, "lead", "b", 1)))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		to    domain.AgentID
		input string
		async bool
	}{
		"another input": {a.ID, "hi!", false},
		"another agent": {b.ID, "hi", false},
		"another async": {a.ID, "hi", true},
	} {
		if _, _, err := f.svc.Send(ctx, by, c.to, domain.CurrentSession{}, c.input, "k1", c.async); reason(t, err) != "key_reused" {
			t.Errorf("%s: %v", name, err)
		}
	}
	p, _ := f.svc.NewPairing(ctx, by)
	_, _, phone := f.pair(t, p.Code, "phone")
	if tu, created, err := f.svc.Send(ctx, phone, a.ID, domain.CurrentSession{}, "hi", "k1", false); err != nil || !created || tu.ID == first.ID {
		t.Errorf("another device: %+v %v, %v", tu, created, err)
	}
	// Deleted since: the resend still answers with the first turn.
	deleteAgent(t, f.path, a.ID)
	if again, created, err := f.svc.Send(ctx, by, a.ID, domain.CurrentSession{}, "hi", "k1", false); err != nil || created || again.ID != first.ID {
		t.Errorf("resend after delete: %+v %v, %v", again, created, err)
	}
}

func TestSendRefusals(t *testing.T) {
	f, by, a := lead(t)
	tu, _, _ := f.svc.Send(ctx, by, a.ID, domain.NewSession{}, "hi", "", false)
	b, _ := f.svc.Spawn(ctx, by, spawnReq(t, strings.Replace(rootBody, "lead", "b", 1)))
	n := len(f.records(t))
	if _, _, err := f.svc.Send(ctx, by, "ag_nope", domain.CurrentSession{}, "hi", "", false); code(t, err) != wire.ErrNotFound {
		t.Errorf("unknown agent: %v", err)
	}
	for _, ref := range []domain.SessionRef{domain.ThisSession{ID: tu.Session}, domain.ThisSession{ID: "se_nope"}} {
		if _, _, err := f.svc.Send(ctx, by, b.ID, ref, "hi", "", false); code(t, err) != wire.ErrNotFound {
			t.Errorf("session %+v: %v", ref, err)
		}
	}
	// A one-task agent cannot be made yet: its row is written by SQL.
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO agents (id, parent, name, harness, model, instructions, lifetime, task, secret_refs, login_group, spawn_disposable, spawn_standing, created_at)
		VALUES ('ag_one', ?, 'one', 'pi', 'm', '', 'one_task', 'do it', '[]', '', 'no', 'no', 1)`, string(a.ID)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Send(ctx, by, "ag_one", domain.CurrentSession{}, "hi", "", false); reason(t, err) != "one_task_target" {
		t.Errorf("one task: %v", err)
	}
	deleteAgent(t, f.path, b.ID)
	if _, _, err := f.svc.Send(ctx, by, b.ID, domain.CurrentSession{}, "hi", "k9", false); reason(t, err) != "agent_deleted" {
		t.Errorf("deleted: %v", err)
	}
	_, pod, err := f.svc.NewPodRun(ctx, a.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	podBy, _ := f.svc.Authenticate(ctx, pod)
	// Self-send is forbidden (only strict descendants).
	if _, _, err := f.svc.Send(ctx, podBy, a.ID, domain.CurrentSession{}, "hi", "", false); code(t, err) != wire.ErrForbidden {
		t.Errorf("pod token self send: %v", err)
	}
	// Agent may read its own turn, but cannot read another root's turn.
	if got, err := f.svc.Turn(ctx, podBy, tu.ID); err != nil || got.ID != tu.ID {
		t.Errorf("pod token reads own turn: %+v %v", got, err)
	}
	if got := f.records(t); len(got) != n+1 || got[n].Type != "pod_started" {
		t.Errorf("a refusal wrote a record: %d after %d", len(got), n)
	}
}

func TestSendRequestShape(t *testing.T) {
	for body, want := range map[string]domain.SessionRef{
		`{"input":"hi"}`: domain.CurrentSession{},
		`{"input":" "}`:  domain.CurrentSession{},
		`{"input":"hi","session":{"type":"current"}}`:           domain.CurrentSession{},
		`{"input":"hi","session":{"type":"new"}}`:               domain.NewSession{},
		`{"input":"hi","session":{"type":"this","id":"se_1"}}`:  domain.ThisSession{ID: "se_1"},
		`{"input":"hi","key":"a.b_c-9","later":{"x":[1e1000]}}`: domain.CurrentSession{},
	} {
		if ref, _, _, _, err := sendRequestFrom([]byte(body)); err != nil || ref != want {
			t.Errorf("%s: %+v, %v", body, ref, err)
		}
	}
	if _, in, key, async, err := sendRequestFrom([]byte(`{"input":" two\nlines ","key":"K","async":true}`)); err != nil || in != " two\nlines " || key != "K" || !async {
		t.Errorf("input %q key %q async %v err %v", in, key, async, err)
	}
	for _, body := range []string{
		``, `[]`, `{}`, `{"input":""}`, `{"input":1}`, `{"input":null}`, `{"Input":"hi"}`, `{"input":"hi","input":"x"}`,
		`{"input":"hi","key":""}`, `{"input":"hi","key":".a"}`, `{"input":"hi","key":"a b"}`, `{"input":"hi","key":1}`,
		`{"input":"hi","key":"` + strings.Repeat("k", 129) + `"}`,
		`{"input":"hi","async":"yes"}`, `{"input":"hi","async":null}`,
		`{"input":"hi","session":null}`, `{"input":"hi","session":"current"}`, `{"input":"hi","session":{}}`,
		`{"input":"hi","session":{"type":"old"}}`, `{"input":"hi","session":{"type":"this"}}`,
		`{"input":"hi","session":{"type":"this","id":""}}`, `{"input":"hi","session":{"type":"new","id":"se_1"}}`,
		`{"input":"hi","session":{"type":"current","type":"new"}}`,
	} {
		if _, _, _, _, err := sendRequestFrom([]byte(body)); code(t, err) != wire.ErrInvalid {
			t.Errorf("%s: %v", body, err)
		} else if e := err.(*Error); strings.Contains(e.Message, "se_1") || strings.Contains(e.Message, "kkkk") {
			t.Errorf("%s: echoes the request: %s", body, e.Message)
		}
	}
	if _, _, key, _, err := sendRequestFrom([]byte(`{"input":"hi","key":"` + strings.Repeat("k", 128) + `"}`)); err != nil || len(key) != 128 {
		t.Errorf("128: %v", err)
	}
}

// Over HTTP: 201, a resend 200 with the same turn, the GET, the refusals,
// and a pod token allowed on its subtree and forbidden outside it.
func TestTurnsOverHTTP(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token
	var a wire.Agent
	read(t, c.do("POST", "/api/v1/agents", rootBody, bearer(tok)...), http.StatusCreated, &a)
	var other wire.Agent
	read(t, c.do("POST", "/api/v1/agents", strings.Replace(rootBody, "lead", "other", 1), bearer(tok)...), http.StatusCreated, &other)
	var child wire.Agent
	read(t, c.do("POST", "/api/v1/agents", `{"parent":"`+a.ID+`","name":"child","lifetime":{"type":"standing","pod":"on_demand"}}`, bearer(tok)...), http.StatusCreated, &child)
	path := "/api/v1/agents/" + a.ID + "/turns"
	var tu, again, got wire.Turn
	read(t, c.do("POST", path, `{"input":"hi","key":"m1"}`, bearer(tok)...), http.StatusCreated, &tu)
	if tu.Agent != a.ID || tu.Input != "hi" || tu.State.Type != "queued" || tu.State.Reason == nil || *tu.State.Reason != "" || tu.From.Type != "user" {
		t.Errorf("turn %+v", tu)
	}
	read(t, c.do("POST", path, `{"input":"hi","key":"m1","session":{"type":"new"}}`, bearer(tok)...), http.StatusOK, &again)
	read(t, c.do("GET", "/api/v1/turns/"+tu.ID, "", bearer(tok)...), http.StatusOK, &got)
	if !reflect.DeepEqual(again, tu) || !reflect.DeepEqual(got, tu) {
		t.Errorf("resend %+v, get %+v, want %+v", again, got, tu)
	}
	if e := failure(t, c.do("POST", path, `{"input":"zqx","key":"m1"}`, bearer(tok)...), http.StatusConflict, wire.ErrRefused); e.Reason != "key_reused" || strings.Contains(e.Message, "zqx") {
		t.Errorf("reused %+v", e)
	}
	failure(t, c.do("POST", path, `{"input":""}`, bearer(tok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("POST", "/api/v1/agents/ag_nope/turns", `{"input":"hi"}`, bearer(tok)...), http.StatusNotFound, wire.ErrNotFound)
	failure(t, c.do("POST", path, `{"input":"hi","session":{"type":"this","id":"se_nope"}}`, bearer(tok)...), http.StatusNotFound, wire.ErrNotFound)
	failure(t, c.do("GET", "/api/v1/turns/tu_nope", "", bearer(tok)...), http.StatusNotFound, wire.ErrNotFound)
	failure(t, c.do("POST", path, `{"input":"hi"}`), http.StatusUnauthorized, wire.ErrUnauthenticated)
	failure(t, c.do("GET", path, "", bearer(tok)...), http.StatusMethodNotAllowed, wire.ErrInvalid)

	_, pod, err := f.svc.NewPodRun(ctx, domain.AgentID(a.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	_, childPod, err := f.svc.NewPodRun(ctx, domain.AgentID(child.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"input":"hi"}`, `{"input":""}`} {
		failure(t, c.do("POST", path, body, bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	}
	failure(t, c.do("POST", "/api/v1/agents/"+other.ID+"/turns", `{"input":"hi"}`, bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("POST", "/api/v1/agents/ag_nope/turns", `{"input":"hi"}`, bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	var otherTu wire.Turn
	read(t, c.do("POST", "/api/v1/agents/"+other.ID+"/turns", `{"input":"hi"}`, bearer(tok)...), http.StatusCreated, &otherTu)
	failure(t, c.do("GET", "/api/v1/turns/"+otherTu.ID, "", bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	read(t, c.do("GET", "/api/v1/turns/"+tu.ID, "", bearer(pod)...), http.StatusOK, nil)

	// Parent agent sends async turn to child; child reports upward asynchronously.
	var down wire.Turn
	read(t, c.do("POST", "/api/v1/agents/"+child.ID+"/turns", `{"input":"do work","async":true}`, bearer(pod)...), http.StatusCreated, &down)
	if !down.Async || down.From.Type != "agent" || down.From.Agent != a.ID {
		t.Errorf("down turn: %+v", down)
	}
	read(t, c.do("GET", "/api/v1/turns/"+down.ID, "", bearer(pod)...), http.StatusOK, nil)

	var rep wire.Turn
	read(t, c.do("POST", "/api/v1/report", `{"input":"done work","key":"r1"}`, bearer(childPod)...), http.StatusCreated, &rep)
	if !rep.Async || rep.Agent != a.ID || rep.From.Type != "agent" || rep.From.Agent != child.ID {
		t.Errorf("report turn: %+v", rep)
	}
	read(t, c.do("POST", "/api/v1/report", `{"input":"done work","key":"r1"}`, bearer(childPod)...), http.StatusOK, nil)
	failure(t, c.do("POST", "/api/v1/report", `{"input":"other","key":"r1"}`, bearer(childPod)...), http.StatusConflict, wire.ErrRefused)
	// Root agent has no parent -> refused/no_parent; human token -> forbidden.
	e := failure(t, c.do("POST", "/api/v1/report", `{"input":"hi"}`, bearer(pod)...), http.StatusConflict, wire.ErrRefused)
	if e.Reason != "no_parent" {
		t.Errorf("root report reason=%q", e.Reason)
	}
	failure(t, c.do("POST", "/api/v1/report", `{"input":"hi"}`, bearer(tok)...), http.StatusForbidden, wire.ErrForbidden)

	deleteAgent(t, f.path, domain.AgentID(a.ID))
	if e := failure(t, c.do("POST", path, `{"input":"hi"}`, bearer(tok)...), http.StatusConflict, wire.ErrRefused); e.Reason != "agent_deleted" {
		t.Errorf("deleted %+v", e)
	}
}

// The key pattern in openapi.yaml is the server's check.
func TestKeyPatternIsTheServers(t *testing.T) {
	pattern, _ := openapidoc.At(openapidoc.Schema(t, openapidoc.Load(t), "SendRequest"), "properties", "key", "pattern").(string)
	if pattern == "" {
		t.Fatal("SendRequest.key has no pattern")
	}
	re := regexp.MustCompile(pattern)
	for _, k := range []string{"a", "A9", "0.b_c-d", strings.Repeat("k", 128), strings.Repeat("k", 129), "", ".a", "-a", "_a", "a b", "a/b", "é", "a\n", "a\x00"} {
		if re.MatchString(k) != adapter.ValidID(k) {
			t.Errorf("%q: pattern %v, server %v", k, re.MatchString(k), adapter.ValidID(k))
		}
	}
}

// Abort: a queued turn ends aborted at once, with turn_abort (who) and
// turn_state; again, nothing more. A running turn is marked only. Human
// only; an unknown turn is not found. Over HTTP: POST, 200 with the turn.
func TestAbort(t *testing.T) {
	f, by, a := lead(t)
	tu, _, err := f.svc.Send(ctx, by, a.ID, domain.CurrentSession{}, "hi", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(1)
	got, err := f.svc.Abort(ctx, by, tu.ID)
	if err != nil || got.State != domain.TurnState(domain.Done{Outcome: domain.Aborted, EndedAt: t0.Add(1)}) {
		t.Fatalf("%+v %v", got, err)
	}
	evs := f.records(t)
	ab, st := evs[len(evs)-2], evs[len(evs)-1]
	if want := fmt.Sprintf(`{"by":{"type":"user","device":"%s"},"reason":"requested"}`, mustDevice(t, by)); ab.Type != wire.RecordTurnAbort || string(ab.Payload) != want || ab.Turn != tu.ID {
		t.Errorf("turn_abort %+v %s", ab, ab.Payload)
	}
	if st.Type != "turn_state" || st.Turn != tu.ID {
		t.Errorf("turn_state %+v", st)
	}
	if again, err := f.svc.Abort(ctx, by, tu.ID); err != nil || !reflect.DeepEqual(again, got) || len(f.records(t)) != len(evs) {
		t.Errorf("again: %+v %v", again, err)
	}
	if _, err := f.svc.Abort(ctx, by, "tu_nope"); code(t, err) != wire.ErrNotFound {
		t.Errorf("unknown: %v", err)
	}
	_, pod, err := f.svc.NewPodRun(ctx, a.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	podBy, _ := f.svc.Authenticate(ctx, pod)
	if _, err := f.svc.Abort(ctx, podBy, tu.ID); code(t, err) != wire.ErrForbidden {
		t.Errorf("pod token: %v", err)
	}

	c := f.serve(t)
	run, _, _ := f.svc.Send(ctx, by, a.ID, domain.CurrentSession{}, "again", "", false)
	if _, err := f.st.Schedule(ctx, t0.Add(2), func(domain.Snapshot) domain.Plan { return domain.Plan{Dispatch: []domain.TurnID{run.ID}} }); err != nil {
		t.Fatal(err)
	}
	_, tok, _ := f.first(t, "phone")
	var w wire.Turn
	read(t, c.do("POST", "/api/v1/turns/"+string(run.ID)+"/abort", "", bearer(tok)...), http.StatusOK, &w)
	if w.ID != string(run.ID) || w.State.Type != "running" {
		t.Errorf("running turn after abort: %+v", w)
	}
	failure(t, c.do("POST", "/api/v1/turns/tu_nope/abort", "", bearer(tok)...), http.StatusNotFound, wire.ErrNotFound)
	failure(t, c.do("POST", "/api/v1/turns/"+string(run.ID)+"/abort", "", bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("GET", "/api/v1/turns/"+string(run.ID)+"/abort", "", bearer(tok)...), http.StatusMethodNotAllowed, wire.ErrInvalid)
}

// Review #73 r1 (proto/api MaxTurnBytes): a Turn answer is its done state,
// which a turn_state record holds too (at most MaxRecordBytes), its input,
// a request body of at most maxBody that JSON writes at most six times
// over, and fields of a few hundred bytes. Raising maxBody or
// MaxRecordBytes past MaxTurnBytes breaks this.
func TestTheLargestInputFitsMaxTurnBytes(t *testing.T) {
	const fields = 1 << 10
	if most := wire.MaxRecordBytes + 6*maxBody + fields; most > wire.MaxTurnBytes {
		t.Errorf("a Turn may take %d bytes, over MaxTurnBytes %d", most, wire.MaxTurnBytes)
	}
}
