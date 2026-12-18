package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

// paired is a process connected to s.
func paired(t *testing.T, s *server) *testProc {
	t.Helper()
	p := testEnv(t)
	if code, _, errs := cli(t, p, "connect", s.url, "--code", s.code(t)); code != exitOK {
		t.Fatal(errs)
	}
	return p
}

// do runs the CLI and fails unless it ends with code; it returns stdout and
// stderr.
func do(t *testing.T, p *testProc, code int, args ...string) (string, string) {
	t.Helper()
	got, out, errs := cli(t, p, args...)
	if got != code {
		t.Fatalf("%v: exit %d, want %d\nstdout %q\nstderr %q", args, got, code, out, errs)
	}
	return out, errs
}

// agents is GET /agents through the CLI (ls --json: an Agent a line), by
// name; a name two agents have keeps the last.
func agents(t *testing.T, p *testProc) map[string]wire.Agent {
	t.Helper()
	out, _ := do(t, p, exitOK, "agent", "ls", "--json")
	m := map[string]wire.Agent{}
	for _, line := range strings.SplitAfter(out, "\n") {
		if line == "" {
			continue
		}
		var a wire.Agent
		strict(t, line, &a)
		m[a.Name] = a
	}
	return m
}

// lastPage is an AgentList that is the last page read with name ("" =
// any), of these agents (JSON).
func lastPage(name string, agents ...string) string {
	next := ""
	if len(agents) > 0 {
		var a wire.Agent
		json.Unmarshal([]byte(agents[len(agents)-1]), &a)
		next = a.ID
	}
	return fmt.Sprintf(`{"agents":[%s],"after":"","name":%q,"next":%q,"end":true}`, strings.Join(agents, ","), name, next)
}

