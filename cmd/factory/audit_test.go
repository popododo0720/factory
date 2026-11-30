package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/proto/adapter"
	wire "github.com/popododo0720/factory/proto/api"
)

// auditWorld is a real factoryd API whose rules let agents be made, a
// process connected to it, and the database for records only an adapter
// would write.
type auditWorld struct {
	url string
	p   *testProc
	db  *sql.DB
	tok string
}

func newAuditWorld(t *testing.T) *auditWorld {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true},
		Limits: domain.Limits{MaxDepth: 2, MaxChildren: 4, MaxRunningPods: 3, MaxAlwaysOnPods: 1}}, nil, nil)
	hs := httptest.NewServer(api.NewHandler(svc, ""))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close(); db.Close(); st.Close() })
	w := &auditWorld{url: hs.URL, p: testEnv(t), db: db}
	pr, _ := svc.NewLocalPairing(context.Background())
	if code, _, errs := cli(t, w.p, "connect", hs.URL, "--code", pr.Code); code != exitOK {
		t.Fatal(errs)
	}
	var c conn
	raw, _ := os.ReadFile(w.p.configFile())
	json.Unmarshal(raw, &c)
	w.tok = c.Token
	return w
}

// call is one API call with the device's token; out may be nil.
func (w *auditWorld) call(t *testing.T, method, path, body string, out any) {
	t.Helper()
	req, _ := http.NewRequest(method, w.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+w.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		json.Unmarshal(b, out)
	}
}

func (w *auditWorld) spawn(t *testing.T, name, parent string) string {
	t.Helper()
	body := `{"name":"` + name + `","harness":"pi","model":"m1","instructions":"be brief","lifetime":{"type":"standing","pod":"on_demand"}}`
	if parent != "" {
		body = `{"parent":"` + parent + `","name":"` + name + `","lifetime":{"type":"standing","pod":"on_demand"}}`
	}
	var a wire.Agent
	w.call(t, "POST", "/api/v1/agents", body, &a)
	return a.ID
}

