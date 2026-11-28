package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

var started = json.RawMessage(`{}`)

// plain is an agent the scheduler can dispatch to: no login group.
func plain(id domain.AgentID, name string) domain.Agent {
	a := agent(id)
	a.Name, a.Grants.LoginGroup = name, ""
	return a
}

// world: ag_1 with a live run pr_1 (started at t0) and turns tu_1, tu_2;
// ag_2 with no run and turn tu_3.
func world(t *testing.T) *Store {
	t.Helper()
	s := newStore(t)
	for _, a := range []domain.Agent{plain("ag_1", "a"), plain("ag_2", "b")} {
		if err := createAgent(s, a, created); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.StartPodRun(ctx, "ag_1", "pr_1", hash("pod-1"), t0, started); err != nil {
		t.Fatal(err)
	}
	send(t, s, t0, turnOf("tu_1", "ag_1", "one"), domain.CurrentSession{}, "se_1", "")
	send(t, s, t0.Add(time.Second), turnOf("tu_2", "ag_1", "two"), domain.CurrentSession{}, "se_1", "")
	send(t, s, t0, turnOf("tu_3", "ag_2", "three"), domain.CurrentSession{}, "se_2", "")
	return s
}

// real is decide as the loop will pass it: every pod connected, room for all.
func real(snap domain.Snapshot) domain.Plan {
	for id, p := range snap.Pods {
		p.Connected = true
		snap.Pods[id] = p
	}
	snap.Limits = domain.Limits{MaxDepth: 3, MaxChildren: 5, MaxRunningPods: 4, MaxAlwaysOnPods: 2, SleepAfterIdle: time.Hour}
	return domain.Schedule(snap)
}

func state(t *testing.T, s *Store, id domain.TurnID) domain.TurnState {
	t.Helper()
	tu, err := s.Turn(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return tu.State
}

// Schedule applies the turn part of domain.Schedule's plan: the oldest turn
// of a connected pod runs, a turn whose agent has no pod waits for one. The
// same state again writes nothing.
func TestSchedule(t *testing.T) {
	s := world(t)
	t1 := t0.Add(time.Minute)
	p, err := s.Schedule(ctx, t1, real)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.StartPods, []domain.AgentID{"ag_2"}) {
		t.Errorf("plan %+v", p)
	}
	for id, want := range map[domain.TurnID]domain.TurnState{
		"tu_1": domain.Running{StartedAt: t1},
		"tu_2": domain.Queued{},
		"tu_3": domain.Queued{Reason: domain.WaitPod},
	} {
		if got := state(t, s, id); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", id, got, want)
		}
	}
	evs := all(t, s)
	var states []string
	for _, e := range evs[len(evs)-2:] {
		states = append(states, fmt.Sprintf("%s %s %s %d", e.Turn, e.Type, e.Payload, e.At.Sub(t0)))
	}
	if got := strings.Join(states, "\n"); got != `tu_1 turn_state {"state":{"type":"running","started_at":"2026-11-25T10:01:00.123456789Z"}} 60000000000`+"\n"+
		`tu_3 turn_state {"state":{"type":"queued","reason":"pod_starting"}} 60000000000` {
		t.Errorf("records:\n%s", got)
	}
	if _, err := s.Schedule(ctx, t1.Add(time.Minute), real); err != nil {
		t.Fatal(err)
	}
	if n := len(all(t, s)); n != len(evs) {
		t.Errorf("a second step wrote %d records", n-len(evs))
	}
}