// E3 (rationale §9, cli.md §1): create, then ls shows the tree; set
// --model changes the server's value and no flag is 2; --instructions
// @file; a name two agents have is 1 with the ids; set on a deleted or an
// unknown agent is 1 with the API's words.
func TestAgentCreateListSet(t *testing.T) {
	s := newServer(t)
	p := paired(t, s)

	out, _ := do(t, p, exitOK, "agent", "create", "lead", "--harness", "pi", "--model", "m1", "--instructions", "be brief", "--pod", "always")
	lead := agents(t, p)["lead"]
	if want := lead.ID + " lead\nharness pi, model m1, pod always\n"; out != want {
		t.Errorf("create printed %q, want %q", out, want)
	}
	if lead.Instructions != "be brief" || lead.Lifetime != (wire.Lifetime{Type: wire.LifetimeStanding, Pod: wire.PodAlways}) || lead.Parent != nil {
		t.Errorf("lead %+v", lead)
	}
	// Flags anywhere, the parent by name, a child that names neither harness
	// nor model runs its parent's.
	do(t, p, exitOK, "agent", "create", "--parent", "lead", "w")
	do(t, p, exitOK, "agent", "create", "w2", "--parent", lead.ID, "--harness", "pi", "--model", "m2")
	do(t, p, exitOK, "agent", "create", "x", "--parent", "w")
	do(t, p, exitOK, "agent", "create", "solo", "--harness", "pi", "--model", "m9", "--secret", "a", "--secret", "b", "--spawn-disposable", "yes", "--spawn-standing", "no")
	m := agents(t, p)
	if w := m["w"]; w.Model != "m1" || w.Harness != "pi" || w.Lifetime.Pod != wire.PodOnDemand || *w.Parent != lead.ID {
		t.Errorf("w %+v", w)
	}
	if so := m["solo"]; !reflect.DeepEqual(so.Grants.SecretRefs, []string{"a", "b"}) || so.Spawn != (wire.SpawnPolicy{Disposable: "yes", Standing: "no"}) {
		t.Errorf("solo %+v", so)
	}
	if x := m["x"]; *x.Parent != m["w"].ID {
		t.Errorf("x %+v", x)
	}

	out, _ = do(t, p, exitOK, "agent", "ls")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	col := strings.Index(lines[0], "NAME")
	var names []string // the name column, each indent as a dot
	for _, l := range lines[1:] {
		f := l[col:]
		name := strings.Fields(f)[0]
		names = append(names, strings.Repeat(".", strings.Index(f, name))+name)
	}
	if want := []string{"lead", "..w", "....x", "..w2", "solo"}; !reflect.DeepEqual(names, want) {
		t.Errorf("ls tree %q, want %q\n%s", names, want, out)
	}
	if f := strings.Fields(lines[0]); !reflect.DeepEqual(f, []string{"ID", "NAME", "HARNESS", "MODEL", "POD"}) {
		t.Errorf("ls header: %q", out)
	}

	// set --model: the server's value changes.
	out, _ = do(t, p, exitOK, "agent", "set", "lead", "--model", "m2")
	if want := lead.ID + " lead\nmodel m2\napplies from the next turn\n"; out != want {
		t.Errorf("set printed %q, want %q", out, want)
	}
	if got := agents(t, p)["lead"]; got.Model != "m2" || got.Instructions != "be brief" {
		t.Errorf("after set: %+v", got)
	}
	do(t, p, exitOK, "agent", "set", "lead", "--model", "m2") // the same again
	_, errs := do(t, p, exitUsage, "agent", "set", "lead")
	if !strings.Contains(errs, "usage: factory agent set") {
		t.Errorf("no flag: %q", errs)
	}

	// --instructions @file, and a set --json is the API's Agent.
	f := filepath.Join(t.TempDir(), "i.md")
	os.WriteFile(f, []byte("be long\nand kind\n"), 0o600)
	out, _ = do(t, p, exitOK, "agent", "set", lead.ID, "--instructions", "@"+f, "--json")
	var a wire.Agent
	strict(t, out, &a)
	if a.Instructions != "be long\nand kind\n" || agents(t, p)["lead"].Instructions != a.Instructions {
		t.Errorf("@file: %+v", a)
	}
	do(t, p, exitUsage, "agent", "set", "lead", "--instructions", "@"+f+".missing")
	do(t, p, exitUsage, "agent", "create", "y", "--harness", "pi", "--model", "m", "--instructions", "@"+f+".missing")

	// A name two live agents have (siblings may not share one; cousins may).
	do(t, p, exitOK, "agent", "create", "w", "--parent", "solo")
	_, errs = do(t, p, exitNo, "agent", "set", "w", "--model", "m3")
	l, _ := listAgents(t.Context(), &client{c: mustConn(t, p), http: http.DefaultClient}, "")
	var ws []string
	for _, a := range l {
		if a.Name == "w" {
			ws = append(ws, a.ID)
			if a.Model == "m3" {
				t.Errorf("%s changed though the name was not one agent's", a.ID)
			}
		}
	}
	if len(ws) != 2 || !strings.Contains(errs, ws[0]) || !strings.Contains(errs, ws[1]) || !strings.Contains(errs, `2 agents are named "w"`) {
		t.Errorf("two named w: %q, ids %v", errs, ws)
	}
	do(t, p, exitOK, "agent", "set", ws[1], "--model", "m3")

	// An id comes before a name: an agent named as lead's id does not take
	// lead's place.
	do(t, p, exitOK, "agent", "create", lead.ID, "--parent", "solo")
	do(t, p, exitOK, "agent", "set", lead.ID, "--model", "m4")
	if got := agents(t, p); got["lead"].Model != "m4" || got[lead.ID].Model != "m9" {
		t.Errorf("set by id changed %+v, not lead", got[lead.ID])
	}

	// Unknown, deleted.
	_, errs = do(t, p, exitNo, "agent", "set", "nope", "--model", "m")
	if !strings.HasPrefix(errs, "factory: not_found: ") {
		t.Errorf("unknown agent: %q", errs)
	}
	db, err := sql.Open("sqlite", s.db)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = ?`, m["x"].ID); err != nil {
		t.Fatal(err)
	}
	_, errs = do(t, p, exitNo, "agent", "set", m["x"].ID, "--model", "m")
	if !strings.HasPrefix(errs, "factory: refused/agent_deleted: ") {
		t.Errorf("deleted agent: %q", errs)
	}
	if _, ok := agents(t, p)["x"]; ok {
		t.Error("ls shows a deleted agent")
	}

	// Review #63 split r1: a deleted agent's id that a live agent has as its
	// name reaches only the deleted one, which refuses: 1, nothing written.
	xid := m["x"].ID
	do(t, p, exitOK, "agent", "create", xid, "--parent", "solo")
	twin := agents(t, p)[xid]
	for _, args := range [][]string{{"agent", "set", xid, "--model", "m7"}, {"agent", "create", "kid", "--parent", xid}} {
		_, errs = do(t, p, exitNo, args...)
		if !strings.HasPrefix(errs, "factory: refused/") {
			t.Errorf("%v: %q", args, errs)
		}
	}
	if got := agents(t, p); got[xid].Model != twin.Model || got["kid"].ID != "" {
		t.Errorf("a deleted id reached %+v", got[xid])
	}

	// Review #63 split r1: an empty --harness or --model is not left out:
	// 2, nothing made.
	for _, args := range [][]string{
		{"agent", "create", "e1", "--parent", "solo", "--harness", ""},
		{"agent", "create", "e2", "--parent", "solo", "--model="},
		{"agent", "create", "e3", "--parent", "solo", "--harness=", "--model", ""},
	} {
		do(t, p, exitUsage, args...)
	}
	if got := agents(t, p); got["e1"].ID != "" || got["e2"].ID != "" || got["e3"].ID != "" {
		t.Error("an empty flag made an agent")
	}

	// A model with a newline and a tab is stored as it is, and printed on one
	// line, quoted, where people read it.
	out, _ = do(t, p, exitOK, "agent", "set", "solo", "--model", "m\nx\ty")
	if out != agents(t, p)["solo"].ID+" solo\nmodel \"m\\nx\\ty\"\napplies from the next turn\n" {
		t.Errorf("set printed %q", out)
	}
	if got := agents(t, p)["solo"].Model; got != "m\nx\ty" {
		t.Errorf("stored %q", got)
	}
	out, _ = do(t, p, exitOK, "agent", "ls")
	for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if f := strings.Fields(l); len(f) != 5 {
			t.Errorf("ls line %q has %d fields", l, len(f))
		}
	}

	// Run again after the first one happened: refused, no second agent.
	_, errs = do(t, p, exitNo, "agent", "create", "lead", "--harness", "pi", "--model", "m1")
	if !strings.HasPrefix(errs, "factory: refused/name_taken: ") {
		t.Errorf("create again: %q", errs)
	}
	do(t, p, exitUsage, "agent", "create", "z", "--harness", "pi", "--model", "m", "--pod", "sometimes")
	do(t, p, exitUsage, "agent", "create", "z", "--harness", "pi", "--model", "m", "--spawn-standing", "yes")
	do(t, p, exitUsage, "agent", "create")
	_, errs = do(t, p, exitNo, "agent", "create", "z", "--parent", "nope")
	if !strings.HasPrefix(errs, "factory: not_found: ") {
		t.Errorf("unknown parent: %q", errs)
	}
	if _, ok := agents(t, p)["z"]; ok {
		t.Error("a refused create made an agent")
	}
}

func TestAgentCreateChildIndependentGrantsAndSpawn(t *testing.T) {
	s := newServer(t)
	p := paired(t, s)

	do(t, p, exitOK, "agent", "create", "lead", "--harness", "pi", "--model", "m1")
	lead := agents(t, p)["lead"]

	do(t, p, exitOK, "agent", "create", "child", "--parent", "lead", "--harness", "pi", "--model", "m2",
		"--login-group", "chatgpt", "--secret", "s1", "--spawn-disposable", "yes", "--spawn-standing", "no")
	child := agents(t, p)["child"]
	if child.Parent == nil || *child.Parent != lead.ID || child.Model != "m2" ||
		child.Grants.LoginGroup != "chatgpt" || !reflect.DeepEqual(child.Grants.SecretRefs, []string{"s1"}) ||
		child.Spawn != (wire.SpawnPolicy{Disposable: "yes", Standing: "no"}) {
		t.Errorf("child %+v", child)
	}
}

func mustConn(t *testing.T, p *testProc) conn {
	t.Helper()
	c, err := loadConn(p.env)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type answer struct {
	status int
	body   string
}

// script is a server that answers "METHOD path?query", else "METHOD path",
// from routes (else 404 not_found) and counts the requests that are not GET.
func script(t *testing.T, routes map[string]answer) (string, *atomic.Int32) {
	var writes atomic.Int32
	mux := http.NewServeMux() // it cleans a path as a proxy may: /x/.. is a redirect
	hs := httptest.NewServer(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			writes.Add(1)
		}
		a, ok := routes[r.Method+" "+r.URL.RequestURI()] // with its query first
		if !ok {
			a, ok = routes[r.Method+" "+r.URL.Path]
		}
		if !ok {
			a = answer{http.StatusNotFound, `{"error":{"code":"not_found","message":"no such agent"}}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	})
	t.Cleanup(hs.Close)
	return hs.URL, &writes
}

