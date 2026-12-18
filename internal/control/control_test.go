package control

import (
	"context"
	"crypto/sha256"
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
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
)

var (
	ctx    = context.Background()
	t0     = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	limits = domain.Limits{MaxDepth: 3, MaxChildren: 5, MaxRunningPods: 4, MaxAlwaysOnPods: 1, SleepAfterIdle: time.Hour}
)

// runners is a gateway: the connected runs, and every Tell in order. When
// then is set, the runs change to it right after the next Connected.
type runners struct {
	mu    sync.Mutex
	conn  map[domain.PodRunID]domain.AgentID
	then  map[domain.PodRunID]domain.AgentID
	told  []string
	calls int
}

func (r *runners) Connected() map[domain.PodRunID]domain.AgentID {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	out := map[domain.PodRunID]domain.AgentID{}
	for k, v := range r.conn {
		out[k] = v
	}
	if r.then != nil {
		r.conn, r.then = r.then, nil
	}
	return out
}

func (r *runners) Tell(run domain.PodRunID, want runnerwire.ToRunner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, _ := json.Marshal(want)
	r.told = append(r.told, string(run)+" "+string(b))
}

func (r *runners) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.told
	r.told = nil
	return out
}

// pods mints and ends runs the way api.Service does, and keeps the reasons.
type pods struct {
	st      *store.Store
	now     *time.Time
	ended   []string
	after   func(run domain.PodRunID) // after each end, when set
	minted  int
	failNew func(agent domain.AgentID) error               // when set: NewPodRun fails with what it returns
	failEnd func(run domain.PodRunID, reason string) error // when set: EndPodRun fails with what it returns
}

// NewPodRun mints pr_sN with the token "pod.tN" and its pod_started record.
func (p *pods) NewPodRun(ctx context.Context, agent domain.AgentID, image string) (domain.PodRunID, string, error) {
	if p.failNew != nil {
		if err := p.failNew(agent); err != nil {
			return "", "", err
		}
	}
	p.minted++
	run := domain.PodRunID(fmt.Sprintf("pr_s%d", p.minted))
	hash := sha256.Sum256([]byte(run))
	payload := json.RawMessage(fmt.Sprintf(`{"pod_run":%q,"harness":"pi","image":%q}`, run, image))
	if err := p.st.StartPodRun(ctx, agent, run, hash[:], *p.now, payload); err != nil {
		return "", "", err
	}
	return run, fmt.Sprintf("pod.t%d", p.minted), nil
}

func (p *pods) EndPodRun(ctx context.Context, run domain.PodRunID, turn domain.TurnID, reason string) error {
	if p.failEnd != nil {
		if err := p.failEnd(run, reason); err != nil {
			return err
		}
	}
	p.ended = append(p.ended, string(run)+" "+reason)
	payload := json.RawMessage(fmt.Sprintf(`{"pod_run":%q,"reason":%q}`, run, reason))
	var err error
	if turn != "" {
		err = p.st.EndAbortedPodRun(ctx, run, turn, *p.now, payload)
	} else {
		err = p.st.EndPodRun(ctx, run, *p.now, payload)
	}
	if p.after != nil {
		p.after(run)
	}
	return err
}

// fixture: agent ag_1 (model m, instructions be brief) with live run pr_1
// and queued turns tu_1, tu_2 in session se_1. The clock is *now.
type fixture struct {
	st   *store.Store
	rn   *runners
	pods *pods
	now  time.Time
	loop *Loop
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a := domain.Agent{ID: "ag_1", Name: "lead", Harness: "pi", Model: "m", Instructions: "be brief",
		Lifetime: domain.Standing{Pod: domain.OnDemand}, Spawn: domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never}, CreatedAt: t0}
	if _, err := st.Spawn(ctx, t0, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: a}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.StartPodRun(ctx, "ag_1", "pr_1", make([]byte, store.HashLen), t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	for i, id := range []domain.TurnID{"tu_1", "tu_2"} {
		session := domain.SessionRef(domain.NewSession{})
		if i > 0 {
			session = domain.CurrentSession{}
		}
		if _, _, err := st.CreateTurn(ctx, t0.Add(time.Duration(i)*time.Second), store.NewTurn{ID: id, NewSession: "se_1", Agent: "ag_1",
			From: domain.UserPrincipal("dv_1"), Session: session, Input: "input " + string(id)},
			func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
				return json.RawMessage(`{}`), nil
			}); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{st: st, rn: &runners{conn: map[domain.PodRunID]domain.AgentID{"pr_1": "ag_1"}}, now: t0.Add(time.Minute)}
	f.pods = &pods{st: st, now: &f.now}
	f.loop = f.newLoop()
	return f
}