// decide gets the live agents, the open turns, and a PodInfo per live run:
// LastBusy is the run's start or the agent's last turn end, the later, and
// zero while a turn runs.
func TestScheduleSnapshot(t *testing.T) {
	s := world(t)
	var seen []domain.Snapshot
	look := func(snap domain.Snapshot) domain.Plan { seen = append(seen, snap); return domain.Plan{} }
	t1 := t0.Add(time.Minute)
	s.Schedule(ctx, t1, look)
	snap := seen[0]
	var agents, turns []string
	for _, a := range snap.Agents {
		agents = append(agents, string(a.ID))
	}
	for _, tu := range snap.Turns {
		turns = append(turns, string(tu.ID))
	}
	if !snap.Now.Equal(t1) || fmt.Sprint(agents) != "[ag_1 ag_2]" || fmt.Sprint(turns) != "[tu_1 tu_2 tu_3]" ||
		!reflect.DeepEqual(snap.Pods, map[domain.AgentID]domain.PodInfo{"ag_1": {Run: "pr_1", LastBusy: t0}}) {
		t.Errorf("%+v", snap)
	}
	s.Schedule(ctx, t1, func(domain.Snapshot) domain.Plan { return domain.Plan{Dispatch: []domain.TurnID{"tu_1"}} })
	s.Schedule(ctx, t1, look)
	if p := seen[1].Pods["ag_1"]; !p.LastBusy.IsZero() {
		t.Errorf("busy %+v", p)
	}
	// A turn that ended after the run started: its end.
	t2 := t1.Add(time.Minute)
	s.Schedule(ctx, t2, func(domain.Snapshot) domain.Plan {
		return domain.Plan{FailTurns: map[domain.TurnID]string{"tu_2": "x"}}
	})
	if _, err := s.db.Exec(`UPDATE turns SET state = 'done', started_at = NULL, outcome = 'completed', final_text = '', error = '', ended_at = ? WHERE id = 'tu_1'`, nanos(t2)); err != nil {
		t.Fatal(err)
	}
	s.Schedule(ctx, t2, look)
	if p := seen[2].Pods["ag_1"]; !p.LastBusy.Equal(t2) || len(seen[2].Turns) != 1 {
		t.Errorf("after the end %+v, %d open", p, len(seen[2].Turns))
	}
	// A deleted agent is not in it.
	s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = 'ag_2'`)
	s.Schedule(ctx, t2, look)
	if len(seen[3].Agents) != 1 {
		t.Errorf("agents %+v", seen[3].Agents)
	}
}

// A plan that does not fit the state, or has a part the store does not
// apply yet, is an error and writes nothing, whatever came before it.
func TestScheduleRefusesAPlan(t *testing.T) {
	for name, p := range map[string]domain.Plan{
		"no live run":   {Dispatch: []domain.TurnID{"tu_3"}},
		"not open":      {Dispatch: []domain.TurnID{"tu_1"}, FailTurns: map[domain.TurnID]string{"tu_nope": "x"}},
		"named twice":   {Dispatch: []domain.TurnID{"tu_1"}, Requeue: map[domain.TurnID]domain.WaitReason{"tu_1": domain.WaitCapacity}},
		"two running":   {Dispatch: []domain.TurnID{"tu_1", "tu_2"}},
		"deliver":       {Dispatch: []domain.TurnID{"tu_1"}, Deliver: map[domain.AgentID]domain.LoginID{"ag_1": "lo_1"}},
		"keepers":       {StartKeepers: []domain.LoginID{"lo_1"}},
		"cooling":       {EndCooling: []domain.LoginID{"lo_1"}},
		"delete done":   {DeleteDone: []domain.AgentID{"ag_1"}},
		"cancel":        {CancelApprovals: []domain.ApprovalID{"ap_1"}},
		"running again": {Requeue: map[domain.TurnID]domain.WaitReason{"tu_1": domain.WaitCapacity}},
	} {
		t.Run(name, func(t *testing.T) {
			s := world(t)
			if name == "running again" {
				s.Schedule(ctx, t0, func(domain.Snapshot) domain.Plan { return domain.Plan{Dispatch: []domain.TurnID{"tu_1"}} })
			}
			before := all(t, s)
			if _, err := s.Schedule(ctx, t0, func(domain.Snapshot) domain.Plan { return p }); err == nil {
				t.Fatal("applied")
			}
			if got := all(t, s); len(got) != len(before) {
				t.Errorf("%d records written", len(got)-len(before))
			}
			if name != "running again" {
				if st := state(t, s, "tu_1"); st != domain.TurnState(domain.Queued{}) {
					t.Errorf("tu_1 %+v", st)
				}
			}
		})
	}
}

// A Requeue to the reason the turn already has writes nothing.
func TestRequeueToTheSameReason(t *testing.T) {
	s := world(t)
	wait := func(domain.Snapshot) domain.Plan {
		return domain.Plan{Requeue: map[domain.TurnID]domain.WaitReason{"tu_3": domain.WaitPod}}
	}
	s.Schedule(ctx, t0, wait)
	before := len(all(t, s))
	if _, err := s.Schedule(ctx, t0, wait); err != nil || len(all(t, s)) != before {
		t.Errorf("%v, %d records", err, len(all(t, s))-before)
	}
}

// FailTurns ends a queued turn Failed with the reason, at now.
func TestScheduleFails(t *testing.T) {
	s := world(t)
	if _, err := s.Schedule(ctx, t0, func(domain.Snapshot) domain.Plan {
		return domain.Plan{FailTurns: map[domain.TurnID]string{"tu_3": "no room"}}
	}); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s, "tu_3"); st != domain.TurnState(domain.Done{Outcome: domain.Failed, Error: "no room", EndedAt: t0}) {
		t.Errorf("%+v", st)
	}
}

// RunningTurns is the running turn of each live run, with the agent's model
// and instructions as they are now, and the abort asked for.
func TestRunningTurns(t *testing.T) {
	s := world(t)
	if m, err := s.RunningTurns(ctx); err != nil || len(m) != 0 {
		t.Fatalf("%v %v", m, err)
	}
	s.Schedule(ctx, t0, real)
	m, err := s.RunningTurns(ctx)
	rt := m["pr_1"]
	if err != nil || len(m) != 1 || rt.Turn.ID != "tu_1" || rt.Turn.State != domain.TurnState(domain.Running{StartedAt: t0}) ||
		rt.Model != "m1" || rt.Instructions != "be brief" || rt.AbortAt != nil {
		t.Fatalf("%+v %v", m, err)
	}
	s.db.Exec(`UPDATE turns SET abort_at = ? WHERE id = 'tu_1'`, nanos(t0.Add(time.Second)))
	s.db.Exec(`UPDATE agents SET model = 'm2' WHERE id = 'ag_1'`)
	m, _ = s.RunningTurns(ctx)
	if rt := m["pr_1"]; rt.AbortAt == nil || !rt.AbortAt.Equal(t0.Add(time.Second)) || rt.Model != "m2" {
		t.Errorf("%+v", rt)
	}
}

// Schedule's reads under the write lock go through an index: a scan only of
// a partial index of the open set, never of a table, and no sort. (Without
// turns_ended, migration 5, the last end is a bare "SEARCH turns".)
func TestScheduleReadsUseAnIndex(t *testing.T) {
	s := world(t)
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"live agents": {qLiveAgents, nil},
		"open turns":  {qOpenTurns, nil},
		"live runs":   {qLiveRuns, nil},
		"last end":    {qLastEnd, []any{"ag_1"}},
	} {
		p := plan(t, s, q.sql, q.args...)
		for _, step := range p {
			if (strings.HasPrefix(step, "SCAN ") || strings.HasPrefix(step, "SEARCH ")) && !strings.Contains(step, " USING ") || strings.Contains(step, "TEMP B-TREE") {
				t.Errorf("%s: %s", name, strings.Join(p, "; "))
			}
		}
	}
}

func plan(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		rows.Scan(&id, &parent, &unused, &detail)
		out = append(out, detail)
	}
	if len(out) == 0 {
		t.Fatalf("no plan for %s", q)
	}
	return out
}

func adapterRec(seq int64, turn domain.TurnID, at time.Time, line string) domain.Event {
	var l struct{ Type string }
	json.Unmarshal([]byte(line), &l)
	return domain.Event{Seq: seq, Turn: turn, At: at, Type: l.Type, Payload: json.RawMessage(line)}
}

// running is world with tu_1 dispatched at t1, and the store's clock at t9.
func running(t *testing.T) (s *Store, t1, t9 time.Time) {
	t.Helper()
	s = world(t)
	t1, t9 = t0.Add(time.Minute), t0.Add(9*time.Minute)
	if _, err := s.Schedule(ctx, t1, real); err != nil {
		t.Fatal(err)
	}
	s.clock = func() time.Time { return t9 }
	return s, t1, t9
}

// A stored turn_end of the running turn ends it in the same transaction:
// Done as OnTurnEnd says, with its turn_state at the server's time. The
// record's time is cut to [the start, now].
func TestTurnEndEndsTheTurn(t *testing.T) {
	for name, c := range map[string]struct {
		at, want func(t1, t9 time.Time) time.Time
	}{
		"in time":  {func(t1, _ time.Time) time.Time { return t1.Add(time.Second) }, func(t1, _ time.Time) time.Time { return t1.Add(time.Second) }},
		"future":   {func(_, t9 time.Time) time.Time { return t9.Add(time.Hour) }, func(_, t9 time.Time) time.Time { return t9 }},
		"too soon": {func(t1, _ time.Time) time.Time { return t1.Add(-time.Hour) }, func(t1, _ time.Time) time.Time { return t1 }},
	} {
		t.Run(name, func(t *testing.T) {
			s, t1, t9 := running(t)
			before := len(all(t, s))
			acked, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{
				adapterRec(1, "tu_1", t1, `{"type":"step_start","turn_id":"tu_1","step":1}`),
				adapterRec(2, "tu_1", c.at(t1, t9), `{"type":"turn_end","turn_id":"tu_1","outcome":"completed","final_text":"done"}`),
			})
			if err != nil || acked != 2 {
				t.Fatal(acked, err)
			}
			want := domain.Done{Outcome: domain.Completed, FinalText: "done", EndedAt: c.want(t1, t9)}
			if st := state(t, s, "tu_1"); st != domain.TurnState(want) {
				t.Errorf("%+v, want %+v", st, want)
			}
			evs := all(t, s)[before:]
			if len(evs) != 3 || evs[2].Type != "turn_state" || evs[2].Source != domain.SourceServer || !evs[2].At.Equal(t9) {
				t.Fatalf("%+v", evs)
			}
			// The turn_end again (a resend) is a replay: nothing more.
			s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{adapterRec(2, "tu_1", t1, `{"type":"turn_end","turn_id":"tu_1","outcome":"failed"}`)})
			if n := len(all(t, s)) - before; n != 3 {
				t.Errorf("%d records after the resend", n)
			}
		})
	}
}

// A new record of a turn that is not the agent's Running turn can never be
// stored, so the run ends in that transaction (pod_stopped "turn_mismatch",
// the Running turn Failed, or Aborted when asked): the new records before it
// stay stored, it and the rest are not. A record of a turn after its end is
// one of these, so no record of a turn comes after its end.
func TestAMismatchEndsTheRun(t *testing.T) {
	step := func(seq int64, turn domain.TurnID, at time.Time) domain.Event {
		return adapterRec(seq, turn, at, `{"type":"step_start","turn_id":"`+string(turn)+`","step":1}`)
	}
	end := func(seq int64, turn domain.TurnID, at time.Time, outcome string) domain.Event {
		return adapterRec(seq, turn, at, `{"type":"turn_end","turn_id":"`+string(turn)+`","outcome":"`+outcome+`"}`)
	}
	why := func(turn string) string {
		return `the runner sent a record of turn "` + turn + `", which is not running`
	}
	for name, c := range map[string]struct {
		abort  bool
		evs    func(t1 time.Time) []domain.Event
		stored string // the adapter and turn records the batch leaves
		tu1    func(t1, t9 time.Time) domain.TurnState
	}{
		"a queued turn": {
			evs:    func(t1 time.Time) []domain.Event { return []domain.Event{end(1, "tu_2", t1, "failed")} },
			stored: " pod_stopped, tu_1 turn_state",
			tu1: func(t1, t9 time.Time) domain.TurnState {
				return domain.Done{Outcome: domain.Failed, Error: why("tu_2"), EndedAt: t9}
			},
		},
		"asked to abort": {
			abort:  true,
			evs:    func(t1 time.Time) []domain.Event { return []domain.Event{step(1, "tu_nope", t1)} },
			stored: " pod_stopped, tu_1 turn_state",
			tu1: func(t1, t9 time.Time) domain.TurnState {
				return domain.Done{Outcome: domain.Aborted, EndedAt: t9}
			},
		},
		"another agent's": {
			evs:    func(t1 time.Time) []domain.Event { return []domain.Event{step(1, "tu_1", t1), step(2, "tu_3", t1)} },
			stored: "tu_1 step_start,  pod_stopped, tu_1 turn_state",
			tu1: func(t1, t9 time.Time) domain.TurnState {
				return domain.Done{Outcome: domain.Failed, Error: why("tu_3"), EndedAt: t9}
			},
		},
		"after its end, in the batch": {
			evs: func(t1 time.Time) []domain.Event {
				return []domain.Event{step(1, "tu_1", t1), end(2, "tu_1", t1, "completed"), step(3, "tu_1", t1)}
			},
			stored: "tu_1 step_start, tu_1 turn_end, tu_1 turn_state,  pod_stopped",
			tu1: func(t1, t9 time.Time) domain.TurnState {
				return domain.Done{Outcome: domain.Completed, EndedAt: t1}
			},
		},
		"two turn_ends": { // the runner failed a second turn it was told of
			evs: func(t1 time.Time) []domain.Event {
				return []domain.Event{end(1, "tu_1", t1, "completed"), end(2, "tu_2", t1, "failed")}
			},
			stored: "tu_1 turn_end, tu_1 turn_state,  pod_stopped",
			tu1: func(t1, t9 time.Time) domain.TurnState {
				return domain.Done{Outcome: domain.Completed, EndedAt: t1}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, t1, t9 := running(t)
			if c.abort {
				if _, err := s.AbortTurn(ctx, "tu_1", t1, asked); err != nil {
					t.Fatal(err)
				}
			}
			before := len(all(t, s))
			if acked, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", c.evs(t1)); !errors.Is(err, ErrRunEnded) || acked != 0 {
				t.Fatalf("%d %v", acked, err)
			}
			got := all(t, s)[before:]
			if types(got) != c.stored {
				t.Errorf("stored %s, want %s", types(got), c.stored)
			}
			for _, e := range got {
				if e.Type == domain.ServerPodStopped && string(e.Payload) != `{"pod_run":"pr_1","reason":"turn_mismatch"}` {
					t.Errorf("pod_stopped %s", e.Payload)
				}
			}
			if st := state(t, s, "tu_1"); st != c.tu1(t1, t9) {
				t.Errorf("tu_1 %+v", st)
			}
			if st := state(t, s, "tu_2"); st != domain.TurnState(domain.Queued{}) {
				t.Errorf("tu_2 %+v", st)
			}
			if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", nil); !errors.Is(err, ErrRunEnded) {
				t.Errorf("the run lives on: %v", err)
			}
		})
	}
}

// A replay is skipped before the turn check, so a resend after a lost ack
// passes with the next turn's new records. A turn_end that does not read
// fails the turn.
func TestReplaysAreNotChecked(t *testing.T) {
	s, t1, _ := running(t)
	recs := []domain.Event{
		adapterRec(1, "tu_1", t1, `{"type":"step_start","turn_id":"tu_1","step":1}`),
		adapterRec(2, "tu_1", t1, `{"type":"turn_end","turn_id":"tu_1","outcome":"sideways"}`),
	}
	appendOK(t, s, "ag_1", "pr_1", recs, 2)
	if st := state(t, s, "tu_1"); st != domain.TurnState(domain.Done{Outcome: domain.Failed, Error: "unknown adapter outcome sideways", EndedAt: t1}) {
		t.Errorf("%+v", st)
	}
	s.Schedule(ctx, t1, real) // tu_2 runs
	n := len(all(t, s))
	appendOK(t, s, "ag_1", "pr_1", append(recs, adapterRec(3, "tu_2", t1, `{"type":"step_start","turn_id":"tu_2","step":1}`)), 3)
	if got := types(all(t, s)[n:]); got != "tu_2 step_start" {
		t.Errorf("new records %s", got)
	}
}

// The run must be the agent's and live, else nothing of the batch is
// stored, and the run that is live stays so.
func TestAdapterRecordsOfLiveRunsOnly(t *testing.T) {
	s, t1, _ := running(t)
	if err := live(s, "ag_9", "pr_9", "tu_9"); err != nil {
		t.Fatal(err)
	}
	ok := adapterRec(1, "tu_1", t1, `{"type":"step_start","turn_id":"tu_1","step":1}`)
	for name, c := range map[string]struct {
		agent domain.AgentID
		run   domain.PodRunID
		evs   []domain.Event
	}{
		"unknown run":      {"ag_1", "pr_nope", []domain.Event{ok}},
		"another's run":    {"ag_1", "pr_9", []domain.Event{ok}},
		"no batch, no run": {"ag_1", "pr_nope", nil},
	} {
		before := len(all(t, s))
		if _, err := s.AppendAdapterEvents(ctx, c.agent, c.run, c.evs); !errors.Is(err, ErrRunEnded) {
			t.Errorf("%s: %v", name, err)
		}
		if n := len(all(t, s)) - before; n != 0 {
			t.Errorf("%s: %d stored", name, n)
		}
	}
	if st := state(t, s, "tu_1"); st != domain.TurnState(domain.Running{StartedAt: t1}) {
		t.Errorf("%+v", st)
	}
	appendOK(t, s, "ag_9", "pr_9", nil, 0) // still live
	if err := s.EndPodRun(ctx, "pr_9", t1, started); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendAdapterEvents(ctx, "ag_9", "pr_9", nil); !errors.Is(err, ErrRunEnded) {
		t.Errorf("ended run: %v", err)
	}
}

// The turn_end and the end of its turn are one transaction: when the end
// cannot be written, the record is not stored either.
func TestTurnEndIsOneTransaction(t *testing.T) {
	s, t1, _ := running(t)
	if _, err := s.db.Exec(`CREATE TRIGGER no_end BEFORE UPDATE ON turns WHEN NEW.state = 'done' BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	before := len(all(t, s))
	if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{
		adapterRec(1, "tu_1", t1, `{"type":"turn_end","turn_id":"tu_1","outcome":"completed"}`),
	}); err == nil {
		t.Fatal("stored")
	}
	if n := len(all(t, s)) - before; n != 0 {
		t.Errorf("%d stored", n)
	}
	if st := state(t, s, "tu_1"); st != domain.TurnState(domain.Running{StartedAt: t1}) {
		t.Errorf("%+v", st)
	}
}