func agentJSON(id, name, model, instructions string) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"harness":"pi","model":%q,"instructions":%q,"lifetime":{"type":"standing","pod":"on_demand"},`+
		`"grants":{"secret_refs":[]},"spawn":{"disposable":"no","standing":"no"},"created_at":"2026-11-30T00:00:00Z"}`, id, name, model, instructions)
}

// Review #63 r1 (and #61 r3 before it): the success answer of a write is
// taken only if it is what was asked (repeat:encode). Every command of the
// table has a line here: an answer that does not match and the 4 it ends
// with, or why it has none. A new command fails this until it gets one.
func TestEveryWriteChecksItsAnswer(t *testing.T) {
	const revoked = `{"device":{"id":"dv_9","name":"x","created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z","revoked_at":"2026-11-30T00:00:01Z"},"token":"t0k"}`
	credFile := filepath.Join(t.TempDir(), "cred.json")
	if err := os.WriteFile(credFile, []byte(`{"tok":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	type mismatch struct {
		routes map[string]answer
		args   []string
		why    string // no answer to compare: why
	}
	cases := map[string]mismatch{
		"connect": {routes: map[string]answer{"POST /api/v1/pair": {201, revoked}}, args: []string{"--code", "C"}},
		"agent create": {routes: map[string]answer{"POST /api/v1/agents": {201, agentJSON("ag_1", "other", "m", "")}},
			args: []string{"k", "--harness", "pi", "--model", "m"}},
		"agent set": {routes: map[string]answer{ // the value before, not the one asked
			"GET /api/v1/agents/ag_1":   {200, agentJSON("ag_1", "lead", "m1", "")},
			"PATCH /api/v1/agents/ag_1": {200, agentJSON("ag_1", "lead", "m1", "")}},
			args: []string{"ag_1", "--model", "m2"}},
		"ask": {routes: map[string]answer{ // a turn to another agent
			"GET /api/v1/agents/ag_1":        {200, agentJSON("ag_1", "lead", "m", "")},
			"POST /api/v1/agents/ag_1/turns": {201, strings.Replace(turnJSON("tu_1", `{"type":"queued","reason":""}`), `"agent":"ag_1"`, `"agent":"ag_2"`, 1)}},
			args: []string{"ag_1", "hi", "--no-wait"}},
		"report": {routes: map[string]answer{"POST /api/v1/report": {201, turnJSON("tu_1", `{"type":"queued","reason":""}`)}},
			args: []string{"done"}},
		"log": {why: "a read"},
		"abort": {routes: map[string]answer{"POST /api/v1/turns/tu_1/abort": {200, turnJSON("tu_2", stRunning)}},
			args: []string{"tu_1"}},
		"device pair":   {why: "the request has no field: any whole Pairing is the answer (validPairing)"},
		"device revoke": {why: "204, no body"},
		"device ls":     {why: "a read"},
		"agent ls":      {why: "a read"},
		"audit":         {why: "a read"},
		"watch ls":      {why: "a read"},
		"watch create": {routes: map[string]answer{
			"GET /api/v1/agents/ag_1": {200, agentJSON("ag_1", "lead", "m", "")},
			"POST /api/v1/watches":    {201, `{"id":"wa_1","agent":"ag_other","check_prompt":"p","eval_command":"true","eval_harness":"pi","eval_model":"m","interval_s":30,"max_repeat_errors":3,"state":"idle","consecutive_errors":0,"trip_count":0,"next_check_at":"2026-11-30T00:00:00Z","created_at":"2026-11-30T00:00:00Z","updated_at":"2026-11-30T00:00:00Z"}`}},
			args: []string{"ag_1", "--interval", "30s", "--prompt", "p", "--eval-command", "true"}},
		"watch pause": {routes: map[string]answer{
			"POST /api/v1/watches/wa_1/pause": {200, `{"id":"wa_1","agent":"ag_1","check_prompt":"p","eval_command":"true","eval_harness":"pi","eval_model":"m","interval_s":30,"max_repeat_errors":3,"state":"idle","consecutive_errors":0,"trip_count":0,"next_check_at":"2026-11-30T00:00:00Z","created_at":"2026-11-30T00:00:00Z","updated_at":"2026-11-30T00:00:00Z"}`}},
			args: []string{"wa_1"}},
		"watch reset": {routes: map[string]answer{
			"POST /api/v1/watches/wa_1/reset": {200, `{"id":"wa_1","agent":"ag_1","check_prompt":"p","eval_command":"true","eval_harness":"pi","eval_model":"m","interval_s":30,"max_repeat_errors":3,"state":"tripped","consecutive_errors":3,"trip_count":1,"next_check_at":"2026-11-30T00:00:00Z","created_at":"2026-11-30T00:00:00Z","updated_at":"2026-11-30T00:00:00Z"}`}},
			args: []string{"wa_1"}},
		"login add": {routes: map[string]answer{
			"POST /api/v1/logins": {201, `{"id":"lg_1","harness":"pi","group":"other-grp","state":{"type":"needs_human","why":"needs login"},"created_at":"2026-11-30T00:00:00Z"}`}},
			args: []string{"claude", "--harness", "pi"}},
		"login ls": {why: "a read"},
		"login rm": {why: "204, no body"},
		"login push": {routes: map[string]answer{
			"POST /api/v1/logins/lg_1/credential": {200, `{"id":"lg_2","harness":"pi","group":"claude","state":{"type":"ready","valid_until":"2099-01-01T00:00:00Z"},"created_at":"2026-11-30T00:00:00Z"}`}},
			args: []string{"lg_1", "--valid-until", "2099-01-01T00:00:00Z", "--file", credFile}},
		"adapter-test": {why: "no server"},
		"search":       {why: "a read"},
		"handoff":      {why: "a read"},
	}
	for _, c := range commands {
		m, ok := cases[c.name]
		switch {
		case !ok:
			t.Errorf("no line for %q: add one", c.name)
			continue
		case m.why != "":
			continue
		}
		srv, _ := script(t, m.routes)
		args := append(strings.Fields(c.name), m.args...)
		p := connected(t, srv)
		if c.name == "connect" {
			p = testEnv(t)
			args = []string{"connect", srv, "--code", "C"}
		}
		if code, out, errs := cli(t, p, args...); code != exitNoAnswer || out != "" || !strings.Contains(errs, "not the API's answer") {
			t.Errorf("%v: exit %d, want 4; stdout %q; stderr %q", args, code, out, errs)
		}
	}
}

