package main

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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

// agents is GET /agents through the CLI, by name; a name two agents have
// keeps the last.
func agents(t *testing.T, p *testProc) map[string]wire.Agent {
	t.Helper()
	out, _ := do(t, p, exitOK, "agent", "ls", "--json")
	var l wire.AgentList
	strict(t, out, &l)
	m := map[string]wire.Agent{}
	for _, a := range l.Agents {
		m[a.Name] = a
	}
	return m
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
	if want := lead.ID + " lead\nmodel m1 → m2\napplies from the next turn\n"; out != want {
		t.Errorf("set printed %q, want %q", out, want)
	}
	if got := agents(t, p)["lead"]; got.Model != "m2" || got.Instructions != "be brief" {
		t.Errorf("after set: %+v", got)
	}
	out, _ = do(t, p, exitOK, "agent", "set", "lead", "--model", "m2")
	if !strings.HasSuffix(out, "nothing changed\n") {
		t.Errorf("the same value printed %q", out)
	}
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
	l, _ := listAgents(t.Context(), &client{c: mustConn(t, p), http: http.DefaultClient})
	var ws []string
	for _, a := range l.Agents {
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

func mustConn(t *testing.T, p *testProc) conn {
	t.Helper()
	c, err := loadConn(p.env)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