var asked = json.RawMessage(`{"by":{"type":"user","device":"dv_1"},"reason":"stop"}`)

func types(evs []domain.Event) string {
	var out []string
	for _, e := range evs {
		out = append(out, string(e.Turn)+" "+e.Type)
	}
	return strings.Join(out, ", ")
}

// A queued turn's abort ends it at once; a running turn's only marks it,
// with the turn_abort record, and is told to the runner. Asked again, or of
// a done turn, it writes nothing.
func TestAbortTurn(t *testing.T) {
	s, t1, _ := running(t)
	t2 := t1.Add(time.Second)
	before := len(all(t, s))
	got, err := s.AbortTurn(ctx, "tu_2", t2, asked)
	if want := (domain.Done{Outcome: domain.Aborted, EndedAt: t2}); err != nil || got.State != domain.TurnState(want) || state(t, s, "tu_2") != domain.TurnState(want) {
		t.Fatalf("queued: %+v %v", got, err)
	}
	got, err = s.AbortTurn(ctx, "tu_1", t2, asked)
	if err != nil || got.State != domain.TurnState(domain.Running{StartedAt: t1}) || state(t, s, "tu_1") != got.State {
		t.Fatalf("running: %+v %v", got, err)
	}
	if m, _ := s.RunningTurns(ctx); m["pr_1"].AbortAt == nil || !m["pr_1"].AbortAt.Equal(t2) {
		t.Errorf("abort_at %+v", m["pr_1"])
	}
	evs := all(t, s)[before:]
	if got := types(evs); got != "tu_2 turn_abort, tu_2 turn_state, tu_1 turn_abort" || string(evs[0].Payload) != string(asked) {
		t.Errorf("records %s", got)
	}
	for _, id := range []domain.TurnID{"tu_1", "tu_2"} {
		if _, err := s.AbortTurn(ctx, id, t2.Add(time.Second), asked); err != nil {
			t.Error(err)
		}
	}
	if n := len(all(t, s)) - before; n != 3 {
		t.Errorf("asked again: %d records", n)
	}
	if _, err := s.AbortTurn(ctx, "tu_nope", t2, asked); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	// The runner's turn_end ends it, as it says (aborted, usually).
	s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{adapterRec(1, "tu_1", t2, `{"type":"turn_end","turn_id":"tu_1","outcome":"aborted"}`)})
	if st := state(t, s, "tu_1"); st != domain.TurnState(domain.Done{Outcome: domain.Aborted, EndedAt: t2}) {
		t.Errorf("%+v", st)
	}
}