// Review #63 r1: an id of another agent's answer is not taken, and then
// nothing is written; an id does not need the list (which may be broken); a
// value that is not UTF-8 is 2 before anything is sent.
func TestAgentRefs(t *testing.T) {
	other := agentJSON("ag_real", "real", "m1", "")
	srv, writes := script(t, map[string]answer{
		"GET /api/v1/agents/ag_none": {200, other},
		"GET /api/v1/agents":         {200, lastPage("")},
	})
	p := connected(t, srv)
	for _, args := range [][]string{
		{"agent", "set", "ag_none", "--model", "m"},
		{"agent", "create", "k", "--parent", "ag_none", "--harness", "pi", "--model", "m"},
	} {
		if code, _, errs := cli(t, p, args...); code != exitNoAnswer || !strings.Contains(errs, "not the API's answer") {
			t.Errorf("%v: exit %d, %q; want 4", args, code, errs)
		}
	}
	if n := writes.Load(); n != 0 {
		t.Errorf("%d writes after an answer for another id", n)
	}

	noList, _ := script(t, map[string]answer{
		"GET /api/v1/agents":        {502, `<html>bad gateway</html>`},
		"GET /api/v1/agents/ag_1":   {200, agentJSON("ag_1", "lead", "m1", "")},
		"PATCH /api/v1/agents/ag_1": {200, agentJSON("ag_1", "lead", "m2", "")},
	})
	if code, out, errs := cli(t, connected(t, noList), "agent", "set", "ag_1", "--model", "m2"); code != exitOK || out != "ag_1 lead\nmodel m2\napplies from the next turn\n" {
		t.Errorf("set by id without the list: exit %d, %q %q", code, out, errs)
	}

	f := filepath.Join(t.TempDir(), "bad")
	os.WriteFile(f, []byte("a\xffb"), 0o600)
	far, farWrites := script(t, nil)
	q := connected(t, far)
	for _, args := range [][]string{
		{"agent", "set", "ag_1", "--instructions", "@" + f},
		{"agent", "set", "ag_1", "--model", "m\xff"},
		{"agent", "create", "k", "--harness", "pi", "--model", "m", "--instructions", "@" + f},
		{"agent", "create", "k\xff", "--harness", "pi", "--model", "m"},
	} {
		if code, _, errs := cli(t, q, args...); code != exitUsage || !strings.Contains(errs, "is not UTF-8 text") {
			t.Errorf("%q: exit %d, %q; want 2", args, code, errs)
		}
	}
	if n := farWrites.Load(); n != 0 {
		t.Errorf("%d writes for text that is not UTF-8", n)
	}
	// Review #63 r2: the error names the flag, not the file's text.
	os.WriteFile(f, []byte("SECRET-MARK \xff"), 0o600)
	if _, _, errs := cli(t, q, "agent", "set", "ag_1", "--instructions", "@"+f); strings.Contains(errs, "SECRET-MARK") || !strings.Contains(errs, "--instructions is not UTF-8") {
		t.Errorf("stderr %q", errs)
	}
}

