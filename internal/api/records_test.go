package api

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

// readAll reads GET /api/v1/records?<query>&after=… page by page until End,
// and returns every record and the number of pages.
func readAll(t *testing.T, c *client, tok, query string, after int64) ([]wire.Record, int64, int) {
	t.Helper()
	var out []wire.Record
	for pages := 1; ; pages++ {
		var p wire.RecordPage
		read(t, c.do("GET", fmt.Sprintf("/api/v1/records?%s&after=%d", query, after), "", bearer(tok)...), http.StatusOK, &p)
		if p.Next < after {
			t.Fatalf("%s after %d: next %d went back", query, after, p.Next)
		}
		out = append(out, p.Records...)
		after = p.Next
		if p.End {
			return out, after, pages
		}
		if pages > 100 {
			t.Fatalf("%s: no end after %d pages", query, pages)
		}
	}
}

// readBack reads GET /api/v1/records?<query>&before=… from before=0, page
// by page until End (rationale 4-8, E1b): newest first within and across
// pages, next never below 1, end exactly when next is 1.
func readBack(t *testing.T, c *client, tok, query string) []wire.Record {
	t.Helper()
	var out []wire.Record
	var before int64
	for pages := 1; ; pages++ {
		var p wire.RecordPage
		read(t, c.do("GET", fmt.Sprintf("/api/v1/records?%s&before=%d", query, before), "", bearer(tok)...), http.StatusOK, &p)
		for _, r := range p.Records {
			if len(out) > 0 && r.ID >= out[len(out)-1].ID || before > 0 && r.ID >= before {
				t.Fatalf("%s before %d: %d not newest first", query, before, r.ID)
			}
			out = append(out, r)
		}
		if p.Next < 1 || p.End != (p.Next == 1) || before > 0 && p.Next >= before {
			t.Fatalf("%s before %d: next %d end %v", query, before, p.Next, p.End)
		}
		if p.End {
			return out
		}
		before = p.Next
		if pages > 100 {
			t.Fatalf("%s: no end after %d pages", query, pages)
		}
	}
}

func recordIDs(recs []wire.Record) []int64 {
	var out []int64
	for _, r := range recs {
		out = append(out, r.ID)
	}
	return out
}

// eventIDs is the ids of the stored records that pass keep.
func eventIDs(evs []domain.Event, keep func(domain.Event) bool) []int64 {
	var out []int64
	for _, e := range evs {
		if keep(e) {
			out = append(out, e.ID)
		}
	}
	return out
}