// ReplacePodRun ends the live run and starts the next in one transaction:
// when the new run cannot be stored, the old run, its token and its running
// turn are as they were.
func TestReplacePodRun(t *testing.T) {
	s, _, t9 := running(t)
	started := json.RawMessage(`{"pod_run":"pr_2"}`)
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER no_start BEFORE INSERT ON events WHEN NEW.type = 'pod_started'
		BEGIN SELECT RAISE(ABORT, 'no pod_started'); END`); err != nil {
		t.Fatal(err)
	}
	before := len(all(t, s))
	if _, err := s.ReplacePodRun(ctx, "ag_1", "pr_2", hash("pod-2"), t9, started, "replaced"); err == nil {
		t.Fatal("stored")
	}
	if a, r, err := s.PodRunByTokenHash(ctx, hash("pod-1")); err != nil || a != "ag_1" || r != "pr_1" {
		t.Errorf("old token after a failed replace: %q %q %v", a, r, err)
	}
	if _, ok := state(t, s, "tu_1").(domain.Running); !ok || len(all(t, s)) != before {
		t.Errorf("tu_1 %+v, %d new records", state(t, s, "tu_1"), len(all(t, s))-before)
	}
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER no_start`); err != nil {
		t.Fatal(err)
	}

	if _, err := s.ReplacePodRun(ctx, "ag_1", "pr_2", hash("pod-2"), t9, started, ""); err == nil {
		t.Error("no reason: replaced")
	}
	old, err := s.ReplacePodRun(ctx, "ag_1", "pr_2", hash("pod-2"), t9, started, "replaced")
	if err != nil || old != "pr_1" {
		t.Fatalf("%q %v", old, err)
	}
	if _, _, err := s.PodRunByTokenHash(ctx, hash("pod-1")); !errors.Is(err, ErrNotFound) {
		t.Errorf("old token: %v", err)
	}
	if _, r, err := s.PodRunByTokenHash(ctx, hash("pod-2")); err != nil || r != "pr_2" {
		t.Errorf("new token: %q %v", r, err)
	}
	if st, ok := state(t, s, "tu_1").(domain.Done); !ok || st.Outcome != domain.Failed {
		t.Errorf("tu_1 %+v", state(t, s, "tu_1"))
	}
	evs := all(t, s)[before:]
	if got := types(evs); got != " pod_stopped, tu_1 turn_state,  pod_started" || string(evs[0].Payload) != `{"pod_run":"pr_1","reason":"replaced"}` {
		t.Errorf("records %s, %s", got, evs[0].Payload)
	}

	// Nothing live: it only starts.
	if err := s.EndPodRun(ctx, "pr_2", t9, started); err != nil {
		t.Fatal(err)
	}
	if old, err := s.ReplacePodRun(ctx, "ag_1", "pr_3", hash("pod-3"), t9, started, "replaced"); err != nil || old != "" {
		t.Errorf("%q %v", old, err)
	}
}