// Review #63 split r2: what starts with api.AgentIDPrefix is an id and
// only an id. A 404 for it (stale or not) ends there: never the agent that
// has it as its name, nothing written. A deleted id needs no list either:
// with the list down, the write is still the server's refusal.
func TestAnIDReachesOnlyItsAgent(t *testing.T) {
	stale, writes := script(t, map[string]answer{
		"GET /api/v1/agents":        {200, lastPage("", agentJSON("ag_2", "ag_1", "m1", ""))},
		"PATCH /api/v1/agents/ag_2": {200, agentJSON("ag_2", "ag_1", "m2", "")},
	})
	p := connected(t, stale)
	for _, args := range [][]string{
		{"agent", "set", "ag_1", "--model", "m2"},
		{"agent", "create", "kid", "--parent", "ag_1"},
	} {
		if code, _, errs := cli(t, p, args...); code != exitNo || !strings.HasPrefix(errs, "factory: not_found: ") {
			t.Errorf("%v: exit %d, %q; want 1 not_found", args, code, errs)
		}
	}
	if n := writes.Load(); n != 0 {
		t.Errorf("%d writes for an id the server did not know", n)
	}
	// Kiln, #63: the 1 says the text was read as an id, and how to name an
	// agent whose name looks like one.
	if _, _, errs := cli(t, p, "agent", "set", "ag_1", "--model", "m2"); !strings.Contains(errs, `"ag_1" was read as an id`) || !strings.Contains(errs, "named by its id") {
		t.Errorf("no word on reading it as an id: %q", errs)
	}

	// Review #63 split r3: a list with an id, or a parent, that is no id is
	// not the API's answer: 4, nothing written.
	for _, l := range []string{
		agentJSON("lead2", "x", "m1", ""),
		strings.Replace(agentJSON("ag_9", "x", "m1", ""), `"id":"ag_9",`, `"id":"ag_9","parent":"lead",`, 1),
	} {
		bad, badWrites := script(t, map[string]answer{
			"GET /api/v1/agents":         {200, lastPage("", l)},
			"GET /api/v1/agents?name=x":  {200, lastPage("x", l)},
			"PATCH /api/v1/agents/lead2": {200, agentJSON("lead2", "x", "m2", "")},
			"PATCH /api/v1/agents/ag_9":  {200, agentJSON("ag_9", "x", "m2", "")},
		})
		q := connected(t, bad)
		for _, args := range [][]string{{"agent", "ls"}, {"agent", "set", "x", "--model", "m2"}} {
			if code, _, errs := cli(t, q, args...); code != exitNoAnswer || !strings.Contains(errs, "not the API's answer") {
				t.Errorf("%v on %s: exit %d, %q; want 4", args, l, code, errs)
			}
		}
		if n := badWrites.Load(); n != 0 {
			t.Errorf("%d writes after a list with an id that is no id", n)
		}
	}

	deleted := strings.TrimSuffix(agentJSON("ag_1", "lead", "m1", ""), "}") + `,"deleted_at":"2026-11-30T00:00:01Z"}`
	noList, _ := script(t, map[string]answer{
		"GET /api/v1/agents":        {503, `{"error":{"code":"unavailable","message":"down"}}`},
		"GET /api/v1/agents/ag_1":   {200, deleted},
		"PATCH /api/v1/agents/ag_1": {409, `{"error":{"code":"refused","reason":"agent_deleted","message":"the agent is deleted"}}`},
	})
	if code, _, errs := cli(t, connected(t, noList), "agent", "set", "ag_1", "--model", "m2"); code != exitNo || !strings.HasPrefix(errs, "factory: refused/agent_deleted: ") {
		t.Errorf("deleted id with the list down: exit %d, %q", code, errs)
	}
}

