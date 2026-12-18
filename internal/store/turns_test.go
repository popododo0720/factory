package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/towire"
)

var me = domain.UserPrincipal("dv_1")

func turnOf(id domain.TurnID, to domain.AgentID, input string) domain.Turn {
	return domain.Turn{ID: id, Agent: to, From: me, Input: input}
}

// input is the prepare internal/api passes when it allows the turn.
func input(_ domain.Agent, t domain.Turn, _ domain.Tree) (json.RawMessage, error) {
	return json.Marshal(towire.TurnInput(t))
}

func create(s *Store, at time.Time, tu domain.Turn, ref domain.SessionRef, se domain.SessionID, key string) (domain.Turn, bool, error) {
	return s.CreateTurn(ctx, at, NewTurn{ID: tu.ID, NewSession: se, Agent: tu.Agent, From: tu.From, ParentTurn: tu.ParentTurn, Session: ref, Input: tu.Input, Key: key}, input)
}

func send(t *testing.T, s *Store, at time.Time, tu domain.Turn, ref domain.SessionRef, se domain.SessionID, key string) domain.Turn {
	t.Helper()
	got, made, err := create(s, at, tu, ref, se, key)
	if err != nil || !made {
		t.Fatalf("CreateTurn %s: %v, made %v", tu.ID, err, made)
	}
	return got
}

// A turn is made Queued{""} with turn_input and turn_state, both on the turn,
// and reads back as it was returned.
func TestCreateTurn(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	got := send(t, s, t0, turnOf("tu_1", "ag_1", "hello there\nsecond line"), domain.CurrentSession{}, "se_1", "")
	want := domain.Turn{ID: "tu_1", Session: "se_1", Agent: "ag_1", From: me, Input: "hello there\nsecond line", State: domain.Queued{}, CreatedAt: t0}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("returned %+v", got)
	}
	if back, err := s.Turn(ctx, "tu_1"); err != nil || !reflect.DeepEqual(back, want) {
		t.Errorf("reads back %+v, %v", back, err)
	}
	evs := all(t, s)[1:] // after agent_created
	if len(evs) != 2 {
		t.Fatalf("%d records", len(evs))
	}
	for i, w := range []struct{ typ, payload string }{
		{"turn_input", `{"from":{"type":"user","device":"dv_1"},"session":"se_1","input":"hello there\nsecond line"}`},
		{"turn_state", `{"state":{"type":"queued","reason":""}}`},
	} {
		if e := evs[i]; e.Type != w.typ || string(e.Payload) != w.payload || e.Agent != "ag_1" || e.Turn != "tu_1" || e.Source != domain.SourceServer || !e.At.Equal(t0) {
			t.Errorf("record %d: %+v %s", i, e, e.Payload)
		}
	}
	var title string
	s.db.QueryRow(`SELECT title FROM sessions WHERE id = 'se_1'`).Scan(&title)
	if title != "hello there" {
		t.Errorf("title %q", title)
	}
	if _, err := s.Turn(ctx, "tu_x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown turn: %v", err)
	}
}

// CurrentSession is the newest session or a new one; NewSession always a new
// one; ThisSession one of the agent's.
func TestSessions(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	b := agent("ag_2")
	b.Name = "b"
	createAgent(s, b, created)
	at := t0
	next := func() time.Time { at = at.Add(time.Second); return at }
	for _, c := range []struct {
		id    domain.TurnID
		to    domain.AgentID
		ref   domain.SessionRef
		newID domain.SessionID
		want  domain.SessionID
	}{
		{"tu_1", "ag_1", domain.CurrentSession{}, "se_1", "se_1"}, // none yet: a new one
		{"tu_2", "ag_1", domain.CurrentSession{}, "se_x", "se_1"},
		{"tu_3", "ag_1", domain.NewSession{}, "se_2", "se_2"},
		{"tu_4", "ag_1", domain.CurrentSession{}, "se_x", "se_2"}, // the newest
		{"tu_5", "ag_1", domain.ThisSession{ID: "se_1"}, "se_x", "se_1"},
		{"tu_6", "ag_2", domain.CurrentSession{}, "se_3", "se_3"}, // ag_1's are not ag_2's
	} {
		if got := send(t, s, next(), turnOf(c.id, c.to, "x"), c.ref, c.newID, ""); got.Session != c.want {
			t.Errorf("%s: session %s, want %s", c.id, got.Session, c.want)
		}
	}
	n := len(all(t, s))
	for _, ref := range []domain.SessionRef{domain.ThisSession{ID: "se_3"}, domain.ThisSession{ID: "se_nope"}} {
		if _, _, err := create(s, next(), turnOf("tu_9", "ag_1", "x"), ref, "se_x", ""); !errors.Is(err, ErrNotFound) {
			t.Errorf("%+v: %v", ref, err)
		}
	}
	if _, _, err := create(s, next(), turnOf("tu_9", "ag_1", "x"), nil, "se_x", ""); err == nil {
		t.Error("a nil ref")
	}
	if len(all(t, s)) != n || count(t, s, "sessions") != 3 {
		t.Error("a refused turn wrote something")
	}
}