func (f *fixture) newLoop() *Loop {
	return New(f.st, f.rn, f.pods, Config{Limits: limits, Now: func() time.Time { return f.now }})
}

func (f *fixture) tick(t *testing.T) {
	t.Helper()
	if err := f.loop.Tick(ctx); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) state(t *testing.T, id domain.TurnID) domain.TurnState {
	t.Helper()
	tu, err := f.st.Turn(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return tu.State
}

// records counts the stored records of one type.
func (f *fixture) records(t *testing.T, typ string) int {
	t.Helper()
	evs, _, err := f.st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{typ}}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

func (f *fixture) turnEnd(t *testing.T, seq int64, turn domain.TurnID, outcome string) {
	t.Helper()
	line := fmt.Sprintf(`{"type":"turn_end","turn_id":%q,"outcome":%q}`, turn, outcome)
	if _, err := f.st.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{{Seq: seq, Turn: turn, At: f.now, Type: "turn_end", Payload: json.RawMessage(line)}}); err != nil {
		t.Fatal(err)
	}
}

const (
	turn1 = `pr_1 {"type":"turn","turn_id":"tu_1","session_id":"se_1","input":"input tu_1","model":"m","instructions":"be brief"}`
	turn2 = `pr_1 {"type":"turn","turn_id":"tu_2","session_id":"se_1","input":"input tu_2","model":"m","instructions":"be brief"}`
	stop1 = `pr_1 {"type":"stop","turn_id":"tu_1"}`
)

func told(t *testing.T, rn *runners, want ...string) {
	t.Helper()
	if got := rn.take(); !reflect.DeepEqual(got, want) && (len(got) > 0 || len(want) > 0) {
		t.Errorf("told %q, want %q", got, want)
	}
}

// A pass dispatches the oldest queued turn of a connected run and tells its
// runner; every pass tells it again (the gateway drops repeats) and writes
// nothing more. After the turn_end the next turn runs.
func TestTickDispatchesAndTells(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	if st := f.state(t, "tu_1"); st != domain.TurnState(domain.Running{StartedAt: f.now}) {
		t.Fatalf("tu_1 %+v", st)
	}
	told(t, f.rn, turn1)
	states := f.records(t, "turn_state")
	f.tick(t)
	told(t, f.rn, turn1)
	if n := f.records(t, "turn_state"); n != states {
		t.Errorf("turn_state %d -> %d on a quiet pass", states, n)
	}
	f.turnEnd(t, 1, "tu_1", "completed")
	f.tick(t)
	told(t, f.rn, turn2)
	if st := f.state(t, "tu_2"); st != domain.TurnState(domain.Running{StartedAt: f.now}) {
		t.Errorf("tu_2 %+v", st)
	}
}

// A run whose runner is not connected gets no turn and is told nothing.
func TestNotConnected(t *testing.T) {
	f := newFixture(t)
	f.rn.conn = nil
	f.tick(t)
	if _, ok := f.state(t, "tu_1").(domain.Queued); !ok {
		t.Errorf("tu_1 %+v", f.state(t, "tu_1"))
	}
	told(t, f.rn)
}

// A restart (a new loop and gateway on the same database) tells the new
// connection the same turn again, and writes no turn_state for it.
func TestRestartTellsAgain(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	told(t, f.rn, turn1)
	states := f.records(t, "turn_state")
	f.rn = &runners{conn: map[domain.PodRunID]domain.AgentID{"pr_1": "ag_1"}}
	f.loop = f.newLoop()
	f.tick(t)
	told(t, f.rn, turn1)
	if n := f.records(t, "turn_state"); n != states {
		t.Errorf("turn_state %d -> %d", states, n)
	}
}