// Review #63 r2: "." and ".." are names an agent may have, and no id: they
// are looked for in the list, not in a path a proxy (here ServeMux) cleans.
func TestDotNames(t *testing.T) {
	for _, name := range []string{".", ".."} {
		srv, _ := script(t, map[string]answer{
			"GET /api/v1/agents":        {200, lastPage(name, agentJSON("ag_d", name, "m1", ""))},
			"PATCH /api/v1/agents/ag_d": {200, agentJSON("ag_d", name, "m2", "")},
		})
		if code, _, errs := cli(t, connected(t, srv), "agent", "set", name, "--model", "m2"); code != exitOK {
			t.Errorf("%q: exit %d, %q", name, code, errs)
		}
	}
}

// Review #63 r2 (and #61 r2 before it): an answer without a field the API
// always sends, or with it null, is not the API's answer, whatever the
// field (repeat:encode: client.call checks every answer with whole). An
// empty value that is there is taken.
func TestAnswersNeedEveryField(t *testing.T) {
	var full map[string]json.RawMessage
	json.Unmarshal([]byte(agentJSON("ag_1", "lead", "m1", "")), &full)
	at := reflect.TypeFor[wire.Agent]()
	for i := range at.NumField() {
		name, opts, _ := strings.Cut(at.Field(i).Tag.Get("json"), ",")
		if strings.Contains(opts, "omitempty") {
			continue
		}
		for _, v := range []string{"", "null"} {
			cut := map[string]json.RawMessage{}
			for k, x := range full {
				cut[k] = x
			}
			if v == "" {
				delete(cut, name)
			} else {
				cut[name] = json.RawMessage(v)
			}
			b, _ := json.Marshal(cut)
			srv, _ := script(t, map[string]answer{
				"GET /api/v1/agents/ag_1":   {200, agentJSON("ag_1", "lead", "m1", "be brief")},
				"PATCH /api/v1/agents/ag_1": {200, string(b)},
			})
			if code, _, errs := cli(t, connected(t, srv), "agent", "set", "ag_1", "--instructions", ""); code != exitNoAnswer {
				t.Errorf("%s %q: exit %d, %q; want 4", name, v, code, errs)
			}
		}
	}
	// Review #63 r3: a key twice, or a key of another case after the right
	// one, would put another value in the decoded answer than the one
	// checked; the old instructions stay, so this answer is no success.
	old := strings.TrimSuffix(agentJSON("ag_1", "lead", "m1", "old"), "}")
	for _, tail := range []string{`,"Instructions":""}`, `,"instructions":""}`, `,"INSTRUCTIONS":""}`} {
		srv, _ := script(t, map[string]answer{
			"GET /api/v1/agents/ag_1":   {200, agentJSON("ag_1", "lead", "m1", "old")},
			"PATCH /api/v1/agents/ag_1": {200, old + tail},
		})
		if code, _, errs := cli(t, connected(t, srv), "agent", "set", "ag_1", "--instructions", ""); code != exitNoAnswer {
			t.Errorf("answer ending %s: exit %d, %q; want 4", tail, code, errs)
		}
	}
	// Review #63 r4: asked for an instructions with a real U+FFFD, an answer
	// that has a byte that is not UTF-8 or half a surrogate pair there
	// decodes to the same text, but is not what was stored: 4. The real one,
	// as it is or escaped, is taken.
	for value, want := range map[string]int{
		"\"a\xffb\"": exitNoAnswer, `"a\ud800b"`: exitNoAnswer, `"a\udc00b"`: exitNoAnswer,
		`"a�b"`: exitOK, `"a\ufffdb"`: exitOK,
	} {
		srv, _ := script(t, map[string]answer{
			"GET /api/v1/agents/ag_1":   {200, agentJSON("ag_1", "lead", "m1", "old")},
			"PATCH /api/v1/agents/ag_1": {200, strings.Replace(agentJSON("ag_1", "lead", "m1", ""), `"instructions":""`, `"instructions":`+value, 1)},
		})
		if code, _, errs := cli(t, connected(t, srv), "agent", "set", "ag_1", "--instructions", "a\ufffdb"); code != want {
			t.Errorf("instructions answered as %s: exit %d, %q; want %d", value, code, errs, want)
		}
	}
	// The same for a device: a revoked one whose revoked_at a later key
	// makes null is not a new connection.
	const dev = `{"device":{"id":"dv_9","name":"x","created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z","revoked_at":"2026-11-30T00:00:01Z",%s},"token":"t0k"}`
	for _, tail := range []string{`"Revoked_At":null`, `"revoked_at":null`} {
		srv, _ := script(t, map[string]answer{"POST /api/v1/pair": {201, fmt.Sprintf(dev, tail)}})
		if code, _, errs := cli(t, testEnv(t), "connect", srv, "--code", "C"); code != exitNoAnswer {
			t.Errorf("pair answer with %s: exit %d, %q; want 4", tail, code, errs)
		}
	}

	srv, _ := script(t, map[string]answer{
		"GET /api/v1/agents/ag_1":   {200, agentJSON("ag_1", "lead", "m1", "be brief")},
		"PATCH /api/v1/agents/ag_1": {200, agentJSON("ag_1", "lead", "m1", "")},
	})
	if code, out, errs := cli(t, connected(t, srv), "agent", "set", "ag_1", "--instructions", ""); code != exitOK || !strings.Contains(out, "instructions 0 chars\n") {
		t.Errorf("empty instructions stored: exit %d, %q %q", code, out, errs)
	}
}