// The end of a pod run ends its agent's running turn in the same
// transaction: Aborted when an abort was asked for, else Failed. Its records
// stop.
func TestEndPodRunEndsTheTurn(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprint("abort ", abort), func(t *testing.T) {
			s, t1, _ := running(t)
			t2 := t1.Add(2 * time.Minute)
			if abort {
				s.AbortTurn(ctx, "tu_1", t1, asked)
			}
			before := len(all(t, s))
			if err := s.EndPodRun(ctx, "pr_1", t2, started); err != nil {
				t.Fatal(err)
			}
			want := domain.Done{Outcome: domain.Failed, Error: "the pod stopped during the turn", EndedAt: t2}
			if abort {
				want = domain.Done{Outcome: domain.Aborted, EndedAt: t2}
			}
			if st := state(t, s, "tu_1"); st != domain.TurnState(want) {
				t.Errorf("%+v", st)
			}
			if got := types(all(t, s)[before:]); got != " pod_stopped, tu_1 turn_state" {
				t.Errorf("records %s", got)
			}
			if st := state(t, s, "tu_2"); st != domain.TurnState(domain.Queued{}) {
				t.Errorf("queued turn %+v", st)
			}
			if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{
				adapterRec(1, "tu_1", t2, `{"type":"turn_end","turn_id":"tu_1","outcome":"completed"}`)}); !errors.Is(err, ErrRunEnded) {
				t.Errorf("after the end: %v", err)
			}
			if err := s.EndPodRun(ctx, "pr_1", t2, started); err != nil || len(all(t, s))-before != 2 {
				t.Errorf("twice: %v", err)
			}
		})
	}
	// No running turn: only the run ends.
	s := world(t)
	if err := s.EndPodRun(ctx, "pr_1", t0, started); err != nil || state(t, s, "tu_1") != domain.TurnState(domain.Queued{}) {
		t.Errorf("%v", err)
	}
}