// insert writes records as another process would: n of them, all alike.
func (w *auditWorld) insert(t *testing.T, n int, agent, turn, source, typ, payload string) {
	t.Helper()
	tx, err := w.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for range n {
		if _, err := tx.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES (?, ?, ?, ?, ?, ?)`,
			agent, turn, source, time.Now().UnixNano(), typ, []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func (w *auditWorld) audit(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	code, out, errs := cli(t, w.p, append([]string{"audit"}, args...)...)
	if code != want {
		t.Fatalf("audit %v: exit %d, want %d\n%s%s", args, code, want, out, errs)
	}
	return out, errs
}

// lines is the audit lines' fields: id, time, source, agent, turn, type and
// the summary, split at two spaces.
func lines(out string) [][]string {
	var l [][]string
	for _, s := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if s != "" {
			l = append(l, strings.SplitN(s, "  ", 7))
		}
	}
	return l
}

func col(l [][]string, i int) []string {
	var c []string
	for _, f := range l {
		if i < len(f) {
			c = append(c, f[i])
		} else {
			c = append(c, "")
		}
	}
	return c
}

// audit <agent> after a change of its settings and a changed context: both
// records, with what changed; the flags; --json as Record; every record of a
// long history, a page at a time, to the end.
func TestAudit(t *testing.T) {
	w := newAuditWorld(t)
	lead := w.spawn(t, "lead", "")
	kid := w.spawn(t, "kid", lead)
	other := w.spawn(t, "other", "")
	w.call(t, "PATCH", "/api/v1/agents/"+lead, `{"model":"m2","instructions":"be long"}`, nil)
	var tu wire.Turn
	w.call(t, "POST", "/api/v1/agents/"+lead+"/turns", `{"input":"line one\nline two `+strings.Repeat("x", 80)+`"}`, &tu)
	w.insert(t, 1, lead, tu.ID, "derived", "context_change", `{"system_prompt_changed":true,"tools_added":["web"],"tools_removed":["bash"],"model_from":"m1","model_to":"m2"}`)
	w.insert(t, 1, kid, "", "server", "pod_stopped", `{"pod_run":"pr_1","reason":"crashed\u001b[31m"}`)

	out, _ := w.audit(t, exitOK, "lead")
	l := lines(out)
	if got := strings.Join(col(l, 5), " "); got != "agent_created agent_changed turn_input turn_state context_change" {
		t.Fatalf("audit lead types: %s\n%s", got, out)
	}
	for _, f := range l {
		if f[3] != lead || len(f[1]) != len("2026-11-30T00:00:00.000Z") || !strings.HasSuffix(f[1], "Z") {
			t.Errorf("line %q", f)
		}
	}
	for i, want := range map[int]string{
		1: "model m1 → m2, instructions changed (8 → 7 chars)",
		2: `user dv_`,
		4: "model m1 → m2, system prompt changed, tools +web −bash",
	} {
		if len(l[i]) < 7 || !strings.Contains(l[i][6], want) {
			t.Errorf("summary of %s: %q, want %q", l[i][5], l[i], want)
		}
	}
	if s := l[2][6]; !strings.Contains(s, `"line one\nline two xxx`) || !strings.HasSuffix(s, `…"`) || l[2][4] != tu.ID {
		t.Errorf("turn_input %q", l[2])
	}
	if strings.Count(out, "\n") != len(l) {
		t.Errorf("a record over more than one line:\n%s", out)
	}

	// By id the same; --subtree adds the kid's, not other's; --types; --after.
	if byID, _ := w.audit(t, exitOK, lead); byID != out {
		t.Errorf("by id:\n%s\nby name:\n%s", byID, out)
	}
	tree, _ := w.audit(t, exitOK, "lead", "--subtree")
	if agents := slices.Compact(slices.Sorted(slices.Values(col(lines(tree), 3)))); !slices.Equal(agents, slices.Sorted(slices.Values([]string{lead, kid}))) {
		t.Errorf("--subtree agents %v", agents)
	}
	if !strings.Contains(tree, "pod_stopped  crashed [31m") || strings.ContainsRune(tree, 0x1b) {
		t.Errorf("pod_stopped reason, the escape not sent:\n%q", tree)
	}
	typed, _ := w.audit(t, exitOK, "lead", "--types", "agent_changed,context_change")
	if got := strings.Join(col(lines(typed), 5), " "); got != "agent_changed context_change" {
		t.Errorf("--types: %s", got)
	}
	from := l[1][0]
	rest, _ := w.audit(t, exitOK, "--after", from, "lead") // the flag before the argument too
	if got := col(lines(rest), 0); !slices.Equal(got, col(l[2:], 0)) {
		t.Errorf("--after %s: %v", from, got)
	}

	// Everything: the device's record (no agent) and other's too.
	all, _ := w.audit(t, exitOK)
	la := lines(all)
	if la[0][5] != "device_paired" || la[0][3] != "-" || la[0][4] != "-" || !slices.Contains(col(la, 3), other) {
		t.Errorf("audit:\n%s", all)
	}

	// --json: one Record a line, the same records.
	js, _ := w.audit(t, exitOK, "lead", "--json")
	var ids []string
	for _, line := range strings.Split(strings.TrimSuffix(js, "\n"), "\n") {
		var r wire.Record
		strict(t, line, &r)
		ids = append(ids, strconv.FormatInt(r.ID, 10))
	}
	if !slices.Equal(ids, col(l, 0)) {
		t.Errorf("--json ids %v, lines %v", ids, col(l, 0))
	}

	// A long history: more than a page (500) and more than the server's
	// span for a filtered read (4096). It ends, nothing twice, nothing lost.
	w.insert(t, 5000, "", "", "server", "noise", `{}`)
	w.call(t, "PATCH", "/api/v1/agents/"+lead, `{"model":"m3"}`, nil)
	all, _ = w.audit(t, exitOK)
	ids = col(lines(all), 0)
	var last int64
	w.db.QueryRow(`SELECT MAX(id) FROM events`).Scan(&last)
	if len(ids) != int(last) || ids[0] != "1" || ids[len(ids)-1] != strconv.FormatInt(last, 10) {
		t.Errorf("audit of %d records: %d lines, %s … %s", last, len(ids), ids[0], ids[len(ids)-1])
	}
	typed, _ = w.audit(t, exitOK, "lead", "--types", "agent_changed")
	if got := col(lines(typed), 6); len(got) != 2 || got[1] != "model m2 → m3" {
		t.Errorf("after the long run: %v", got)
	}
}

// What audit refuses before it calls, and the server's no.
func TestAuditRefusals(t *testing.T) {
	w := newAuditWorld(t)
	w.spawn(t, "lead", "")
	for _, c := range []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"--subtree"}, exitUsage, "--subtree needs an agent"},
		{[]string{"a", "b"}, exitUsage, "usage: factory audit"},
		{[]string{""}, exitUsage, "an empty agent"},
		{[]string{"--after", "-1"}, exitUsage, "--after"},
		{[]string{"--after", "x"}, exitUsage, "usage: factory audit"},
		{[]string{"nope"}, exitNo, "factory: not_found: "},
		{[]string{"--types", ""}, exitNo, "factory: invalid: types:"},
		{[]string{"--types", "a,,b"}, exitNo, "factory: invalid: types:"},
	} {
		code, out, errs := cli(t, w.p, append([]string{"audit"}, c.args...)...)
		if code != c.code || out != "" || !strings.Contains(errs, c.stderr) {
			t.Errorf("audit %q: exit %d, want %d; stdout %q; stderr %q, want %q", c.args, code, c.code, out, errs, c.stderr)
		}
	}
}

// fakeAPI answers /api/v1/agents with agents, /api/v1/agents/<id> with the
// agent of that id in it (else not_found), and /api/v1/records with the
// pages in turn; a page "" is a 502 from a proxy. It notes what it was
// asked: "list" for the list of agents, the agent of each GET /records.
func fakeAPI(t *testing.T, agents string, asked *[]string, pages ...string) string {
	var l wire.AgentList
	json.Unmarshal([]byte(agents), &l)
	n := 0
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id, one := strings.CutPrefix(r.URL.Path, "/api/v1/agents/")
		switch {
		case r.URL.Path == "/api/v1/agents":
			*asked = append(*asked, "list")
			io.WriteString(w, agents)
		case one:
			for _, a := range l.Agents {
				if a.ID == id {
					json.NewEncoder(w).Encode(a)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":{"code":"not_found","message":"no such agent"}}`)
		case r.URL.Path == "/api/v1/records" && n < len(pages) && pages[n] != "":
			*asked = append(*asked, "records?agent="+r.URL.Query().Get("agent"))
			io.WriteString(w, pages[n])
			n++
		default:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(hs.Close)
	return hs.URL
}

