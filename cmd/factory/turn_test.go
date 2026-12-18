package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

// sendTurn makes a turn for the agent named name over the API, with p's
// saved connection, and returns its id. It stays queued: no runner.
func sendTurn(t *testing.T, p *testProc, name string) string {
	t.Helper()
	id := agents(t, p)[name].ID
	c := mustConn(t, p)
	req, _ := http.NewRequest("POST", c.Server+"/api/v1/agents/"+id+"/turns", strings.NewReader(`{"input":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var turn wire.Turn
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusCreated || json.Unmarshal(b, &turn) != nil {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	return turn.ID
}

// abort against a real server: a queued turn ends aborted, and asking
// again says the same; --json is the Turn; the refusals.
func TestAbort(t *testing.T) {
	s := newServer(t)
	p := paired(t, s)
	do(t, p, exitOK, "agent", "create", "lead", "--harness", "pi", "--model", "m")
	tu := sendTurn(t, p, "lead")
	for range 2 {
		if out, _ := do(t, p, exitOK, "abort", tu); out != tu+" aborted\n" {
			t.Errorf("abort: %q", out)
		}
	}
	out, _ := do(t, p, exitOK, "abort", tu, "--json")
	var got wire.Turn
	strict(t, out, &got)
	if got.ID != tu || got.State.Type != wire.TurnDone || got.State.Outcome != wire.OutcomeAborted {
		t.Errorf("--json: %+v", got)
	}
	if _, errs := do(t, p, exitNo, "abort", "tu_nope"); !strings.HasPrefix(errs, "factory: not_found: ") {
		t.Errorf("no such turn: %q", errs)
	}
	for _, args := range [][]string{{"abort"}, {"abort", ""}, {"abort", "a", "b"}} {
		do(t, p, exitUsage, args...)
	}
}

// turnJSON is a turn from the user's device dv_1 to ag_1 in state (a
// TurnState's JSON).
func turnJSON(id, state string) string {
	return fmt.Sprintf(`{"id":%q,"session":"se_1","agent":"ag_1","from":{"type":"user","device":"dv_1"},"input":"hi","state":%s,"created_at":"2026-11-30T00:00:00Z"}`, id, state)
}

const (
	stRunning   = `{"type":"running","started_at":"2026-11-30T00:00:01Z"}`
	stCompleted = `{"type":"done","outcome":"completed","final_text":"ok","error":"","ended_at":"2026-11-30T00:00:02Z"}`
)

// The three answers of abort (cli.md 2절), and an answer it does not take:
// another turn, a queued one (an abort never leaves one), a state with a
// field of another state or without one of its own.
func TestAbortAnswers(t *testing.T) {
	for _, c := range []struct {
		state string
		code  int
		out   string
	}{
		{stRunning, exitOK, "tu_1 asked to stop, still running\n"},
		{`{"type":"done","outcome":"aborted","final_text":"","error":"","ended_at":"2026-11-30T00:00:02Z"}`, exitOK, "tu_1 aborted\n"},
		{stCompleted, exitOK, "tu_1 already done (completed)\n"},
		{`{"type":"done","outcome":"failed","final_text":"","error":"pod gone","ended_at":"2026-11-30T00:00:02Z"}`, exitOK, "tu_1 already done (failed)\n"},
		{`{"type":"queued","reason":""}`, exitNoAnswer, ""},
		{`{"type":"running"}`, exitNoAnswer, ""},
		{`{"type":"running","started_at":"2026-11-30T00:00:01Z","outcome":"completed"}`, exitNoAnswer, ""},
		{`{"type":"done","outcome":"completed","error":"","ended_at":"2026-11-30T00:00:02Z"}`, exitNoAnswer, ""},
		{`{"type":"done","outcome":"fine","final_text":"","error":"","ended_at":"2026-11-30T00:00:02Z"}`, exitNoAnswer, ""},
		{`{"type":"done","outcome":"completed","final_text":"","error":"","ended_at":"2026-11-30T00:00:02Z","started_at":"2026-11-30T00:00:01Z"}`, exitNoAnswer, ""},
		{`{"type":"paused"}`, exitNoAnswer, ""},
		{`{"type":"running","started_at":"2026-11-30T00:00:01Z","progress":0.5}`, exitOK, "tu_1 asked to stop, still running\n"}, // review #73 r2: a key the CLI does not know
		{`{"type":"running","started_at":"2026-11-30T00:00:01Z","outcome":""}`, exitNoAnswer, ""},                                // review #73 r1: a key of another type, empty
		{`{"type":"running","started_at":"2026-11-30T00:00:01Z","reason":null}`, exitNoAnswer, ""},
		{`{"type":"done","outcome":"completed","final_text":"","error":"","ended_at":"2026-11-30T00:00:02Z","reason":null}`, exitNoAnswer, ""},
	} {
		srv, _ := script(t, map[string]answer{"POST /api/v1/turns/tu_1/abort": {200, turnJSON("tu_1", c.state)}})
		if code, out, errs := cli(t, connected(t, srv), "abort", "tu_1"); code != c.code || out != c.out {
			t.Errorf("%s: exit %d, stdout %q, want %d %q; stderr %q", c.state, code, out, c.code, c.out, errs)
		}
	}
	bad := map[string]string{
		"from nobody":       strings.Replace(turnJSON("tu_1", stRunning), `{"type":"user","device":"dv_1"}`, `{"type":"user"}`, 1),
		"from an agent id":  strings.Replace(turnJSON("tu_1", stRunning), `{"type":"user","device":"dv_1"}`, `{"type":"agent","agent":"lead"}`, 1),
		"to no agent id":    strings.Replace(turnJSON("tu_1", stRunning), `"agent":"ag_1"`, `"agent":"lead"`, 1),
		"an empty parent":   strings.Replace(turnJSON("tu_1", stRunning), `"input"`, `"parent_turn":"","input"`, 1),
		"no session":        strings.Replace(turnJSON("tu_1", stRunning), `"session":"se_1",`, ``, 1),
		"another turn":      turnJSON("tu_2", stRunning),
		"the id in another": turnJSON("TU_1", stRunning),
	}
	for why, body := range bad {
		srv, _ := script(t, map[string]answer{"POST /api/v1/turns/tu_1/abort": {200, body}})
		if code, out, _ := cli(t, connected(t, srv), "abort", "tu_1"); code != exitNoAnswer || out != "" {
			t.Errorf("%s: exit %d, stdout %q; want 4", why, code, out)
		}
	}
	srv, _ := script(t, map[string]answer{"POST /api/v1/turns/tu_1/abort": {200, turnJSON("tu_1", stCompleted)}})
	code, out, _ := cli(t, connected(t, srv), "abort", "tu_1", "--json")
	var got wire.Turn
	if strict(t, out, &got); code != exitOK || got.State.FinalText == nil || *got.State.FinalText != "ok" {
		t.Errorf("--json: exit %d, %q", code, out)
	}
}

// A turn id goes into the path as one segment, escaped: it reaches no other
// route.
func TestAbortEscapesTheID(t *testing.T) {
	var got atomic.Value
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Method + " " + r.URL.EscapedPath())
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":{"code":"not_found","message":"no such turn"}}`)
	}))
	defer hs.Close()
	if code, _, errs := cli(t, connected(t, hs.URL), "abort", "../agents/ag_1"); code != exitNo || !strings.Contains(errs, "not_found") {
		t.Errorf("exit %d %q", code, errs)
	}
	if want := "POST /api/v1/turns/..%2Fagents%2Fag_1/abort"; got.Load() != want {
		t.Errorf("sent %v, want %s", got.Load(), want)
	}
}