// The abort deadline's end checks, in its transaction, that the turn it
// was decided for is still running with an abort asked for: a turn_end that
// commits first wins, and the run lives on.
func TestEndAbortedPodRun(t *testing.T) {
	s, t1, _ := running(t)
	t2 := t1.Add(time.Minute)
	untouched := func(name string, turn domain.TurnID, want domain.TurnState) {
		t.Helper()
		before := len(all(t, s))
		if err := s.EndAbortedPodRun(ctx, "pr_1", turn, t2, started); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if n := len(all(t, s)) - before; n != 0 || state(t, s, "tu_1") != want {
			t.Errorf("%s: %d records, tu_1 %+v", name, n, state(t, s, "tu_1"))
		}
	}
	runningState := state(t, s, "tu_1")
	untouched("no abort asked", "tu_1", runningState)
	if _, err := s.AbortTurn(ctx, "tu_1", t1, asked); err != nil {
		t.Fatal(err)
	}
	untouched("another turn", "tu_2", runningState)
	if err := s.EndAbortedPodRun(ctx, "pr_1", "", t2, started); err == nil {
		t.Error("no turn: ended")
	}
	if err := s.EndAbortedPodRun(ctx, "pr_1", "tu_1", t2, started); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s, "tu_1"); st != domain.TurnState(domain.Done{Outcome: domain.Aborted, EndedAt: t2}) {
		t.Errorf("%+v", st)
	}

	// The turn_end came first.
	s, t1, _ = running(t)
	s.AbortTurn(ctx, "tu_1", t1, asked)
	if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{
		adapterRec(1, "tu_1", t1, `{"type":"turn_end","turn_id":"tu_1","outcome":"aborted"}`)}); err != nil {
		t.Fatal(err)
	}
	untouched("after its turn_end", "tu_1", state(t, s, "tu_1"))
	var ended sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT ended_at FROM pod_runs WHERE id = 'pr_1'`).Scan(&ended); err != nil || ended.Valid {
		t.Errorf("pr_1 ended: %v %v", ended, err)
	}
}

// What decide changes in its snapshot does not change what the plan is
// checked against.
func TestScheduleChecksTheStateAsRead(t *testing.T) {
	s, _, _ := running(t) // tu_1 running on pr_1
	for name, decide := range map[string]func(domain.Snapshot) domain.Plan{
		"a running turn made queued": func(snap domain.Snapshot) domain.Plan {
			for i := range snap.Turns {
				snap.Turns[i].State = domain.Queued{}
			}
			return domain.Plan{FailTurns: map[domain.TurnID]string{"tu_1": "x"}}
		},
		"a run made up": func(snap domain.Snapshot) domain.Plan {
			snap.Pods["ag_2"] = domain.PodInfo{Run: "pr_fake"}
			return domain.Plan{Dispatch: []domain.TurnID{"tu_3"}}
		},
	} {
		if _, err := s.Schedule(ctx, t0, decide); err == nil {
			t.Errorf("%s: applied", name)
		}
	}
	if state(t, s, "tu_1") == domain.TurnState(domain.Queued{}) || state(t, s, "tu_3") != domain.TurnState(domain.Queued{Reason: domain.WaitPod}) {
		t.Errorf("changed: %+v %+v", state(t, s, "tu_1"), state(t, s, "tu_3"))
	}
}

// A server clock out of range stores nothing.
func TestAdapterRecordsNeedAClock(t *testing.T) {
	s, t1, _ := running(t)
	s.clock = func() time.Time { return time.Time{} }
	before := len(all(t, s))
	if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{adapterRec(1, "tu_1", t1, `{"type":"turn_end","turn_id":"tu_1","outcome":"completed"}`)}); err == nil || len(all(t, s)) != before {
		t.Errorf("%v", err)
	}
}

// Only a step that wrote something wakes the readers: a quiet Schedule, a
// hello and a batch of replays commit nothing.
func TestQuietStepsDoNotWake(t *testing.T) {
	s, t1, _ := running(t)
	var n int
	s.AfterCommit(func() { n++ })
	s.Schedule(ctx, t1, real) // the same state: nothing to change
	s.Schedule(ctx, t1, func(domain.Snapshot) domain.Plan {
		return domain.Plan{Requeue: map[domain.TurnID]domain.WaitReason{"tu_3": domain.WaitPod}}
	})
	s.AppendAdapterEvents(ctx, "ag_1", "pr_1", nil)
	if n != 0 {
		t.Fatalf("%d wakes", n)
	}
	rec := []domain.Event{adapterRec(1, "tu_1", t1, `{"type":"step_start","turn_id":"tu_1","step":1}`)}
	s.AppendAdapterEvents(ctx, "ag_1", "pr_1", rec)
	s.AppendAdapterEvents(ctx, "ag_1", "pr_1", rec) // a replay
	if n != 1 {
		t.Errorf("%d wakes", n)
	}
}

// The server's clock behind a turn's start: the turn still ends at its start
// or later, by turn_end or by the end of its run.
func TestEndNeverBeforeTheStart(t *testing.T) {
	s, t1, _ := running(t)
	s.clock = func() time.Time { return t1.Add(-time.Second) }
	s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{adapterRec(1, "tu_1", t1.Add(-2*time.Second), `{"type":"turn_end","turn_id":"tu_1","outcome":"completed"}`)})
	if st := state(t, s, "tu_1"); st != domain.TurnState(domain.Done{Outcome: domain.Completed, EndedAt: t1}) {
		t.Errorf("turn_end: %+v", st)
	}
	s.Schedule(ctx, t1.Add(time.Second), real) // tu_2 runs from t1+1s
	t2 := t1.Add(time.Second)
	s.EndPodRun(ctx, "pr_1", t2.Add(-time.Second), started)
	if st := state(t, s, "tu_2"); st != domain.TurnState(domain.Done{Outcome: domain.Failed, Error: "the pod stopped during the turn", EndedAt: t2}) {
		t.Errorf("run end: %+v", st)
	}
}

// A run with no turn ended yet is busy since its start, whenever that was.
func TestLastBusyWithoutAnEnd(t *testing.T) {
	s := newStore(t)
	createAgent(s, plain("ag_1", "a"), created)
	old := time.Date(1969, 7, 20, 20, 17, 0, 0, time.UTC)
	if err := s.StartPodRun(ctx, "ag_1", "pr_1", hash("p"), old, started); err != nil {
		t.Fatal(err)
	}
	var busy time.Time
	s.Schedule(ctx, t0, func(snap domain.Snapshot) domain.Plan { busy = snap.Pods["ag_1"].LastBusy; return domain.Plan{} })
	if !busy.Equal(old) {
		t.Errorf("%s", busy)
	}
}