func rec(id int) string {
	return fmt.Sprintf(`{"id":%d,"source":"server","at":"2026-11-30T00:00:00Z","type":"x","payload":{}}`, id)
}

const fakeAgents = `{"agents":[{"id":"ag_1","name":"twin"},{"id":"ag_2","name":"twin"},{"id":"ag_3","name":"solo"},{"id":"ag_4","name":"gone","deleted_at":"2026-11-30T00:00:00Z"}]}`

// A server's answer that would read on forever, skip records or is out of
// order is not the API's: 4, nothing printed, never a loop. A page lost
// midway: what came stands, and stderr gives the command that goes on, with
// the agent's id. A name two agents have: 1 and their ids. An agent named
// by its id is found without the list of agents, a deleted one with it.
func TestAuditAgainstBadAnswers(t *testing.T) {
	for _, c := range []struct {
		name   string
		pages  []string
		args   []string
		code   int
		stdout string
		stderr string
		asked  string // what the server was asked, when it matters
	}{
		{"stuck", []string{`{"records":[],"next":0,"end":false}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"backwards", []string{`{"records":[` + rec(2) + `,` + rec(1) + `],"next":2,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"past next", []string{`{"records":[` + rec(3) + `],"next":2,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"null records", []string{`{"records":null,"next":2,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"no filter, records left out", []string{`{"records":[` + rec(1) + `],"next":3,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"no filter, none and moved", []string{`{"records":[],"next":3,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"no filter, whole", []string{`{"records":[` + rec(1) + `,` + rec(2) + `],"next":2,"end":false}`, `{"records":[],"next":2,"end":true}`}, nil, exitOK, "1  ", "", ""},
		{"lost midway", []string{`{"records":[` + rec(1) + `],"next":7,"end":false}`, ""}, []string{"solo", "--types", "x"}, exitNoAnswer, "1  ",
			"go on with: factory audit ag_3 --types x --after 7", ""},
		{"two pages", []string{`{"records":[` + rec(1) + `],"next":7,"end":false}`, `{"records":[],"next":9,"end":false}`, `{"records":[` + rec(10) + `],"next":10,"end":true}`, ""},
			[]string{"solo"}, exitOK, "1  ", "", ""},
		{"by an id", []string{`{"records":[],"next":0,"end":true}`}, []string{"ag_3"}, exitOK, "", "", "records?agent=ag_3"},
		{"by a deleted agent's id", []string{`{"records":[],"next":0,"end":true}`}, []string{"ag_4"}, exitOK, "", "", "list records?agent=ag_4"},
		{"by a name", []string{`{"records":[],"next":0,"end":true}`}, []string{"solo"}, exitOK, "", "", "list records?agent=ag_3"},
		{"a name two agents have", nil, []string{"twin"}, exitNo, "", "2 agents are named \"twin\"; use an id: ag_1, ag_2", ""},
		{"no such agent", nil, []string{"nope"}, exitNo, "", "factory: not_found: no such agent", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked []string
			p := connected(t, fakeAPI(t, fakeAgents, &asked, c.pages...))
			code, out, errs := cli(t, p, append([]string{"audit"}, c.args...)...)
			if code != c.code || !strings.HasPrefix(out, c.stdout) || (c.stdout == "" && out != "") || !strings.Contains(errs, c.stderr) {
				t.Errorf("exit %d, want %d; stdout %q; stderr %q, want %q", code, c.code, out, errs, c.stderr)
			}
			if got := strings.Join(asked, " "); c.asked != "" && got != c.asked {
				t.Errorf("asked %q, want %q", got, c.asked)
			}
		})
	}
}

// required is the list `required: [...]` of a schema in openapi.yaml.
func required(t *testing.T, schema string) []string {
	t.Helper()
	b, err := os.ReadFile("../../proto/api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "\n    "+schema+":\n")
	if !ok {
		t.Fatalf("no schema %s", schema)
	}
	_, rest, _ = strings.Cut(rest, "required: [")
	list, _, _ := strings.Cut(rest, "]")
	return strings.Split(strings.ReplaceAll(list, " ", ""), ",")
}

// Review #64 r1 (and #61 r2 before it): a page or a record with a field
// openapi.yaml requires left out, or with a value it does not allow, is not
// the API's answer. Nothing of it is printed, and the exit is 4, never 0.
func TestAuditTakesOnlyWholeRecords(t *testing.T) {
	page := map[string]any{"records": []any{json.RawMessage(rec(1))}, "next": 1, "end": true}
	var r map[string]any
	json.Unmarshal([]byte(rec(1)), &r)
	bad := map[string]string{}
	for _, k := range required(t, "RecordPage") {
		p := maps.Clone(page)
		delete(p, k)
		b, _ := json.Marshal(p)
		bad["page without "+k] = string(b)
	}
	for _, k := range required(t, "Record") {
		x := maps.Clone(r)
		delete(x, k)
		b, _ := json.Marshal(map[string]any{"records": []any{x}, "next": 1, "end": true})
		bad["record without "+k] = string(b)
	}
	for k, v := range map[string]any{"id": 0, "source": "nobody", "at": "0001-01-01T00:00:00Z", "type": "", "payload": nil} {
		x := maps.Clone(r)
		x[k] = v
		b, _ := json.Marshal(map[string]any{"records": []any{x}, "next": 1, "end": true})
		bad[fmt.Sprintf("record with %s %v", k, v)] = string(b)
	}
	if len(bad) < 13 {
		t.Fatalf("only %d cases: %v", len(bad), bad)
	}
	for name, body := range bad {
		t.Run(name, func(t *testing.T) {
			code, out, errs := cli(t, connected(t, fakeAPI(t, fakeAgents, new([]string), body)), "audit", "--json")
			if code != exitNoAnswer || out != "" {
				t.Errorf("%s: exit %d, stdout %q, stderr %q", body, code, out, errs)
			}
		})
	}
}

// Review #64 r1: the largest record the store keeps, an adapter line of 16
// MiB that the server's JSON writes six times as long (every "<" is
// \u003c), is read, and so is the record after it, in both modes.
func TestAuditReadsTheLargestRecord(t *testing.T) {
	w := newAuditWorld(t)
	big := `{"text":"` + strings.Repeat("<", adapter.MaxLineBytes-1024) + `"}`
	w.insert(t, 1, "", "", "server", "huge", big)
	w.insert(t, 1, "", "", "server", "after_huge", `{}`)
	out, _ := w.audit(t, exitOK, "--types", "huge,after_huge")
	if got := strings.Join(col(lines(out), 5), " "); got != "huge after_huge" {
		t.Errorf("audit: %s", got)
	}
	js, _ := w.audit(t, exitOK, "--types", "huge,after_huge", "--json")
	ls := strings.Split(strings.TrimSuffix(js, "\n"), "\n")
	var r wire.Record
	if len(ls) != 2 || json.Unmarshal([]byte(ls[0]), &r) != nil || len(r.Payload) < adapter.MaxLineBytes-1024 || !strings.Contains(ls[1], `"after_huge"`) {
		t.Errorf("--json: %d lines", len(ls))
	}
}

// Review #64 r1: an agent named by its id is found however long the list
// of agents is; by its name too, up to maxAgentList.
func TestAuditWithALongListOfAgents(t *testing.T) {
	w := newAuditWorld(t)
	instr := strings.Repeat("<", 62000)
	var id string
	for i := range 48 {
		body := fmt.Sprintf(`{"name":"a%d","harness":"pi","model":"m1","instructions":%q,"lifetime":{"type":"standing","pod":"on_demand"}}`, i, instr)
		var a wire.Agent
		w.call(t, "POST", "/api/v1/agents", body, &a)
		id = a.ID
	}
	var l wire.AgentList
	req, _ := http.NewRequest("GET", w.url+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+w.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if json.Unmarshal(raw, &l) != nil || len(raw) <= maxAnswer {
		t.Fatalf("the list is %d bytes, want over %d", len(raw), maxAnswer)
	}
	for _, ref := range []string{id, "a47"} {
		if out, _ := w.audit(t, exitOK, ref); !strings.Contains(out, "  "+id+"  -  agent_created") {
			t.Errorf("audit %s:\n%s", ref, out)
		}
	}
}

// recordLine keeps a record on one line whatever its payload holds.
func TestRecordLine(t *testing.T) {
	r := wire.Record{ID: 5, Agent: "ag_1\n", Source: "server", At: time.Date(2026, 11, 30, 1, 2, 3, 4e6, time.UTC), Type: "agent_changed",
		Payload: json.RawMessage(`{"by":{"type":"system"},"model":{"from":"a\nb","to":"c\u0007"}}`)}
	if got, want := recordLine(r), "5  2026-11-30T01:02:03.004Z  server  ag_1   -  agent_changed  model a b → c "; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	r.Payload = json.RawMessage(`not json`)
	if got := recordLine(r); !bytes.HasSuffix([]byte(got), []byte("agent_changed")) {
		t.Errorf("a payload that does not decode: %q", got)
	}
}