// An abort of the running turn makes the next pass tell "stop"; the turn
// stays Running until its turn_end.
func TestAbortTellsStop(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	f.rn.take()
	if _, err := f.st.AbortTurn(ctx, "tu_1", f.now, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	f.tick(t)
	told(t, f.rn, stop1)
	if _, ok := f.state(t, "tu_1").(domain.Running); !ok {
		t.Errorf("tu_1 %+v", f.state(t, "tu_1"))
	}
	f.turnEnd(t, 1, "tu_1", "aborted")
	f.tick(t)
	told(t, f.rn, turn2)
}

// A run not connected for LostAfter, counted from when this loop first saw
// it, is ended as crashed, its turn Failed. Being connected again resets it.
func TestLostRunEnds(t *testing.T) {
	f := newFixture(t)
	f.tick(t) // tu_1 runs; seen now
	f.rn.take()
	f.rn.conn = nil
	start := f.now
	f.now = start.Add(DefaultLostAfter - time.Second)
	f.tick(t)
	told(t, f.rn) // not connected: nothing to tell
	if len(f.pods.ended) != 0 {
		t.Fatalf("ended early: %v", f.pods.ended)
	}
	f.now = start.Add(DefaultLostAfter)
	f.tick(t)
	if want := []string{"pr_1 crashed"}; !reflect.DeepEqual(f.pods.ended, want) {
		t.Fatalf("ended %v", f.pods.ended)
	}
	if st, ok := f.state(t, "tu_1").(domain.Done); !ok || st.Outcome != domain.Failed {
		t.Errorf("tu_1 %+v", f.state(t, "tu_1"))
	}
	f.tick(t)
	if len(f.pods.ended) != 1 {
		t.Errorf("ended again: %v", f.pods.ended)
	}

	// A new loop counts from when it first sees the run, not from before.
	g := newFixture(t)
	g.rn.conn = nil
	g.now = t0.Add(time.Hour)
	g.tick(t)
	if len(g.pods.ended) != 0 {
		t.Errorf("a new loop ended a run at once: %v", g.pods.ended)
	}
	// Seen connected in between: counted from then.
	g.rn.conn = map[domain.PodRunID]domain.AgentID{"pr_1": "ag_1"}
	g.now = g.now.Add(DefaultLostAfter - time.Second)
	g.tick(t)
	g.rn.conn = nil
	g.now = g.now.Add(DefaultLostAfter - time.Second)
	g.tick(t)
	if len(g.pods.ended) != 0 {
		t.Errorf("ended though seen: %v", g.pods.ended)
	}
}

// A running turn whose abort was asked for AbortGrace ago takes its pod run
// with it, connected or not; the turn ends Aborted.
func TestAbortGrace(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	asked := f.now
	if _, err := f.st.AbortTurn(ctx, "tu_1", asked, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	f.now = asked.Add(DefaultAbortGrace - time.Second)
	f.tick(t)
	if len(f.pods.ended) != 0 {
		t.Fatalf("ended early: %v", f.pods.ended)
	}
	f.now = asked.Add(DefaultAbortGrace)
	f.rn.take()
	f.tick(t)
	if want := []string{"pr_1 abort_grace"}; !reflect.DeepEqual(f.pods.ended, want) {
		t.Fatalf("ended %v", f.pods.ended)
	}
	if st, ok := f.state(t, "tu_1").(domain.Done); !ok || st.Outcome != domain.Aborted {
		t.Errorf("tu_1 %+v", f.state(t, "tu_1"))
	}
	told(t, f.rn) // an ended run is told nothing
}

func TestOverdue(t *testing.T) {
	now := t0
	at := func(d time.Duration) *time.Time { x := now.Add(-d); return &x }
	cfg := Config{LostAfter: 10 * time.Minute, AbortGrace: 2 * time.Minute}
	seen := map[domain.PodRunID]time.Time{
		"pr_ok": now.Add(-time.Minute), "pr_lost": now.Add(-10 * time.Minute), "pr_both": now.Add(-11 * time.Minute),
		"pr_abort": now, "pr_young": now,
	}
	running := map[domain.PodRunID]store.RunningTurn{
		"pr_ok":    {},
		"pr_both":  {AbortAt: at(3 * time.Minute)},
		"pr_abort": {AbortAt: at(2 * time.Minute)},
		"pr_young": {AbortAt: at(2*time.Minute - time.Nanosecond)},
	}
	want := map[domain.PodRunID]string{"pr_lost": ReasonLost, "pr_both": ReasonLost, "pr_abort": ReasonAbortGrace}
	if got := overdue(now, seen, running, cfg); !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

// failing makes Schedule fail without reading anything.
type failing struct{ *store.Store }

func (failing) Schedule(context.Context, time.Time, func(domain.Snapshot) domain.Plan) (domain.Plan, error) {
	return domain.Plan{}, errors.New("busy")
}

// A failed Schedule does not stop the pass from telling the runners, and
// does not make the live runs look gone.
func TestTellsWhenScheduleFails(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	f.rn.take()
	f.loop.st = failing{f.st}
	if err := f.loop.Tick(ctx); err == nil {
		t.Error("no error")
	}
	told(t, f.rn, turn1)
	if _, ok := f.loop.lastSeen["pr_1"]; !ok {
		t.Error("pr_1 forgotten")
	}
}

// blind makes RunningTurns fail.
type blind struct{ *store.Store }

func (blind) RunningTurns(context.Context) (map[domain.PodRunID]store.RunningTurn, error) {
	return nil, errors.New("busy")
}

// Without the running turns a pass tells nothing and says why.
func TestRunningTurnsFail(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	f.rn.take()
	f.loop.st = blind{f.st}
	if err := f.loop.Tick(ctx); err == nil || !strings.Contains(err.Error(), "running turns: busy") {
		t.Errorf("err = %v", err)
	}
	told(t, f.rn)
}

// A runner that comes back while the pass runs, after the loop read the
// connections, is not ended as lost: the loop asks again before it ends one.
func TestLostRunCameBack(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	f.rn.take()
	f.rn.conn = nil
	f.now = f.now.Add(DefaultLostAfter)
	f.rn.then = map[domain.PodRunID]domain.AgentID{"pr_1": "ag_1"}
	f.tick(t)
	if len(f.pods.ended) != 0 {
		t.Fatalf("ended %v", f.pods.ended)
	}
	if !f.loop.lastSeen["pr_1"].Equal(f.now) {
		t.Errorf("seen %v, want %v", f.loop.lastSeen["pr_1"], f.now)
	}
	f.tick(t)
	told(t, f.rn, turn1)
}

// Two runs are lost in one pass, and the runner of the second comes back
// while the first is being ended: the loop asks again before each end.
func TestLostRunsAreCheckedOneByOne(t *testing.T) {
	f := newFixture(t)
	b := domain.Agent{ID: "ag_2", Name: "other", Harness: "pi", Model: "m",
		Lifetime: domain.Standing{Pod: domain.OnDemand}, Spawn: domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never}, CreatedAt: t0}
	if _, err := f.st.Spawn(ctx, t0, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: b}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	hash := make([]byte, store.HashLen)
	hash[0] = 1
	if err := f.st.StartPodRun(ctx, "ag_2", "pr_2", hash, t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	f.rn.conn = nil
	f.tick(t) // first sight of both
	f.now = f.now.Add(DefaultLostAfter)
	agents := map[domain.PodRunID]domain.AgentID{"pr_1": "ag_1", "pr_2": "ag_2"}
	f.pods.after = func(ended domain.PodRunID) {
		f.pods.after = nil
		f.rn.mu.Lock()
		defer f.rn.mu.Unlock()
		for run, agent := range agents {
			if run != ended {
				f.rn.conn = map[domain.PodRunID]domain.AgentID{run: agent}
			}
		}
	}
	f.tick(t)
	if len(f.pods.ended) != 1 {
		t.Errorf("ended %v, want only the first", f.pods.ended)
	}
}

// A connection seen in a pass counts even when that pass cannot read the
// running turns.
func TestSeenWhenRunningTurnsFail(t *testing.T) {
	f := newFixture(t)
	f.rn.conn = nil
	f.tick(t) // first sight
	f.now = f.now.Add(DefaultLostAfter - time.Second)
	f.rn.conn = map[domain.PodRunID]domain.AgentID{"pr_1": "ag_1"}
	f.loop.st = blind{f.st}
	if err := f.loop.Tick(ctx); err == nil {
		t.Fatal("no error")
	}
	f.loop.st = f.st
	f.rn.conn = nil
	f.now = f.now.Add(2 * time.Second)
	f.tick(t)
	if len(f.pods.ended) != 0 {
		t.Errorf("ended %v", f.pods.ended)
	}
}

// racing runs after right after RunningTurns has read.
type racing struct {
	*store.Store
	after func()
}

func (r racing) RunningTurns(ctx context.Context) (map[domain.PodRunID]store.RunningTurn, error) {
	m, err := r.Store.RunningTurns(ctx)
	r.after()
	return m, err
}

// The abort deadline loses to a turn_end that commits after the loop read
// the turn as running: the run lives on.
func TestAbortGraceLosesToTurnEnd(t *testing.T) {
	f := newFixture(t)
	f.tick(t)
	if _, err := f.st.AbortTurn(ctx, "tu_1", f.now, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(DefaultAbortGrace)
	f.loop.st = racing{f.st, func() { f.turnEnd(t, 1, "tu_1", "aborted") }}
	f.tick(t)
	if n := f.records(t, "pod_stopped"); n != 0 {
		t.Errorf("%d pod_stopped", n)
	}
	if st, ok := f.state(t, "tu_1").(domain.Done); !ok || st.Outcome != domain.Aborted {
		t.Errorf("tu_1 %+v", f.state(t, "tu_1"))
	}
	f.loop.st = f.st
	f.rn.take()
	f.tick(t)
	told(t, f.rn, turn2) // the same run goes on
}

// Run passes on every Wake, and Wake never blocks.
func TestRunWakes(t *testing.T) {
	f := newFixture(t)
	c, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- f.loop.Run(c) }()
	calls := func() int { f.rn.mu.Lock(); defer f.rn.mu.Unlock(); return f.rn.calls }
	for i := 0; i < 3; i++ {
		before := calls()
		for j := 0; j < 5; j++ {
			f.loop.Wake()
		}
		deadline := time.Now().Add(Every / 3) // well before the timed pass
		for calls() == before && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if calls() == before {
			t.Fatal("no pass after Wake")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

// A run that someone else ended (`factoryd pod-run`) is forgotten: the
// loop does not end it again.
func TestEndedElsewhere(t *testing.T) {
	f := newFixture(t)
	f.rn.conn = nil
	f.tick(t)
	if err := f.st.EndPodRun(ctx, "pr_1", f.now, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	f.tick(t)
	f.now = f.now.Add(DefaultLostAfter)
	f.tick(t)
	if len(f.pods.ended) != 0 {
		t.Errorf("ended %v", f.pods.ended)
	}
}

// The limits reach domain.Schedule: an agent without a pod waits for one,
// not for room.
func TestWaitsForAPod(t *testing.T) {
	f := newFixture(t)
	if err := f.st.EndPodRun(ctx, "pr_1", f.now, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	f.tick(t)
	if st := f.state(t, "tu_1"); st != domain.TurnState(domain.Queued{Reason: domain.WaitPod}) {
		t.Errorf("tu_1 %+v", st)
	}
}

// The boundary of a change to an agent (PATCH /api/v1/agents/{id}): the
// values go with each "turn" the loop builds, from what RunningTurns read.
// A change that commits after that read and before the Tell does not reach
// that Tell: the first "turn" carries the old values, and the next pass
// tells the same turn again with the new ones. The boundary is the read, as
// proto/api says: a runner that has received the first ignores the repeat
// (R1); a first still in the gateway's slot may be replaced by it. What the turn ran
// with is its context record.
func TestChangeBetweenReadAndTell(t *testing.T) {
	f := newFixture(t)
	f.loop.st = racing{f.st, func() {
		if _, err := f.st.UpdateAgent(ctx, f.now, "ag_1", func(domain.Agent) (string, string, json.RawMessage, error) {
			return "m2", "be long", json.RawMessage(`{"by":{"type":"user","device":"dv_1"}}`), nil
		}); err != nil {
			t.Error(err)
		}
	}}
	f.tick(t)
	told(t, f.rn, turn1) // read before the commit: the old values
	f.loop.st = f.st
	f.tick(t)
	told(t, f.rn, strings.Replace(turn1, `"model":"m","instructions":"be brief"`, `"model":"m2","instructions":"be long"`, 1))
	if st := f.state(t, "tu_1"); st != domain.TurnState(domain.Running{StartedAt: f.now}) {
		t.Errorf("tu_1 %+v: the change touched the turn", st)
	}
}