// The same key from the same sender returns the first turn and writes
// nothing; another sender, or no key, makes a new one.
func TestSendKey(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	first := send(t, s, t0, turnOf("tu_1", "ag_1", "x"), domain.NewSession{}, "se_1", "k")
	n := len(all(t, s))
	again, made, err := create(s, t0.Add(time.Second), turnOf("tu_2", "ag_1", "y"), domain.NewSession{}, "se_2", "k")
	if err != nil || made || !reflect.DeepEqual(again, first) || len(all(t, s)) != n || count(t, s, "sessions") != 1 {
		t.Errorf("repeat: %+v made %v, %v", again, made, err)
	}
	other := turnOf("tu_3", "ag_1", "x")
	other.From = domain.UserPrincipal("dv_2")
	send(t, s, t0, other, domain.CurrentSession{}, "se_x", "k")
	send(t, s, t0, turnOf("tu_4", "ag_1", "x"), domain.CurrentSession{}, "se_x", "")
	send(t, s, t0, turnOf("tu_5", "ag_1", "x"), domain.CurrentSession{}, "se_x", "")
	// After the agent is deleted the answer is still the first turn.
	s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = 'ag_1'`)
	if again, made, err := create(s, t0, turnOf("tu_6", "ag_1", "x"), domain.CurrentSession{}, "se_x", "k"); err != nil || made || again.ID != "tu_1" {
		t.Errorf("repeat after delete: %+v made %v, %v", again, made, err)
	}
	if n := count(t, s, "turns"); n != 4 {
		t.Errorf("%d turns", n)
	}
}

// Same key at once, through two Stores on one file: one turn.
func TestSendKeyUnderRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	a, b := open(t, path), open(t, path)
	createAgent(a, agent("ag_1"), created)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		made int
	)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := []*Store{a, b}[i%2]
			_, m, err := create(s, t0, turnOf(domain.TurnID(fmt.Sprint("tu_", i)), "ag_1", "x"), domain.NewSession{}, domain.SessionID(fmt.Sprint("se_", i)), "k")
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			if m {
				made++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if made != 1 || count(t, a, "turns") != 1 || count(t, a, "sessions") != 1 {
		t.Errorf("made %d", made)
	}
}

// What CreateTurn refuses writes nothing. prepare sees the target as
// stored, deleted too, and its error comes back as it is.
func TestCreateTurnRefusals(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	gone := agent("ag_2")
	gone.Name = "gone"
	createAgent(s, gone, created)
	s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = 'ag_2'`)
	send(t, s, t0, turnOf("tu_1", "ag_1", "x"), domain.NewSession{}, "se_1", "")
	n := len(all(t, s))
	nobody := turnOf("tu_2", "ag_1", "x")
	nobody.From = domain.Principal{}
	for name, c := range map[string]struct {
		tu   domain.Turn
		at   time.Time
		want error
	}{
		"unknown agent": {turnOf("tu_2", "ag_x", "x"), t0, ErrNotFound},
		"nobody":        {nobody, t0, nil},
		"no time":       {turnOf("tu_2", "ag_1", "x"), time.Time{}, errTime},
		"id taken":      {turnOf("tu_1", "ag_1", "x"), t0, nil}, // after the new session was made: it goes too
	} {
		_, _, err := create(s, c.at, c.tu, domain.NewSession{}, "se_2", "")
		if err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	no := errors.New("no")
	var seen []domain.Agent
	refuse := func(a domain.Agent, tu domain.Turn, _ domain.Tree) (json.RawMessage, error) {
		seen = append(seen, a)
		if tu.Session != "se_2" || tu.ID != "tu_2" || !tu.CreatedAt.Equal(t0) {
			t.Errorf("prepare sees %+v", tu)
		}
		return nil, no
	}
	for _, to := range []domain.AgentID{"ag_1", "ag_2"} {
		if _, _, err := s.CreateTurn(ctx, t0, NewTurn{ID: "tu_2", NewSession: "se_2", Agent: to, From: me, Session: domain.NewSession{}, Input: "x"}, refuse); err != no {
			t.Errorf("%s: %v", to, err)
		}
	}
	if len(seen) != 2 || seen[1].DeletedAt == nil || !reflect.DeepEqual(seen[0], agent("ag_1")) {
		t.Errorf("prepare saw %+v", seen)
	}
	bad := func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
		return json.RawMessage(`[]`), nil
	}
	if _, _, err := s.CreateTurn(ctx, t0, NewTurn{ID: "tu_2", NewSession: "se_2", Agent: "ag_1", From: me, Session: domain.NewSession{}, Input: "x"}, bad); err == nil {
		t.Error("a payload that is no object")
	}
	if len(all(t, s)) != n || count(t, s, "sessions") != 1 || count(t, s, "turns") != 1 {
		t.Error("a refusal wrote something")
	}
	// A repeat key does not call prepare.
	send(t, s, t0, turnOf("tu_3", "ag_1", "x"), domain.CurrentSession{}, "se_x", "k")
	if _, made, err := s.CreateTurn(ctx, t0, NewTurn{ID: "tu_4", NewSession: "se_x", Agent: "ag_1", From: me, Session: domain.CurrentSession{}, Input: "x", Key: "k"}, refuse); err != nil || made || len(seen) != 2 {
		t.Errorf("repeat: made %v, %v, prepare called %d", made, err, len(seen))
	}
}

