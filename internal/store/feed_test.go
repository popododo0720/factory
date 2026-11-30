package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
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
	// A turn's records are read through the index, not the whole log; the
	// newest first (EventsBefore) walks the ids down, with no sort of its own.
	for _, c := range []struct {
		f     EventFilter
		order string
		uses  string
	}{
		{EventFilter{Turn: "tu_1", Types: []string{"turn_state"}}, "", "events_turn"},
		{EventFilter{Types: []string{"turn_state"}, Agents: agentSet(1<<62, "ag_1")}, " DESC", "INTEGER PRIMARY KEY"},
		{EventFilter{}, " DESC", "INTEGER PRIMARY KEY"},
	} {
		q, args := eventsIn(0, 7, c.f, 10, c.order)
		rows, _ := s.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
		var plan []string
		for rows.Next() {
			var a, b, c int
			var d string
			rows.Scan(&a, &b, &c, &d)
			plan = append(plan, d)
		}
		rows.Close()
		if p := strings.Join(plan, "; "); !strings.Contains(p, c.uses) || strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%+v%s: plan %s", c.f, c.order, p)
		}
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
	// The same bounds newest first (E1b): next is the last one given when
	// full, else the lowest id looked at, never below 1.
	for _, c := range []struct {
		before int64
		f      EventFilter
		want   []int64
		next   int64
	}{
		{6, EventFilter{}, []int64{5}, 5},                       // 4 would make 310: the next page
		{5, EventFilter{}, []int64{4}, 4},                       // larger than a page: alone
		{4, EventFilter{}, []int64{3, 2}, 2},                    // 1 would make 120
		{2, EventFilter{}, []int64{1}, 1},                       // the end
		{0, EventFilter{Types: []string{"a"}}, []int64{31}, 22}, // 22..31 only
		{22, EventFilter{Types: []string{"a"}}, nil, 12},        // empty, not the end
		{12, EventFilter{Types: []string{"a"}}, []int64{5}, 5},  // 4 would make 310
		{5, EventFilter{Types: []string{"a"}}, []int64{4}, 4},
		{0, EventFilter{Types: []string{"b"}}, []int64{30, 29, 28, 27, 26, 25, 24, 23, 22}, 22},
		{99, EventFilter{}, []int64{31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5}, 5}, // above the store: from its newest
		{1, EventFilter{}, nil, 1}, // nothing below 1
	} {
		evs, next, err := s.EventsBefore(ctx, c.before, c.f, 32)
		if err != nil || !slices.Equal(ids(evs), c.want) || next != c.next {
			t.Errorf("before %d %+v: %v next %d, %v; want %v next %d", c.before, c.f, ids(evs), next, err, c.want, c.next)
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
	// Newest first (E1b), the same: nothing above the set's AsOf, even of
	// an agent in it.
	if _, err := s.db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', '', 'server', 1, 'note', x'7b7d')`); err != nil { // 6
		t.Fatal(err)
	}
	evs, next, err = s.EventsBefore(ctx, 0, EventFilter{Agents: &got}, 32)
	if err != nil || !slices.Equal(ids(evs), []int64{3, 1}) || next != 1 {
		t.Errorf("down with the old set: %v next %d, %v", ids(evs), next, err)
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

// EventsBefore (rationale 4-8, E1b; Shared proof/records_before.py with the
// real store): with the same bounds as EventsAfter, short here, a read from
// the newest (0) down until next is 1 gives, for every filter and limit,
// the ids a read by after gives, reversed: each once, newest first, a page
// within pageBytes or a record alone, next never below 1. Records added
// between two pages never come. An empty store: none, next 1.
func TestEventsBefore(t *testing.T) {
	b, sp := pageBytes, scanSpan
	pageBytes, scanSpan = 1000, 64
	t.Cleanup(func() { pageBytes, scanSpan = b, sp })
	if evs, next, err := newStore(t).EventsBefore(ctx, 0, EventFilter{}, 10); err != nil || evs != nil || next != 1 {
		t.Errorf("empty: %v next %d, %v", ids(evs), next, err)
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	for _, n := range []int{1, 2, 63, 64, 65, 500} {
		s := newStore(t)
		fill := func(k int) {
			for range k {
				size := []int{2, 10, 200, 999, 1000, 1001, 5000}[rnd.IntN(7)]
				if _, err := s.db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES (?, '', 'server', 1, ?, ?)`,
					[]string{"", "ag_a", "ag_b", "ag_c"}[rnd.IntN(4)], []string{"turn_input", "note", "context", "context_change"}[rnd.IntN(4)],
					[]byte(`"`+strings.Repeat("x", size-2)+`"`)); err != nil {
					t.Fatal(err)
				}
			}
		}
		fill(n)
		for _, agents := range [][]domain.AgentID{nil, {"ag_a"}, {"ag_a", "ag_c"}, {"ag_nope"}} {
			for _, types := range [][]string{nil, {"context_change"}, {"note", "context"}} {
				for _, limit := range []int{1, 3, 500} {
					f := EventFilter{Types: types}
					if agents != nil {
						f.Agents = agentSet(1<<62, agents...)
					}
					top, _ := s.LastEventID(ctx) // records added for the cases before are part of it
					var want []int64             // by after, to top
					for after := int64(0); after < top; {
						evs, next, err := s.EventsAfter(ctx, after, f, limit)
						if err != nil {
							t.Fatal(err)
						}
						for _, e := range evs {
							if e.ID <= top {
								want = append(want, e.ID)
							}
						}
						after = next
					}
					slices.Reverse(want)
					var got []int64
					for before, calls := int64(0), 0; ; calls++ {
						evs, next, err := s.EventsBefore(ctx, before, f, limit)
						if err != nil || next < 1 || calls > 100000 {
							t.Fatalf("n %d %v %v %d: before %d: next %d, %v", n, agents, types, limit, before, next, err)
						}
						size := 0
						for i, e := range evs {
							size += len(e.Payload)
							if i > 0 && e.ID >= evs[i-1].ID || len(got) > 0 && e.ID >= got[len(got)-1] {
								t.Fatalf("n %d: not newest first: %v after %v", n, ids(evs), got)
							}
						}
						if size > pageBytes && len(evs) > 1 {
							t.Fatalf("n %d: a page of %d bytes, %d records", n, size, len(evs))
						}
						got = append(got, ids(evs)...)
						if calls < 3 {
							fill(2) // committed between two pages: never read this way
						}
						if next <= 1 {
							break
						}
						before = next
					}
					if !slices.Equal(got, want) {
						t.Fatalf("n %d agents %v types %v limit %d:\n got %v\nwant %v", n, agents, types, limit, got, want)
					}
				}
			}
		}
	}
}
