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
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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

// fakeAPI answers GET /api/v1/agents?name= with one last page of the live
// agents of that name, /api/v1/agents/<id> with the agent of that id, live
// or fakeGone (else not_found), and /api/v1/records with the pages in turn;
// a page "" is a 502 from a proxy. It notes what it was asked: "name=<n>"
// for a page of agents, the agent of each GET /records.
func fakeAPI(t *testing.T, agents []string, asked *[]string, pages ...string) string {
	n := 0
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id, one := strings.CutPrefix(r.URL.Path, "/api/v1/agents/")
		switch {
		case path.Clean(r.URL.Path) != r.URL.Path: // as a Go proxy does
			http.Redirect(w, r, path.Clean(r.URL.Path), http.StatusTemporaryRedirect)
		case r.URL.Path == "/api/v1/agents":
			name := r.URL.Query().Get("name")
			*asked = append(*asked, "name="+name)
			var named []string
			for _, a := range agents {
				var x wire.Agent
				json.Unmarshal([]byte(a), &x)
				if x.Name == name {
					named = append(named, a)
				}
			}
			io.WriteString(w, lastPage(name, named...))
		case one:
			for _, a := range append(slices.Clone(agents), fakeGone) {
				var x wire.Agent
				json.Unmarshal([]byte(a), &x)
				if x.ID == id {
					io.WriteString(w, a)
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

// rec is a server-level record of type x; recBy one of an agent.
func rec(id int) string { return recBy(id, "") }

func recBy(id int, agent string) string {
	return fmt.Sprintf(`{"id":%d,"agent":%q,"source":"server","at":"2026-11-30T00:00:00Z","type":"x","payload":{}}`, id, agent)
}

// fakeAgent is an agent as the API sends it, with every field it requires.
func fakeAgent(id, name, deleted string) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"harness":"pi","model":"m1","instructions":"","lifetime":{"type":"standing","pod":"on_demand"},`+
		`"grants":{"secret_refs":[]},"spawn":{"disposable":"no","standing":"no"},"created_at":"2026-11-30T00:00:00Z"%s}`, id, name, deleted)
}

var (
	// The live agents. No agent has the id ag_5; ag_6 has it as a name.
	fakeAgents = []string{fakeAgent("ag_1", "twin", ""), fakeAgent("ag_2", "twin", ""), fakeAgent("ag_3", "solo", ""),
		fakeAgent("ag_6", "ag_5", ""), fakeAgent("ag_7", ".", "")}
	// fakeGone is a deleted agent: GET /agents/ag_4 has it, ?name= does not.
	fakeGone = fakeAgent("ag_4", "gone", `,"deleted_at":"2026-11-30T01:00:00Z"`)
)

// A server's answer that would read on forever, skip records or is out of
// order is not the API's: 4, nothing printed, never a loop. A page lost
// midway: what came stands, and stderr gives the command that goes on, with
// the agent's id. A name two agents have: 1 and their ids. An id is read
// by id only (a deleted agent's too), never as a name; a name by ?name=.
func TestAuditAgainstBadAnswers(t *testing.T) {
	for _, c := range []struct {
		name   string
		pages  []string
		args   []string
		code   int
		stdout string
		stderr string
		asked  string // what the server was asked, when it matters; "-" nothing
	}{
		{"stuck", []string{`{"records":[],"next":0,"end":false}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"backwards", []string{`{"records":[` + rec(2) + `,` + rec(1) + `],"next":2,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"past next", []string{`{"records":[` + rec(3) + `],"next":2,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"null records", []string{`{"records":null,"next":2,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"no filter, records left out", []string{`{"records":[` + rec(1) + `],"next":3,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"no filter, none and moved", []string{`{"records":[],"next":3,"end":true}`}, nil, exitNoAnswer, "", "not the API's answer", ""},
		{"no filter, whole", []string{`{"records":[` + rec(1) + `,` + rec(2) + `],"next":2,"end":false}`, `{"records":[],"next":2,"end":true}`}, nil, exitOK, "1  ", "", ""},
		{"lost midway", []string{`{"records":[` + recBy(1, "ag_3") + `],"next":7,"end":false}`, ""}, []string{"solo", "--types", "x,it's done"}, exitNoAnswer, "1  ",
			" factory audit ag_3 --types 'x,it'\\''s done' --after 7\n", ""},
		{"two pages", []string{`{"records":[` + recBy(1, "ag_3") + `],"next":7,"end":false}`, `{"records":[],"next":9,"end":false}`, `{"records":[` + recBy(10, "ag_3") + `],"next":10,"end":true}`},
			[]string{"solo"}, exitOK, "1  ", "", ""},
		{"another agent's record", []string{`{"records":[` + recBy(1, "ag_1") + `],"next":1,"end":true}`}, []string{"solo"}, exitNoAnswer, "", "not the API's answer", ""},
		{"a server record for an agent", []string{`{"records":[` + rec(1) + `],"next":1,"end":true}`}, []string{"solo"}, exitNoAnswer, "", "not the API's answer", ""},
		{"another type", []string{`{"records":[` + recBy(1, "ag_3") + `],"next":1,"end":true}`}, []string{"--types", "y"}, exitNoAnswer, "", "not the API's answer", ""},
		{"subtree, a server record", []string{`{"records":[` + rec(1) + `],"next":1,"end":true}`}, []string{"solo", "--subtree"}, exitNoAnswer, "", "not the API's answer", ""},
		{"types, records left out", []string{`{"records":[` + recBy(1, "ag_3") + `],"next":5,"end":true}`}, []string{"--types", "x"}, exitOK, "1  ", "", ""},
		{"subtree, a record below", []string{`{"records":[` + recBy(1, "ag_9") + `],"next":1,"end":true}`}, []string{"solo", "--subtree"}, exitOK, "1  ", "", ""},
		{"an id no agent has, another's name", nil, []string{"ag_5"}, exitNo, "", `"ag_5" was read as an id`, "-"},
		{"the name .", []string{`{"records":[],"next":0,"end":true}`}, []string{"."}, exitOK, "", "", "name=. records?agent=ag_7"},
		{"by an id", []string{`{"records":[],"next":0,"end":true}`}, []string{"ag_3"}, exitOK, "", "", "records?agent=ag_3"},
		{"by a deleted agent's id", []string{`{"records":[],"next":0,"end":true}`}, []string{"ag_4"}, exitOK, "", "", "records?agent=ag_4"},
		{"by a name", []string{`{"records":[],"next":0,"end":true}`}, []string{"solo"}, exitOK, "", "", "name=solo records?agent=ag_3"},
		{"a name two agents have", nil, []string{"twin"}, exitNo, "", "2 agents are named \"twin\": ag_1, ag_2; use an id", "name=twin"},
		{"no such agent", nil, []string{"nope"}, exitNo, "", `factory: not_found: no live agent is named "nope"`, "name=nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked []string
			p := connected(t, fakeAPI(t, fakeAgents, &asked, c.pages...))
			code, out, errs := cli(t, p, append([]string{"audit"}, c.args...)...)
			if code != c.code || !strings.HasPrefix(out, c.stdout) || (c.stdout == "" && out != "") || !strings.Contains(errs, c.stderr) {
				t.Errorf("exit %d, want %d; stdout %q; stderr %q, want %q", code, c.code, out, errs, c.stderr)
			}
			if got := strings.Join(asked, " "); c.asked != "" && got != strings.TrimPrefix(c.asked, "-") {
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
	// Review #64 r2: an adapter record has its pod run and a seq from 1.
	for name, kv := range map[string]map[string]any{
		"adapter record without pod_run": {"source": "adapter", "seq": 1},
		"adapter record with seq 0":      {"source": "adapter", "pod_run": "pr_1", "seq": 0},
	} {
		x := maps.Clone(r)
		maps.Copy(x, kv)
		b, _ := json.Marshal(map[string]any{"records": []any{x}, "next": 1, "end": true})
		bad[name] = string(b)
	}
	if len(bad) < 15 {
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

// Review #64 r1 and r2, rationale 4-6: the largest record the server
// writes (an adapter line of adapter.MaxLineBytes all U+2028, which JSON
// writes as six bytes for three: near api.MaxRecordBytes) is read, and so is
// the record after it, in both modes. That it is the largest, within
// MaxRecordBytes, is the gateway's TestTheLargestRecordFitsMaxRecordBytes.
func TestAuditReadsTheLargestRecord(t *testing.T) {
	w := newAuditWorld(t)
	head := `{"type":"tool_end","turn_id":"tu_1","call_id":"c1","result":"`
	big := head + strings.Repeat("\u2028", (adapter.MaxLineBytes-len(head)-2)/3) + `"}`
	w.insert(t, 1, "", "", "server", "huge", big)
	w.insert(t, 1, "", "", "server", "after_huge", `{}`)
	out, _ := w.audit(t, exitOK, "--types", "huge,after_huge")
	if got := strings.Join(col(lines(out), 5), " "); got != "huge after_huge" {
		t.Errorf("audit: %s", got)
	}
	js, _ := w.audit(t, exitOK, "--types", "huge,after_huge", "--json")
	ls := strings.Split(strings.TrimSuffix(js, "\n"), "\n")
	if len(ls) != 2 || len(ls[0]) < wire.MaxRecordBytes-2<<20 || !strings.Contains(ls[1], `"after_huge"`) {
		t.Errorf("--json: %d lines, the first %d bytes, want near %d", len(ls), len(ls[0]), wire.MaxRecordBytes)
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

// Review #66 follow-up: a context_change the server bounded says what it
// left out: the names it counts instead of listing, a model too long to
// repeat.
func TestRecordLineOfABoundedContextChange(t *testing.T) {
	r := wire.Record{ID: 9, Source: "derived", At: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), Type: wire.RecordContextChange}
	for payload, want := range map[string]string{
		`{"system_prompt_changed":false,"tools_added":["a"],"tools_added_omitted":3,"tools_removed_omitted":2,"model_omitted":true}`: "model changed (names not shown), tools +a (+3 more) (−2 more)",
		`{"system_prompt_changed":true,"tools_removed":["b"],"tools_removed_omitted":1}`:                                             "system prompt changed, tools −b (−1 more)",
		`{"system_prompt_changed":false,"model_from":"m1","model_to":"m2","context_from":3,"context_to":8}`:                          "model m1 → m2",
	} {
		r.Payload = json.RawMessage(payload)
		if got := recordLine(r); !strings.HasSuffix(got, "  context_change  "+want) {
			t.Errorf("%s:\n%q, want it to end %q", payload, got, want)
		}
	}
}

// Review #66 follow-up (#65 r1): a payload is passed as stored, one with a
// key twice, half a surrogate pair or "<old>&" too: audit prints it, in both modes,
// and reads on to the next page. Through the real server, and a page at a
// time.
func TestAuditPassesAPayloadAsStored(t *testing.T) {
	odd := []string{`{"a":1,"a":2}`, `{"t":"\ud800","h":"<old>&"}`} // review #64 r4: "<", ">", "&" as stored, not \u003c
	w := newAuditWorld(t)
	for _, p := range odd {
		w.insert(t, 1, "", "", "server", "odd", p)
	}
	w.insert(t, 1, "", "", "server", "after_odd", `{}`)
	js, _ := w.audit(t, exitOK, "--types", "odd,after_odd", "--json")
	ls := strings.Split(strings.TrimSuffix(js, "\n"), "\n")
	if len(ls) != 3 || !strings.Contains(ls[0], odd[0]) || !strings.Contains(ls[1], odd[1]) || !strings.Contains(ls[2], `"after_odd"`) {
		t.Errorf("--json:\n%s", js)
	}
	out, _ := w.audit(t, exitOK, "--types", "odd,after_odd")
	if got := strings.Join(col(lines(out), 5), " "); got != "odd odd after_odd" {
		t.Errorf("audit: %s", got)
	}
	recOf := func(id int, payload string) string {
		return fmt.Sprintf(`{"id":%d,"source":"server","at":"2026-11-30T00:00:00Z","type":"x","payload":%s}`, id, payload)
	}
	pages := []string{`{"records":[` + recOf(1, odd[0]) + `,` + recOf(2, odd[1]) + `],"next":2,"end":false}`, `{"records":[` + rec(3) + `],"next":3,"end":true}`}
	for _, mode := range [][]string{nil, {"--json"}} {
		code, out, errs := cli(t, connected(t, fakeAPI(t, fakeAgents, new([]string), pages...)), append([]string{"audit"}, mode...)...)
		if code != exitOK || strings.Count(out, "\n") != 3 {
			t.Errorf("%v: exit %d\n%s%s", mode, code, out, errs)
		}
	}
}

// asShell runs line as a POSIX shell does, with vars as its environment,
// up to "factory": what the shell gives the command, its FACTORY_*
// variables and its arguments. A line that does not parse fails the test.
func asShell(t *testing.T, line string, vars map[string]string) (map[string]string, []string) {
	t.Helper()
	dir := t.TempDir()
	show := dir + "/factory"
	script := "#!/bin/sh\nprintf '%s\\n' \"$FACTORY_SERVER_URL\" \"$FACTORY_TOKEN\" \"$FACTORY_CONFIG\"\nfor a; do printf '%s\\n' \"$a\"; done\n"
	if err := os.WriteFile(show, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", line)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	for k, v := range vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh -c %q: %v", line, err)
	}
	ls := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	return map[string]string{"FACTORY_SERVER_URL": ls[0], "FACTORY_TOKEN": ls[1], "FACTORY_CONFIG": ls[2]}, ls[3:]
}

// Reviews #64 r4 and #74 r1, with two real servers A and B: a page of A is
// lost midway (a 502, once), and the command stderr gives, run by a POSIX
// shell as it is printed, in a shell whose environment would otherwise
// reach B, reads the rest of A: with the first, every record of A once and
// none of B. A was reached by the variable pair while FACTORY_CONFIG named
// B; by a FACTORY_CONFIG file while the shell had B's pair; by the default
// file while the default would later be B's. No token is printed.
func TestAuditResumesOnTheServerItRead(t *testing.T) {
	a, b := newAuditWorld(t), newAuditWorld(t)
	a.insert(t, 600, "", "", "server", "of_a", `{}`)
	b.insert(t, 2, "", "", "server", "of_b", `{}`)
	all, _ := a.audit(t, exitOK)
	var lose atomic.Bool
	target, _ := url.Parse(a.url)
	proxy := httputil.NewSingleHostReverseProxy(target)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/records" && r.URL.Query().Get("after") != "0" && lose.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	viaProxy := testEnv(t) // A's connection, through the proxy, in its default file
	if err := saveConn(viaProxy.env, conn{Server: hs.URL, Token: a.tok, Device: "dv_1"}); err != nil {
		t.Fatal(err)
	}
	bPair := map[string]string{"FACTORY_SERVER_URL": b.url, "FACTORY_TOKEN": b.tok}
	for _, c := range []struct {
		name        string
		first       map[string]string // the environment of the first run
		defaultDir  string            // its default config dir
		shell       map[string]string // the shell the printed line runs in
		laterDir    string            // the default config dir then
		pairWording bool
	}{
		{"by the pair, FACTORY_CONFIG is B's", map[string]string{"FACTORY_SERVER_URL": hs.URL, "FACTORY_TOKEN": a.tok, "FACTORY_CONFIG": b.p.configFile()},
			b.p.dir, map[string]string{"FACTORY_SERVER_URL": hs.URL, "FACTORY_TOKEN": a.tok, "FACTORY_CONFIG": b.p.configFile()}, b.p.dir, true},
		{"by FACTORY_CONFIG, the shell has B's pair", map[string]string{"FACTORY_CONFIG": viaProxy.configFile()}, b.p.dir, bPair, b.p.dir, false},
		{"by the default file, later B's", nil, viaProxy.dir, nil, b.p.dir, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := testEnv(t)
			maps.Copy(p.vars, c.first)
			p.env.configDir = func() (string, error) { return c.defaultDir, nil }
			lose.Store(true)
			code, first, errs := cli(t, p, "audit")
			ls := strings.Split(errs, "\n")
			i := slices.IndexFunc(ls, func(l string) bool { return strings.HasPrefix(l, "factory: read up to record 500; go on") })
			if code != exitNoAnswer || len(lines(first)) != auditPage || i < 0 || i+1 >= len(ls) || !strings.HasPrefix(ls[i+1], "  ") ||
				strings.Contains(errs, a.tok) || strings.Contains(ls[i], "FACTORY_SERVER_URL and FACTORY_TOKEN") != c.pairWording {
				t.Fatalf("exit %d, %d lines, stderr %q", code, len(lines(first)), errs)
			}
			vars, args := asShell(t, ls[i+1], c.shell) // the whole line, as copied
			again := testEnv(t)
			maps.Copy(again.vars, vars)
			again.env.configDir = func() (string, error) { return c.laterDir, nil }
			code, rest, errs := cli(t, again, args...)
			if code != exitOK {
				t.Fatalf("going on: exit %d %s", code, errs)
			}
			if got := col(lines(first+rest), 0); !slices.Equal(got, col(lines(all), 0)) || strings.Contains(first+rest, "of_b") {
				t.Errorf("read %d and %d records, want A's %d", len(lines(first)), len(lines(rest)), len(lines(all)))
			}
		})
	}
}

// Review #74 r1: the file a connection came from is the one loadConn read,
// made absolute against the directory the command ran in, a relative
// FACTORY_CONFIG too, and not cleaned ("x/.." stays: a symlink above may
// make it another place); the pair has none.
func TestConnFromIsTheFileRead(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/x", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/c.json", []byte(`{"server":"http://127.0.0.1:1","token":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	p := testEnv(t)
	p.vars["FACTORY_CONFIG"] = "x/../c.json"
	c, err := loadConn(p.env)
	if wd, _ := os.Getwd(); err != nil || c.from != wd+"/x/../c.json" {
		t.Errorf("from %q, %v", c.from, err)
	}
	p.vars["FACTORY_SERVER_URL"], p.vars["FACTORY_TOKEN"] = "http://127.0.0.1:1", "t"
	if c, err := loadConn(p.env); err != nil || c.from != "" {
		t.Errorf("the pair: from %q, %v", c.from, err)
	}
}

// Review #74 r2: a relative FACTORY_CONFIG is put after the working
// directory's physical path, so a link it was reached by, changed later,
// does not move it; from a working directory that is gone the file is still
// read, and no path is claimed.
func TestConnFromIsPhysical(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"a/work", "b/work"} {
		if err := os.MkdirAll(root+"/"+d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(root+"/a/profile.json", []byte(`{"server":"http://a","token":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root+"/a/work", root+"/current"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root + "/current")
	t.Setenv("PWD", root+"/current") // the logical path, as a shell sets it
	p := testEnv(t)
	p.vars["FACTORY_CONFIG"] = "../profile.json"
	c, err := loadConn(p.env)
	phys, _ := filepath.EvalSymlinks(root + "/a/work")
	if err != nil || c.Server != "http://a" || c.from != phys+"/../profile.json" {
		t.Errorf("from %q, %v; want %q", c.from, err, phys+"/../profile.json")
	}
	// The working directory removed: the file is read, from is not known.
	if err := os.MkdirAll(root+"/a/gone", 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root + "/a/gone")
	os.Remove(root + "/a/gone")
	if c, err := loadConn(p.env); err != nil || c.Server != "http://a" || c.from != "" || c.byPair {
		t.Errorf("from a removed directory: %+v, %v", c, err)
	}
}

// Review #74 r2: the line names the server the file must still connect to;
// a path the line cannot carry (unknown, or with a line break) gives the
// cursor only, never half a command.
func TestGoOn(t *testing.T) {
	for _, c := range []struct {
		c    conn
		want string
	}{
		{conn{Server: "http://a", from: "/x/c.json"}, "go on with (the file must still connect to http://a):\n  FACTORY_SERVER_URL= FACTORY_TOKEN= FACTORY_CONFIG=/x/c.json factory audit --after 5\n"},
		{conn{Server: "http://a", byPair: true}, "go on, with the same FACTORY_SERVER_URL and FACTORY_TOKEN set, with:\n  factory audit --after 5\n"},
		{conn{Server: "http://a"}, "no line to copy is given here: go on with --after 5, on the same connection (http://a)\n"},
		{conn{Server: "http://a", from: "/x/a\nb.json"}, "no line to copy is given here: go on with --after 5, on the same connection (http://a)\n"},
	} {
		if got := goOn(c.c, 5, "factory audit --after 5"); got != "factory: read up to record 5; "+c.want {
			t.Errorf("%+v:\n%q", c.c, got)
		}
	}
}

// Review #74 r3: a from that is not the file read (the logical working
// directory's link switched while it was worked out) is not given; a
// password in a server URL given by hand is never printed, nor a URL that
// does not parse.
func TestFromIsTheFileReadOrNone(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"a/work", "b/work"} {
		if err := os.MkdirAll(root+"/"+d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(root+"/"+d+"/../profile.json", []byte(`{"server":"http://`+d[:1]+`","token":"t"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(root + "/a/work")
	testHookWd = func(string) string { return root + "/b/work" }
	t.Cleanup(func() { testHookWd = func(wd string) string { return wd } })
	p := testEnv(t)
	p.vars["FACTORY_CONFIG"] = "../profile.json"
	if c, err := loadConn(p.env); err != nil || c.Server != "http://a" || c.from != "" {
		t.Errorf("a switched link: %+v, %v", c, err)
	}
	for server, shown := range map[string]string{"http://user:pw@a:8080/x": "http://a:8080/x", "http://u:pw@[::1": "the server of that connection"} {
		for _, c := range []conn{{Server: server, from: "/x/c.json"}, {Server: server}} {
			if got := goOn(c, 5, "factory audit --after 5"); strings.Contains(got, "pw") || !strings.Contains(got, shown) {
				t.Errorf("%q: %q", server, got)
			}
		}
	}
}