// Read to the end, a page at a time, the records are the stored ones, each
// once, in order; agent, subtree and types filter.
func TestRecords(t *testing.T) {
	f, c, tok, _, lead := streams(t)
	var kid, other wire.Agent
	read(t, c.do("POST", "/api/v1/agents", `{"parent":"`+lead.ID+`","name":"kid","lifetime":{"type":"standing","pod":"on_demand"}}`, bearer(tok)...), http.StatusCreated, &kid)
	read(t, c.do("POST", "/api/v1/agents", strings.Replace(rootBody, "lead", "other", 1), bearer(tok)...), http.StatusCreated, &other)
	for _, a := range []wire.Agent{lead, kid, other, lead} {
		read(t, c.do("POST", "/api/v1/agents/"+a.ID+"/turns", `{"input":"hi"}`, bearer(tok)...), http.StatusCreated, nil)
	}
	all := f.records(t)
	if len(all) < 12 {
		t.Fatalf("only %d records", len(all))
	}
	for _, c2 := range []struct {
		query string
		keep  func(domain.Event) bool
	}{
		{"limit=3", func(domain.Event) bool { return true }},
		{"", func(domain.Event) bool { return true }},
		{"agent=" + lead.ID, func(e domain.Event) bool { return e.Agent == domain.AgentID(lead.ID) }},
		{"agent=" + lead.ID + "&subtree=false&limit=1", func(e domain.Event) bool { return e.Agent == domain.AgentID(lead.ID) }},
		{"agent=" + lead.ID + "&subtree=true&limit=2", func(e domain.Event) bool {
			return e.Agent == domain.AgentID(lead.ID) || e.Agent == domain.AgentID(kid.ID)
		}},
		{"agent=" + kid.ID + "&subtree=true", func(e domain.Event) bool { return e.Agent == domain.AgentID(kid.ID) }},
		{"types=turn_input,device_paired&limit=2", func(e domain.Event) bool { return e.Type == "turn_input" || e.Type == "device_paired" }},
		{"agent=" + other.ID + "&types=turn_state", func(e domain.Event) bool { return e.Agent == domain.AgentID(other.ID) && e.Type == "turn_state" }},
		{"agent=" + other.ID + "&types=nope", func(domain.Event) bool { return false }},
		{"unknown=1", func(domain.Event) bool { return true }}, // ignored
	} {
		got, next, _ := readAll(t, c, tok, c2.query, 0)
		want := eventIDs(all, c2.keep)
		if !slices.Equal(recordIDs(got), want) || next != all[len(all)-1].ID {
			t.Errorf("%s: %v next %d, want %v next %d", c2.query, recordIDs(got), next, want, all[len(all)-1].ID)
		}
		// Read down from the newest: the same, reversed (E1b).
		back := recordIDs(readBack(t, c, tok, c2.query))
		slices.Reverse(back)
		if !slices.Equal(back, want) {
			t.Errorf("%s before: %v reversed, want %v", c2.query, back, want)
		}
	}
	// A record as the streams send it.
	var p wire.RecordPage
	read(t, c.do("GET", "/api/v1/records?types=device_paired", "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 1 || p.Records[0].Agent != "" || p.Records[0].Source != "server" || p.Records[0].ID != all[0].ID || !p.End {
		t.Errorf("device_paired %+v", p)
	}
	// None: [] and not null; after the newest: end, next stays.
	resp := c.do("GET", fmt.Sprintf("/api/v1/records?after=%d", all[len(all)-1].ID+5), "", bearer(tok)...)
	b, _ := io.ReadAll(resp.Body)
	if want := fmt.Sprintf(`{"records":[],"next":%d,"end":true}`+"\n", all[len(all)-1].ID+5); resp.StatusCode != 200 ||
		string(b) != want || resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("%d %s, want %s", resp.StatusCode, b, want)
	}
	// limit: 500 at most.
	read(t, c.do("GET", "/api/v1/records?limit=1", "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 1 || p.Next != all[0].ID || p.End {
		t.Errorf("limit=1 %+v", p)
	}
	read(t, c.do("GET", "/api/v1/records?limit=500", "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != len(all) || !p.End {
		t.Errorf("limit=500: %d records, end %v", len(p.Records), p.End)
	}
	// Nothing below: next 1, not 0 ("from the newest" again), and the end.
	for _, q := range []string{"before=1", "before=0&types=nope", "before=0&agent=" + other.ID + "&types=nope"} {
		resp := c.do("GET", "/api/v1/records?"+q, "", bearer(tok)...)
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(b) != `{"records":[],"next":1,"end":true}`+"\n" {
			t.Errorf("%s: %d %s", q, resp.StatusCode, b)
		}
	}
	// Above the newest: from the newest. A record added since is not read
	// down to (its id is above): Follow has it.
	read(t, c.do("GET", fmt.Sprintf("/api/v1/records?before=%d&limit=1", all[len(all)-1].ID+5), "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 1 || p.Records[0].ID != all[len(all)-1].ID || p.Next != p.Records[0].ID || p.End {
		t.Errorf("before above the newest: %+v", p)
	}
	read(t, c.do("POST", "/api/v1/agents/"+lead.ID+"/turns", `{"input":"later"}`, bearer(tok)...), http.StatusCreated, nil)
	read(t, c.do("GET", fmt.Sprintf("/api/v1/records?before=%d&limit=500", p.Next), "", bearer(tok)...), http.StatusOK, &p)
	if got := recordIDs(p.Records); len(got) != len(all)-1 || got[0] != all[len(all)-2].ID || !p.End {
		t.Errorf("read on down after a new record: %v end %v", got, p.End)
	}
}

// Who may come before what; every parameter once, in its form.
func TestRecordsRefusals(t *testing.T) {
	f, c, tok, _, a := streams(t)
	_, pod, err := f.svc.NewPodRun(ctx, domain.AgentID(a.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	var other wire.Agent
	read(t, c.do("POST", "/api/v1/agents", strings.Replace(rootBody, "lead", "other", 1), bearer(tok)...), http.StatusCreated, &other)
	var podPage wire.RecordPage
	read(t, c.do("GET", "/api/v1/records", "", bearer(pod)...), http.StatusOK, &podPage)
	for _, r := range podPage.Records {
		if r.Agent != a.ID {
			t.Errorf("pod records leaked %s: %+v", r.Agent, r)
		}
	}
	read(t, c.do("GET", "/api/v1/records?agent="+a.ID, "", bearer(pod)...), http.StatusOK, nil)
	for _, c2 := range []struct {
		query, token string
		status       int
		code         wire.ErrorCode
	}{
		{"", "", 401, wire.ErrUnauthenticated},
		{"", "nope", 401, wire.ErrUnauthenticated},
		{"agent=" + other.ID, pod, 403, wire.ErrForbidden},
		{"agent=ag_nope", pod, 403, wire.ErrForbidden},
		{"limit=0", pod, 400, wire.ErrInvalid},
		{"agent=ag_nope", tok, 404, wire.ErrNotFound},
		{"agent=ag_nope&subtree=true", tok, 404, wire.ErrNotFound},
		{"agent=", tok, 400, wire.ErrInvalid},
		{"agent=" + a.ID + "&agent=" + a.ID, tok, 400, wire.ErrInvalid},
		{"subtree=true", tok, 400, wire.ErrInvalid},
		{"agent=" + a.ID + "&subtree=yes", tok, 400, wire.ErrInvalid},
		{"agent=" + a.ID + "&subtree=", tok, 400, wire.ErrInvalid},
		{"after=-1", tok, 400, wire.ErrInvalid},
		{"after=01", tok, 400, wire.ErrInvalid},
		{"after=x", tok, 400, wire.ErrInvalid},
		{"after=", tok, 400, wire.ErrInvalid},
		{"after=1&after=2", tok, 400, wire.ErrInvalid},
		{"after=9223372036854775808", tok, 400, wire.ErrInvalid},
		{"before=-1", tok, 400, wire.ErrInvalid},
		{"before=01", tok, 400, wire.ErrInvalid},
		{"before=", tok, 400, wire.ErrInvalid},
		{"before=1&before=2", tok, 400, wire.ErrInvalid},
		{"before=9223372036854775808", tok, 400, wire.ErrInvalid},
		{"before=0&after=0", tok, 400, wire.ErrInvalid}, // E1b: one way or the other
		{"after=5&before=9", tok, 400, wire.ErrInvalid},
		{"limit=0", tok, 400, wire.ErrInvalid},
		{"limit=501", tok, 400, wire.ErrInvalid},
		{"limit=+5", tok, 400, wire.ErrInvalid},
		{"types=", tok, 400, wire.ErrInvalid},
		{"types=a,,b", tok, 400, wire.ErrInvalid},
		{"types=a%zz", tok, 400, wire.ErrInvalid},
		{"types=" + strings.Repeat("a,", maxTypes) + "a", tok, 400, wire.ErrInvalid},
	} {
		var h []string
		if c2.token != "" {
			h = bearer(c2.token)
		}
		failure(t, c.do("GET", "/api/v1/records?"+c2.query, "", h...), c2.status, c2.code)
	}
	resp := c.do("POST", "/api/v1/records", "", bearer(tok)...)
	if resp.Header.Get("Allow") != "GET" {
		t.Errorf("Allow %q", resp.Header.Get("Allow"))
	}
	failure(t, resp, http.StatusMethodNotAllowed, wire.ErrInvalid)
	var p wire.RecordPage
	read(t, c.do("GET", "/api/v1/records?after=9223372036854775807&limit=500", "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 0 || !p.End {
		t.Errorf("after the largest id: %+v", p)
	}
}

// A filter that lets nothing through, over more than one span of ids: an
// empty page, next moved on, not the end; read on, the end. An agent's
// records on both sides of a long run of others' come, and nothing else.
func TestRecordsOverManyIDs(t *testing.T) {
	f, c, tok, _, a := streams(t)
	db := sql2(t, f)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	const noise = 5000 // more than the store's span of 4096
	for range noise {
		if _, err := tx.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('', '', 'server', 1, 'noise', ?)`, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	read(t, c.do("GET", "/api/v1/records", "", bearer(tok)...), http.StatusOK, nil)
	read(t, c.do("POST", "/api/v1/agents/"+a.ID+"/turns", `{"input":"hi"}`, bearer(tok)...), http.StatusCreated, nil)
	all := f.records(t) // the first 100
	last, _ := f.svc.LastRecord(ctx, mustHuman(t, f, tok))

	var p wire.RecordPage
	read(t, c.do("GET", "/api/v1/records?types=nope", "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 0 || p.End || p.Next != 4096 {
		t.Errorf("first page %+v", p)
	}
	read(t, c.do("GET", fmt.Sprintf("/api/v1/records?types=nope&after=%d", p.Next), "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 0 || !p.End || p.Next != last {
		t.Errorf("second page %+v, last %d", p, last)
	}
	// Down from the newest, the same span: an empty page that is not the
	// end, then the end at 1.
	read(t, c.do("GET", "/api/v1/records?types=nope&before=0", "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 0 || p.End || p.Next != last-4096+1 {
		t.Errorf("first page down %+v, last %d", p, last)
	}
	read(t, c.do("GET", fmt.Sprintf("/api/v1/records?types=nope&before=%d", p.Next), "", bearer(tok)...), http.StatusOK, &p)
	if len(p.Records) != 0 || !p.End || p.Next != 1 {
		t.Errorf("second page down %+v", p)
	}
	if down := typesOf(readBack(t, c, tok, "agent="+a.ID)); down != "turn_state turn_input agent_created" {
		t.Errorf("down: %s", down)
	}
	got, _, pages := readAll(t, c, tok, "agent="+a.ID, 0)
	var created []int64
	for _, e := range all {
		if e.Agent == domain.AgentID(a.ID) {
			created = append(created, e.ID)
		}
	}
	if types := typesOf(got); pages != 2 || types != "agent_created turn_input turn_state" || got[0].ID != created[0] || got[1].ID <= noise {
		t.Errorf("%d pages: %s %v", pages, types, recordIDs(got))
	}
}

// A record committed while a reader pages comes on a later page, or, when
// it came after the end, on reading again from next: never skipped.
func TestRecordsCommittedWhileReading(t *testing.T) {
	_, c, tok, _, a := streams(t)
	send := func(input string) {
		read(t, c.do("POST", "/api/v1/agents/"+a.ID+"/turns", `{"input":"`+input+`"}`, bearer(tok)...), http.StatusCreated, nil)
	}
	page := func(after int64) wire.RecordPage {
		var p wire.RecordPage
		read(t, c.do("GET", fmt.Sprintf("/api/v1/records?agent=%s&limit=1&after=%d", a.ID, after), "", bearer(tok)...), http.StatusOK, &p)
		return p
	}
	send("one")
	p := page(0) // agent_created
	if len(p.Records) != 1 || p.End {
		t.Fatalf("first %+v", p)
	}
	send("two") // committed while reading
	got := p.Records
	for !p.End {
		p = page(p.Next)
		got = append(got, p.Records...)
	}
	if types := typesOf(got); types != "agent_created turn_input turn_state turn_input turn_state" {
		t.Errorf("read while sending: %s", types)
	}
	send("three") // after the end
	rest, _, _ := readAll(t, c, tok, "agent="+a.ID, p.Next)
	if types := typesOf(rest); types != "turn_input turn_state" || rest[0].ID <= got[len(got)-1].ID {
		t.Errorf("read again after the end: %s", types)
	}
}

func typesOf(recs []wire.Record) string {
	var l []string
	for _, r := range recs {
		l = append(l, r.Type)
	}
	return strings.Join(l, " ")
}

func mustHuman(t *testing.T, f *fixture, tok string) domain.Principal {
	t.Helper()
	by, err := f.svc.Authenticate(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	return by
}

// AgentSet is the agent and every agent below it, and not another tree's.
func TestAgentSet(t *testing.T) {
	f := newFixture(t)
	rules := testRules
	rules.Limits.MaxDepth = 3
	f.svc = New(f.st, rules, f.clk.now, nil)
	_, _, by := f.first(t, "laptop")
	spawn := func(body string) domain.AgentID {
		a, err := f.svc.Spawn(ctx, by, spawnReq(t, body))
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	child := func(parent domain.AgentID, name string) domain.AgentID {
		return spawn(`{"parent":"` + string(parent) + `","name":"` + name + `","lifetime":{"type":"standing","pod":"on_demand"}}`)
	}
	lead := spawn(rootBody)
	other := spawn(strings.Replace(rootBody, "lead", "other", 1))
	kid := child(lead, "kid")
	grandkid := child(kid, "grandkid")
	kid2 := child(lead, "kid2")
	child(other, "elsewhere")
	last, _ := f.svc.LastRecord(ctx, by)
	got, err := f.svc.AgentSet(ctx, by, lead, true)
	want := []domain.AgentID{lead, kid, kid2, grandkid}
	slices.Sort(want[1:3]) // siblings by id
	if err != nil || !slices.Equal(got.IDs(), want) || got.AsOf() != last {
		t.Fatalf("set of lead %v as of %d, %v; want %v as of %d", got.IDs(), got.AsOf(), err, want, last)
	}
	if got, err := f.svc.AgentSet(ctx, by, lead, false); err != nil || !slices.Equal(got.IDs(), []domain.AgentID{lead}) {
		t.Errorf("lead alone %v, %v", got.IDs(), err)
	}
	if got, err := f.svc.AgentSet(ctx, by, grandkid, true); err != nil || !slices.Equal(got.IDs(), []domain.AgentID{grandkid}) {
		t.Errorf("set of a leaf %v, %v", got.IDs(), err)
	}
	if _, err := f.svc.AgentSet(ctx, by, "ag_nope", true); code(t, err) != wire.ErrNotFound {
		t.Errorf("no such agent: %v", err)
	}
	if got, err := f.svc.AgentSet(ctx, domain.AgentPrincipal(lead), lead, true); err != nil || !slices.Equal(got.IDs(), want) {
		t.Errorf("agent own subtree: %v, %v", got, err)
	}
	if _, err := f.svc.AgentSet(ctx, domain.AgentPrincipal(lead), other, true); code(t, err) != wire.ErrForbidden {
		t.Errorf("agent other subtree: %v", err)
	}
	if _, err := f.svc.AgentSet(ctx, domain.AgentPrincipal(lead), "ag_nope", true); code(t, err) != wire.ErrForbidden {
		t.Errorf("agent unknown target: %v", err)
	}
}

// A child made after the page read its agent set, and before the page
// itself is read, is not stepped over (Quench PR #60 r1): the page looks no
// further than the set's id, and reading on from next gets the child's
// agent_created.
func TestRecordsChildMadeWhileReading(t *testing.T) {
	f, c, tok, by, lead := streams(t)
	var kid domain.Agent
	hook := func() {
		f.st.beforeEvents.Store(nil)
		var err error
		kid, err = f.svc.Spawn(ctx, by, spawnReq(t, `{"parent":"`+lead.ID+`","name":"kid","lifetime":{"type":"standing","pod":"on_demand"}}`))
		if err != nil {
			t.Error(err)
		}
	}
	f.st.beforeEvents.Store(&hook)
	got, next, _ := readAll(t, c, tok, "agent="+lead.ID+"&subtree=true", 0)
	if types := typesOf(got); kid.ID == "" || types != "agent_created" || got[0].Agent != lead.ID {
		t.Fatalf("read while a child was made: %s %+v", types, got)
	}
	more, _, _ := readAll(t, c, tok, "agent="+lead.ID+"&subtree=true", next)
	if types := typesOf(more); types != "agent_created" || more[0].Agent != string(kid.ID) {
		t.Errorf("read again from next %d: %s %+v", next, types, more)
	}
}

// Read down (E1b), a page ends at 1 MiB of payloads as it does reading up:
// before the record that would bring it over, and a record larger than
// that is a page alone.
func TestRecordsBeforeByteBound(t *testing.T) {
	f, c, tok, _, _ := streams(t)
	db := sql2(t, f)
	var ids []int64
	for _, size := range []int{600 << 10, 600 << 10, 2 << 20, 10} {
		r, err := db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('', '', 'server', 1, 'big', ?)`,
			[]byte(`"`+strings.Repeat("x", size-2)+`"`))
		if err != nil {
			t.Fatal(err)
		}
		id, _ := r.LastInsertId()
		ids = append(ids, id)
	}
	var pages [][]int64
	for before := int64(0); ; {
		var p wire.RecordPage
		read(t, c.do("GET", fmt.Sprintf("/api/v1/records?types=big&limit=500&before=%d", before), "", bearer(tok)...), http.StatusOK, &p)
		if len(p.Records) > 0 {
			pages = append(pages, recordIDs(p.Records))
		}
		if p.End {
			break
		}
		before = p.Next
	}
	want := [][]int64{{ids[3]}, {ids[2]}, {ids[1]}, {ids[0]}} // 10 B then 2 MiB would be over; 2 MiB alone; 600+600 KiB over
	if fmt.Sprint(pages) != fmt.Sprint(want) {
		t.Errorf("pages %v, want %v", pages, want)
	}
}