// setTurnState writes the row and one turn_state record; a done turn takes
// no change, and the failed step writes nothing.
func TestSetTurnState(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	tu := send(t, s, t0, turnOf("tu_1", "ag_1", "x"), domain.NewSession{}, "se_1", "")
	end := t0.Add(time.Minute)
	for _, c := range []struct {
		to      domain.TurnState
		payload string
	}{
		{domain.Queued{Reason: domain.WaitPod}, `{"state":{"type":"queued","reason":"pod_starting"}}`},
		{domain.Running{StartedAt: t0.Add(time.Second)}, `{"state":{"type":"running","started_at":"2026-11-25T10:00:01.123456789Z"}}`},
		{domain.Done{Outcome: domain.Completed, FinalText: "hi", EndedAt: end}, `{"state":{"type":"done","outcome":"completed","final_text":"hi","error":"","ended_at":"2026-11-25T10:01:00.123456789Z"}}`},
	} {
		if err := step(s, tu, c.to, end); err != nil {
			t.Fatalf("%T: %v", c.to, err)
		}
		if got, _ := s.Turn(ctx, "tu_1"); !reflect.DeepEqual(got.State, c.to) {
			t.Errorf("%T: row %+v", c.to, got.State)
		}
		evs := all(t, s)
		if e := evs[len(evs)-1]; e.Type != "turn_state" || string(e.Payload) != c.payload || e.Turn != "tu_1" || !e.At.Equal(end) {
			t.Errorf("%T: record %+v %s", c.to, e, e.Payload)
		}
	}
	n := len(all(t, s))
	for _, to := range []domain.TurnState{domain.Queued{}, domain.Done{Outcome: domain.Failed, EndedAt: end}} {
		if err := step(s, tu, to, end); err == nil || !strings.Contains(err.Error(), "a done turn does not change") {
			t.Errorf("done -> %T: %v", to, err)
		}
	}
	other := tu
	other.Agent = "ag_x"
	for name, err := range map[string]error{
		"nil state":     step(s, tu, nil, end),
		"pointer state": step(s, tu, &domain.Queued{}, end),
		"zero start":    step(s, tu, domain.Running{}, end),
		"another agent": step(s, other, domain.Queued{}, end),
	} {
		if err == nil {
			t.Errorf("%s: written", name)
		}
	}
	if len(all(t, s)) != n {
		t.Error("a failed step wrote a record")
	}
}

// step runs setTurnState in a transaction of its own, as a step method does.
func step(s *Store, tu domain.Turn, to domain.TurnState, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setTurnState(ctx, tx, tu, to, now); err != nil {
		return err
	}
	return tx.Commit()
}

