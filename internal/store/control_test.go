package store

import (
	"encoding/json"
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
	s.Schedule(ctx, t2, func(domain.Snapshot) domain.Plan { return domain.Plan{FailTurns: map[domain.TurnID]string{"tu_2": "x"}} })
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