// Review #63 split r1: what the server fills in for what a create leaves
// out is compared too: a root's grants none and spawn no/no; a child's its
// parent's grants, spawn and harness.
func TestCreateChecksWhatTheServerFillsIn(t *testing.T) {
	parent := agentJSON("ag_p", "lead", "m1", "")
	child := func(grants, spawn string) string {
		a := strings.Replace(agentJSON("ag_c", "kid", "m1", ""), `"id":"ag_c",`, `"id":"ag_c","parent":"ag_p",`, 1)
		return strings.Replace(strings.Replace(a, `"grants":{"secret_refs":[]}`, grants, 1), `"spawn":{"disposable":"no","standing":"no"}`, spawn, 1)
	}
	root := func(grants, spawn string) string {
		a := agentJSON("ag_r", "solo", "m1", "")
		return strings.Replace(strings.Replace(a, `"grants":{"secret_refs":[]}`, grants, 1), `"spawn":{"disposable":"no","standing":"no"}`, spawn, 1)
	}
	const none, nono = `"grants":{"secret_refs":[]}`, `"spawn":{"disposable":"no","standing":"no"}`
	for _, c := range []struct {
		name, answer string
		args         []string
		want         int
	}{
		{"root as asked", root(none, nono), []string{"solo", "--harness", "pi", "--model", "m1"}, exitOK},
		{"root with grants", root(`"grants":{"secret_refs":["s"],"login_group":"g"}`, nono), []string{"solo", "--harness", "pi", "--model", "m1"}, exitNoAnswer},
		{"root with spawn yes", root(none, `"spawn":{"disposable":"yes","standing":"yes"}`), []string{"solo", "--harness", "pi", "--model", "m1"}, exitNoAnswer},
		{"child as its parent", child(none, nono), []string{"kid", "--parent", "ag_p"}, exitOK},
		{"child with other grants", child(`"grants":{"secret_refs":["s"]}`, nono), []string{"kid", "--parent", "ag_p"}, exitNoAnswer},
		{"child with other spawn", child(none, `"spawn":{"disposable":"yes","standing":"no"}`), []string{"kid", "--parent", "ag_p"}, exitNoAnswer},
		// Review #63 split r3: an id that is no id would be taken for a name.
		{"root with an id that is no id", strings.Replace(root(none, nono), `"id":"ag_r"`, `"id":"other-name"`, 1), []string{"solo", "--harness", "pi", "--model", "m1"}, exitNoAnswer},
		{"root with the prefix alone", strings.Replace(root(none, nono), `"id":"ag_r"`, `"id":"ag_"`, 1), []string{"solo", "--harness", "pi", "--model", "m1"}, exitNoAnswer},
	} {
		srv, _ := script(t, map[string]answer{
			"GET /api/v1/agents/ag_p": {200, parent},
			"POST /api/v1/agents":     {201, c.answer},
		})
		if code, _, errs := cli(t, connected(t, srv), append([]string{"agent", "create"}, c.args...)...); code != c.want {
			t.Errorf("%s: exit %d, %q; want %d", c.name, code, errs, c.want)
		}
	}
}

