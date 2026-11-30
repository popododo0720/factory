package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

func ids(evs []domain.Event) []int64 {
	var out []int64
	for _, e := range evs {
		out = append(out, e.ID)
	}
	return out
}

// EventsAfter filters by turn and type; next moves past what the filter left
// out, so a reader never scans those rows again, and never past a record it
// has not been given.
func TestEventsAfterFilter(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created) // 1 agent_created
	for i := range 3 {                     // 2..7: turn_input, turn_state per turn
		send(t, s, t0, turnOf(domain.TurnID(fmt.Sprint("tu_", i)), "ag_1", "x"), domain.CurrentSession{}, "se_1", "")
	}
	for _, c := range []struct {
		after int64
		f     EventFilter
		limit int
		want  []int64
		next  int64
	}{
		{0, EventFilter{}, 100, []int64{1, 2, 3, 4, 5, 6, 7}, 7},
		{0, EventFilter{}, 3, []int64{1, 2, 3}, 3},
		{0, EventFilter{Turn: "tu_1"}, 100, []int64{4, 5}, 7},
		{4, EventFilter{Turn: "tu_1"}, 100, []int64{5}, 7},
		{0, EventFilter{Turn: "tu_1"}, 1, []int64{4}, 4},
		{0, EventFilter{Types: []string{"turn_state"}}, 100, []int64{3, 5, 7}, 7},
		{0, EventFilter{Types: []string{"turn_state", "agent_created"}}, 100, []int64{1, 3, 5, 7}, 7},
		{0, EventFilter{Turn: "tu_2", Types: []string{"turn_input"}}, 100, []int64{6}, 7},
		{0, EventFilter{Turn: "tu_nope"}, 100, nil, 7},
		{0, EventFilter{Types: []string{"nope"}}, 100, nil, 7},
		{7, EventFilter{}, 100, nil, 7},
		{99, EventFilter{}, 100, nil, 99}, // ahead of the store: stays where it is
	} {
		evs, next, err := s.EventsAfter(ctx, c.after, c.f, c.limit)
		if err != nil || !slices.Equal(ids(evs), c.want) || next != c.next {
			t.Errorf("after %d %+v limit %d: %v next %d, %v; want %v next %d", c.after, c.f, c.limit, ids(evs), next, err, c.want, c.next)
		}
	}
	if id, err := s.LastEventID(ctx); err != nil || id != 7 {
		t.Errorf("last %d, %v", id, err)
	}
	if id, err := newStore(t).LastEventID(ctx); err != nil || id != 0 {
		t.Errorf("last of none %d, %v", id, err)
	}
	// A turn's records are read through the index, not the whole log.
	q, args := eventsAfter(0, 7, EventFilter{Turn: "tu_1", Types: []string{"turn_state"}}, 10)
	rows, _ := s.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
	var plan []string
	for rows.Next() {
		var a, b, c int
		var d string
		rows.Scan(&a, &b, &c, &d)
		plan = append(plan, d)
	}
	rows.Close()
	if p := strings.Join(plan, "; "); !strings.Contains(p, "events_turn") || strings.Contains(p, "TEMP B-TREE") {
		t.Errorf("plan %s", p)
	}
}