func TestAskAsyncAndReport(t *testing.T) {
	s := newServer(t)
	p := paired(t, s)
	do(t, p, exitOK, "agent", "create", "lead", "--harness", "pi", "--model", "m")
	do(t, p, exitOK, "agent", "create", "worker", "--parent", "lead")
	as := agents(t, p)
	leadID, workerID := as["lead"].ID, as["worker"].ID

	_, leadTok, err := s.svc.NewPodRun(context.Background(), domain.AgentID(leadID), "")
	if err != nil {
		t.Fatal(err)
	}
	_, workerTok, err := s.svc.NewPodRun(context.Background(), domain.AgentID(workerID), "")
	if err != nil {
		t.Fatal(err)
	}
	leadProc := testEnv(t)
	leadProc.vars["FACTORY_SERVER_URL"] = s.url
	leadProc.vars["FACTORY_TOKEN"] = leadTok
	workerProc := testEnv(t)
	workerProc.vars["FACTORY_SERVER_URL"] = s.url
	workerProc.vars["FACTORY_TOKEN"] = workerTok

	out, _ := do(t, leadProc, exitOK, "ask", "worker", "do work", "--async", "--no-wait", "--json")
	var down wire.Turn
	strict(t, out, &down)
	if !down.Async || down.Agent != workerID || down.From.Type != wire.PrincipalAgent || down.From.Agent != leadID {
		t.Fatalf("async ask turn: %+v", down)
	}

	repOut, _ := do(t, workerProc, exitOK, "report", "done work", "--key", "r1", "--json")
	var rep wire.Turn
	strict(t, repOut, &rep)
	if !rep.Async || rep.Agent != leadID || rep.From.Type != wire.PrincipalAgent || rep.From.Agent != workerID {
		t.Fatalf("report turn: %+v", rep)
	}
	if againOut, _ := do(t, workerProc, exitOK, "report", "done work", "--key", "r1"); againOut != rep.ID+"\n" {
		t.Errorf("repeat report: %q, want %q", againOut, rep.ID+"\n")
	}
	if _, errs := do(t, workerProc, exitNo, "report", "other", "--key", "r1"); !strings.Contains(errs, "refused") {
		t.Errorf("key_reused: %q", errs)
	}
	if _, errs := do(t, leadProc, exitNo, "report", "hi"); !strings.Contains(errs, "no_parent") {
		t.Errorf("root report: %q", errs)
	}
	if _, errs := do(t, p, exitNo, "report", "hi"); !strings.Contains(errs, "forbidden") {
		t.Errorf("human report: %q", errs)
	}
}