// Migration 3 (schema_check.py of Shared 2026-11-25-control-loop): one
// running turn per agent, abort_at only on a running turn, done is final,
// no turn is deleted.
func TestTurnStateSchema(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	b := agent("ag_2")
	b.Name = "b"
	createAgent(s, b, created)
	for i, to := range []domain.AgentID{"ag_1", "ag_1", "ag_1", "ag_2"} {
		send(t, s, t0, turnOf(domain.TurnID(fmt.Sprint("tu_", i+1)), to, "x"), domain.CurrentSession{}, domain.SessionID(fmt.Sprint("se_", i+1)), "")
	}
	exec := func(q string) error { _, err := s.db.Exec(q); return err }
	for _, q := range []string{
		`UPDATE turns SET state = 'running', wait_reason = NULL, started_at = 5 WHERE id = 'tu_1'`,
		`UPDATE turns SET state = 'running', wait_reason = NULL, started_at = 5 WHERE id = 'tu_4'`, // another agent
		`UPDATE turns SET abort_at = 7 WHERE id = 'tu_1'`,
		`UPDATE turns SET state = 'done', wait_reason = NULL, outcome = 'aborted', final_text = '', error = '', ended_at = 9 WHERE id = 'tu_3'`,
	} {
		if err := exec(q); err != nil {
			t.Fatalf("refused: %v\n%s", err, q)
		}
	}
	for name, q := range map[string]string{
		"second running":       `UPDATE turns SET state = 'running', wait_reason = NULL, started_at = 5 WHERE id = 'tu_2'`,
		"abort_at on queued":   `UPDATE turns SET abort_at = 7 WHERE id = 'tu_2'`,
		"done with abort_at":   `UPDATE turns SET state = 'done', started_at = NULL, outcome = 'aborted', final_text = '', error = '', ended_at = 9 WHERE id = 'tu_1'`,
		"done changes":         `UPDATE turns SET final_text = 'x' WHERE id = 'tu_3'`,
		"done back to queued":  `UPDATE turns SET state = 'queued', wait_reason = '', outcome = NULL, final_text = NULL, error = NULL, ended_at = NULL WHERE id = 'tu_3'`,
		"delete a done turn":   `DELETE FROM turns WHERE id = 'tu_3'`,
		"delete a queued turn": `DELETE FROM turns WHERE id = 'tu_2'`,
		"insert with abort_at": `INSERT INTO turns (id, session, agent, from_kind, from_id, send_key, input, state, wait_reason, created_at, abort_at) VALUES ('tu_9', 'se_1', 'ag_1', 'system', '', '', 'x', 'queued', '', 1, 2)`,
	} {
		if err := exec(q); err == nil {
			t.Errorf("%s: stored", name)
		} else if strings.Contains(err.Error(), "syntax") || strings.Contains(err.Error(), "no such") {
			t.Errorf("%s: a broken test row: %v", name, err)
		}
	}
	// setTurnState ends a turn with an abort asked for: abort_at goes.
	if err := step(s, domain.Turn{ID: "tu_1", Agent: "ag_1"}, domain.Done{Outcome: domain.Aborted, EndedAt: t0}, t0); err != nil {
		t.Errorf("end an aborting turn: %v", err)
	}
}

// The reads CreateTurn makes under the write lock find their rows through an
// index: no SCAN of a table, no sort of its own, with the key bound as it is.
func TestLockedReadsUseAnIndex(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	for i := range 50 {
		send(t, s, t0.Add(time.Duration(i)), turnOf(domain.TurnID(fmt.Sprint("tu_", i)), "ag_1", "x"), domain.NewSession{}, domain.SessionID(fmt.Sprint("se_", i)), fmt.Sprint("k", i))
	}
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"turn by key":    {qTurnByKey, []any{"user", "dv_1", "k7"}},
		"session of":     {qSessionOf, []any{"se_1", "ag_1"}},
		"newest session": {qNewestSession, []any{"ag_1"}},
	} {
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+q.sql, q.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			rows.Scan(&id, &parent, &unused, &detail)
			plan = append(plan, detail)
		}
		rows.Close()
		p := strings.Join(plan, "; ")
		if len(plan) == 0 || strings.Contains(p, "SCAN ") || strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%s: %s", name, p)
		}
	}
}

func TestAsyncAndAgentParentTurnCreateTurn(t *testing.T) {
	s := newStore(t)
	root := agent("ag_root")
	createAgent(s, root, created)
	child := agent("ag_child")
	child.Parent, child.Name = &root.ID, "child"
	createAgent(s, child, created)

	rootTurn := send(t, s, t0, turnOf("tu_root", "ag_root", "go"), domain.NewSession{}, "se_r", "")
	if err := step(s, rootTurn, domain.Running{StartedAt: t0}, t0); err != nil {
		t.Fatal(err)
	}
	var gotTree domain.Tree
	down, made, err := s.CreateTurn(ctx, t0.Add(time.Second), NewTurn{
		ID: "tu_down", NewSession: "se_c", Agent: "ag_child", From: domain.AgentPrincipal("ag_root"),
		Session: domain.NewSession{}, Input: "work", Async: true,
	}, func(_ domain.Agent, tu domain.Turn, tree domain.Tree) (json.RawMessage, error) {
		gotTree = tree
		return input(child, tu, tree)
	})
	if err != nil || !made || !down.Async || down.ParentTurn == nil || *down.ParentTurn != "tu_root" {
		t.Fatalf("down: %+v made=%v err=%v", down, made, err)
	}
	if !gotTree.IsDescendant("ag_child", "ag_root") {
		t.Fatalf("tree missing child->root link")
	}
	back, err := s.Turn(ctx, "tu_down")
	if err != nil || !reflect.DeepEqual(back, down) {
		t.Fatalf("roundtrip: %+v err=%v", back, err)
	}
}