// One read is bounded: a page ends at pageBytes of payloads (a larger
// record alone is a page), and a read by type looks at scanSpan ids at most,
// next moving to the end of what it looked at.
func TestEventsAfterBounds(t *testing.T) {
	s := newStore(t)
	b, sp := pageBytes, scanSpan
	pageBytes, scanSpan = 100, 10
	t.Cleanup(func() { pageBytes, scanSpan = b, sp })
	put := func(typ string, size int) {
		if _, err := s.db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('', '', 'server', 1, ?, ?)`,
			typ, []byte(`"`+strings.Repeat("x", size-2)+`"`)); err != nil {
			t.Fatal(err)
		}
	}
	put("a", 40)   // 1
	put("a", 40)   // 2
	put("a", 40)   // 3
	put("a", 300)  // 4
	put("a", 10)   // 5
	for range 25 { // 6..30
		put("b", 2)
	}
	put("a", 2) // 31
	for _, c := range []struct {
		after int64
		f     EventFilter
		want  []int64
		next  int64
	}{
		{0, EventFilter{}, []int64{1, 2}, 2},                                // 3 would make 120 bytes: the next page
		{2, EventFilter{}, []int64{3}, 3},                                   // 4 would make 340
		{3, EventFilter{}, []int64{4}, 4},                                   // larger than a page: alone
		{0, EventFilter{Types: []string{"b"}}, []int64{6, 7, 8, 9, 10}, 10}, // 1..10 only
		{10, EventFilter{Types: []string{"b"}}, []int64{11, 12, 13, 14, 15, 16, 17, 18, 19, 20}, 20},
		{20, EventFilter{Types: []string{"a"}}, nil, 30},
		{30, EventFilter{Types: []string{"a"}}, []int64{31}, 31},
	} {
		evs, next, err := s.EventsAfter(ctx, c.after, c.f, 32)
		if err != nil || !slices.Equal(ids(evs), c.want) || next != c.next {
			t.Errorf("after %d %+v: %v next %d, %v; want %v next %d", c.after, c.f, ids(evs), next, err, c.want, c.next)
		}
	}
}

// A read by agent lets through those agents' records only, never a record
// of no agent, and, like a read by type, looks at scanSpan ids at most.
func TestEventsAfterAgents(t *testing.T) {
	s := newStore(t)
	sp := scanSpan
	scanSpan = 10
	t.Cleanup(func() { scanSpan = sp })
	put := func(agent, typ string) {
		if _, err := s.db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES (?, '', 'server', 1, ?, ?)`, agent, typ, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	put("ag_1", "a") // 1
	put("ag_2", "a") // 2
	put("", "a")     // 3: no agent
	put("ag_1", "b") // 4
	put("ag_3", "a") // 5
	for range 10 {   // 6..15
		put("ag_2", "a")
	}
	put("ag_1", "a") // 16
	for _, c := range []struct {
		after int64
		f     EventFilter
		want  []int64
		next  int64
	}{
		{0, EventFilter{Agents: agentSet(1<<62, "ag_1")}, []int64{1, 4}, 10},
		{10, EventFilter{Agents: agentSet(1<<62, "ag_1")}, []int64{16}, 16},
		{0, EventFilter{Agents: agentSet(1<<62, "ag_1", "ag_3")}, []int64{1, 4, 5}, 10},
		{0, EventFilter{Agents: agentSet(1<<62, "ag_1"), Types: []string{"a"}}, []int64{1}, 10},
		{0, EventFilter{Agents: agentSet(1<<62, "ag_nope")}, nil, 10},
		{0, EventFilter{}, []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 16}, // no filter, no span
	} {
		evs, next, err := s.EventsAfter(ctx, c.after, c.f, 32)
		if err != nil || !slices.Equal(ids(evs), c.want) || next != c.next {
			t.Errorf("after %d %+v: %v next %d, %v; want %v next %d", c.after, c.f, ids(evs), next, err, c.want, c.next)
		}
	}
}

func agentSet(asOf int64, ids ...domain.AgentID) *AgentSet { return &AgentSet{ids: ids, asOf: asOf} }

// A read filtered by an agent set looks at no record above the set's AsOf,
// so an agent that joins after the set was read is not stepped over: its
// records come on the next read, with a set read then.
func TestAgentSet(t *testing.T) {
	s := newStore(t)
	sub := func(id, parent domain.AgentID, name string) {
		a := agent(id)
		a.Parent, a.Name = &parent, name
		if err := createAgent(s, a, created); err != nil {
			t.Fatal(err)
		}
	}
	createAgent(s, agent("ag_1"), created) // 1
	o := agent("ag_9")
	o.Name = "other"
	createAgent(s, o, created) // 2
	sub("ag_2", "ag_1", "kid") // 3
	sub("ag_8", "ag_9", "not") // 4
	got, err := s.AgentSet(ctx, "ag_1", true)
	if err != nil || !slices.Equal(got.IDs(), []domain.AgentID{"ag_1", "ag_2"}) || got.AsOf() != 4 {
		t.Fatalf("set %v as of %d, %v", got.IDs(), got.AsOf(), err)
	}
	if one, err := s.AgentSet(ctx, "ag_2", false); err != nil || !slices.Equal(one.IDs(), []domain.AgentID{"ag_2"}) || one.AsOf() != 4 {
		t.Errorf("one %v %d, %v", one.IDs(), one.AsOf(), err)
	}
	if _, err := s.AgentSet(ctx, "ag_nope", true); err != ErrNotFound {
		t.Errorf("no such root: %v", err)
	}
	sub("ag_3", "ag_2", "grandkid") // 5: after the set was read
	evs, next, err := s.EventsAfter(ctx, 0, EventFilter{Agents: &got}, 32)
	if err != nil || !slices.Equal(ids(evs), []int64{1, 3}) || next != 4 {
		t.Errorf("with the old set: %v next %d, %v", ids(evs), next, err)
	}
	now, _ := s.AgentSet(ctx, "ag_1", true)
	evs, next, err = s.EventsAfter(ctx, next, EventFilter{Agents: &now}, 32)
	if err != nil || !slices.Equal(ids(evs), []int64{5}) || next != 5 {
		t.Errorf("read on with a new set: %v next %d, %v", ids(evs), next, err)
	}
}

// An agent set is a read: it does not wait behind another process's write
// (its own busy timeout is 5 s), and what IDs returns is the caller's to
// change, not the set's.
func TestAgentSetIsARead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.db")
	s := open(t, p)
	createAgent(s, agent("ag_1"), created)
	other, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	other.SetMaxOpenConns(1)
	if _, err := other.Exec(`BEGIN IMMEDIATE; UPDATE agents SET model = 'm9'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Exec(`ROLLBACK`) })
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	set, err := s.AgentSet(c, "ag_1", true)
	if err != nil || set.AsOf() != 1 {
		t.Fatalf("while another writes: %+v, %v", set, err)
	}
	set.IDs()[0] = "ag_x"
	if got := set.IDs(); !slices.Equal(got, []domain.AgentID{"ag_1"}) {
		t.Errorf("IDs changed through a copy: %v", got)
	}
}

// The AfterCommit function runs once per commit of a write, after the data
// is visible, and not for a step that wrote nothing.
func TestAfterCommit(t *testing.T) {
	s := newStore(t)
	var n atomic.Int32
	var seen int64
	s.AfterCommit(func() { n.Add(1); s.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM events`).Scan(&seen) })
	createAgent(s, agent("ag_1"), created)
	if n.Load() != 1 {
		t.Fatalf("after spawn: %d", n.Load())
	}
	send(t, s, t0, turnOf("tu_1", "ag_1", "x"), domain.CurrentSession{}, "se_1", "")
	if n.Load() != 2 || seen != 3 {
		t.Errorf("after send: %d, saw %d", n.Load(), seen)
	}
	// Refused steps commit nothing and call nothing.
	createAgent(s, agent("ag_2"), created) // same name: the index refuses it
	s.CreateTurn(ctx, t0, NewTurn{ID: "tu_2", NewSession: "se_2", Agent: "ag_x", From: me, Session: domain.NewSession{}, Input: "x"}, input)
	if n.Load() != 2 {
		t.Errorf("after refusals: %d", n.Load())
	}
	s.AfterCommit(nil)
	send(t, s, t0, turnOf("tu_3", "ag_1", "x"), domain.CurrentSession{}, "se_1", "")
	if n.Load() != 2 {
		t.Errorf("after unset: %d", n.Load())
	}
}

// Every write of the store commits through commit, so none can forget the
// AfterCommit call: tx.Commit appears only there and in migrations, which
// run before the Store exists.
func TestEveryCommitWakes(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	re := regexp.MustCompile(`tx\.Commit\(\)`)
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, line := range strings.Split(string(b), "\n") {
			if re.MatchString(line) {
				n++
				if f != "store.go" || !strings.Contains(line, "if err := tx.Commit(); err != nil {") && !strings.Contains(line, "return false, tx.Commit()") {
					t.Errorf("%s: %s: commit through s.commit", f, strings.TrimSpace(line))
				}
			}
		}
	}
	if n != 2 {
		t.Errorf("%d tx.Commit calls, want commit's and migrateOne's", n)
	}
}