// E3b (Shared agent-update-cli 4-5): the list is read page by page to the
// end, ls --json is an Agent a line, and a page is the API's answer only
// when it matches what was asked (#63 r2: a mismatch fails before any
// write): the after sent, next its last id, more only after agents, no agent
// twice (also with a later created_at) or out of order, a name query that
// name only. A server that repeats a page ends with 4, not a loop.
func TestAgentPagesMustMatch(t *testing.T) {
	a1, a2 := agentJSON("ag_1", "x", "m1", ""), agentJSON("ag_2", "y", "m1", "")
	pageOf := func(name, after, next string, end bool, as ...string) answer {
		return answer{200, fmt.Sprintf(`{"agents":[%s],"after":%q,"name":%q,"next":%q,"end":%v}`, strings.Join(as, ","), after, name, next, end)}
	}
	page := func(after, next string, end bool, as ...string) answer { return pageOf("", after, next, end, as...) }
	good, _ := script(t, map[string]answer{
		"GET /api/v1/agents":            page("", "ag_1", false, a1),
		"GET /api/v1/agents?after=ag_1": page("ag_1", "ag_2", true, a2),
	})
	if code, out, errs := cli(t, connected(t, good), "agent", "ls", "--json"); code != exitOK || out != compact(t, a1)+"\n"+compact(t, a2)+"\n" {
		t.Errorf("ls --json of two pages: exit %d, %q %q", code, out, errs)
	}
	if code, out, _ := cli(t, connected(t, good), "agent", "ls"); code != exitOK || !strings.Contains(out, "ag_1") || !strings.Contains(out, "ag_2") {
		t.Errorf("ls of two pages: exit %d, %q", code, out)
	}
	a1Later := strings.Replace(a1, "2026-11-30T00:00:00Z", "2026-11-30T00:00:01Z", 1)
	for name, routes := range map[string]map[string]answer{
		"next is not the last id": {"GET /api/v1/agents": page("", "ag_9", false, a1), "GET /api/v1/agents?after=ag_9": page("ag_9", "ag_9", true)},
		"more after no agents":    {"GET /api/v1/agents": page("", "", false)},
		"a page again": {"GET /api/v1/agents": page("", "ag_1", false, a1),
			"GET /api/v1/agents?after=ag_1": page("ag_1", "ag_1", false, a1)},
		"an id again, made later": {"GET /api/v1/agents": page("", "ag_1", false, a1),
			"GET /api/v1/agents?after=ag_1": page("ag_1", "ag_1", true, a1Later)},
		"out of order":          {"GET /api/v1/agents": page("", "ag_2", false, a2), "GET /api/v1/agents?after=ag_2": page("ag_2", "ag_1", true, a1)},
		"twice in a page":       {"GET /api/v1/agents": page("", "ag_1", true, a1, a1)},
		"another cursor's":      {"GET /api/v1/agents": page("ag_0", "ag_1", true, a1)},
		"no after, next, end":   {"GET /api/v1/agents": {200, `{"agents":[]}`}},
		"the next page's after": {"GET /api/v1/agents": page("", "ag_1", false, a1), "GET /api/v1/agents?after=ag_1": page("", "ag_2", true, a2)},
		"a name's page for all": {"GET /api/v1/agents": pageOf("x", "", "ag_1", true, a1)}, // review #71 r2
	} {
		srv, _ := script(t, routes)
		for _, args := range [][]string{{"agent", "ls"}, {"agent", "ls", "--json"}} {
			if code, _, errs := cli(t, connected(t, srv), args...); code != exitNoAnswer || !strings.Contains(errs, "not the API's answer") {
				t.Errorf("%s, %v: exit %d, %q; want 4", name, args, code, errs)
			}
		}
	}
	for name, routes := range map[string]map[string]answer{
		"a page of another name": {"GET /api/v1/agents?name=x": pageOf("x", "", "ag_2", true, a2)}, // y, asked for x
		// Review #71 r1: a later page passed off as the first.
		"a later page as the first": {"GET /api/v1/agents?name=x": pageOf("x", "ag_1", "ag_2", true, agentJSON("ag_2", "x", "m1", ""))},
		// Review #71 r2: an empty last page read with another name.
		"an empty page of another name": {"GET /api/v1/agents?name=x": pageOf("x", "", "ag_1", false, agentJSON("ag_1", "x", "m1", "")),
			"GET /api/v1/agents?after=ag_1&name=x": pageOf("root-a", "ag_1", "ag_1", true)},
	} {
		routes["PATCH /api/v1/agents/ag_1"] = answer{200, agentJSON("ag_1", "x", "m2", "")}
		routes["PATCH /api/v1/agents/ag_2"] = answer{200, agentJSON("ag_2", "x", "m2", "")}
		srv, writes := script(t, routes)
		if code, _, errs := cli(t, connected(t, srv), "agent", "set", "x", "--model", "m2"); code != exitNoAnswer || writes.Load() != 0 {
			t.Errorf("%s: exit %d, %d writes, %q", name, code, writes.Load(), errs)
		}
	}
}

// compact is JSON on one line, as printJSON writes it.
func compact(t *testing.T, s string) string {
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Rationale 4-5: Quench's 725 roots with 62,000 bytes of instructions that
// JSON makes six times longer (a list of 270 MB, over E3's 256 MiB) are
// read: agent ls shows all of them, and agent set by name is 0 (it asks
// ?name=, one small page). The list comes a page at a time, each at most 1
// MiB (internal/api TestAgentListPagesOverHTTP).
func TestAgentListAtQuenchsScale(t *testing.T) {
	if testing.Short() {
		t.Skip("270 MB of list")
	}
	s := newServer(t)
	p := paired(t, s)
	by := domain.UserPrincipal(domain.DeviceID(mustConn(t, p).Device))
	long := strings.Repeat("\x01", 62000)
	for i := range 725 {
		_, err := s.svc.Spawn(t.Context(), by, domain.SpawnRequest{Name: fmt.Sprint("r", i), Harness: "pi", Model: "m1", Instructions: long,
			Lifetime: domain.Standing{Pod: domain.OnDemand}})
		if err != nil {
			t.Fatal(i, err)
		}
	}
	out, _ := do(t, p, exitOK, "agent", "ls") // through listAgents, as ls --json goes through agentPages
	if n := strings.Count(out, "\n"); n != 726 {
		t.Errorf("ls: %d lines", n)
	}
	out, _ = do(t, p, exitOK, "agent", "set", "r700", "--model", "m2")
	if !strings.HasPrefix(out, "ag_") || !strings.Contains(out, " r700\nmodel m2\n") {
		t.Errorf("set r700 printed %q", out)
	}
}
