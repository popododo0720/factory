package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
)

// Stage 3 (Shared 2026-12-01-stage3-pods, rationale 8절 S3): the loop with a
// Cluster, a fake one, over a real store, on a clock of the test's.

// cluster is a fake Cluster. Its pods are kept by run, each "running" or
// "exited", and Sync judges them as internal/compute does: a pod of no kept
// run is deleted; a kept run with no pod is pod_gone, with an exited one
// pod_exited.
type cluster struct {
	images    map[domain.HarnessName]string
	pods      map[domain.PodRunID]string
	cap       domain.ClusterCapacity
	capCalls  int
	started   []domain.PodRunID
	tokens    []string
	syncs     int
	exit      bool                            // the pods it starts exit at once
	failCap   func() error                    // when set: Capacity fails with what it returns
	failStart func(run domain.PodRunID) error // when set: Start fails with what it returns, making nothing
	failSync  func() error                    // when set: Sync fails with what it returns, deleting nothing
	failDel   func() error                    // when set: each delete fails with what it returns; Sync still judges, as compute.Kube does
	inSync    func()                          // when set: runs in each Sync, before it judges
}

func (c *cluster) Capacity(context.Context) (domain.ClusterCapacity, error) {
	c.capCalls++
	if c.failCap != nil {
		if err := c.failCap(); err != nil {
			return domain.ClusterCapacity{}, err
		}
	}
	return c.cap, nil
}

func (c *cluster) Image(h domain.HarnessName) (string, bool) {
	i, ok := c.images[h]
	return i, ok
}

func (c *cluster) Start(_ context.Context, _ domain.Agent, run domain.PodRunID, token string) error {
	if c.failStart != nil {
		if err := c.failStart(run); err != nil {
			return err
		}
	}
	c.started = append(c.started, run)
	c.tokens = append(c.tokens, token)
	c.pods[run] = "running"
	if c.exit {
		c.pods[run] = "exited"
	}
	return nil
}

func (c *cluster) Sync(_ context.Context, keep map[domain.PodRunID]domain.AgentID) (map[domain.PodRunID]string, error) {
	c.syncs++
	if c.failSync != nil {
		if err := c.failSync(); err != nil {
			return nil, err
		}
	}
	if c.inSync != nil {
		c.inSync()
	}
	var errs []error
	for run := range c.pods {
		if _, ok := keep[run]; !ok {
			if c.failDel != nil {
				if err := c.failDel(); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			delete(c.pods, run)
		}
	}
	gone := map[domain.PodRunID]string{}
	for run := range keep {
		switch c.pods[run] {
		case "":
			gone[run] = "pod_gone"
		case "exited":
			gone[run] = "pod_exited"
		}
	}
	return gone, errors.Join(errs...)
}

// lastRun: the run minted last.
func (c *cluster) lastRun(f *podFixture) domain.PodRunID {
	return domain.PodRunID(fmt.Sprintf("pr_s%d", f.pods.minted))
}

// once: an error the first time, then none.
func once(msg string) func() error {
	done := false
	return func() error {
		if done {
			return nil
		}
		done = true
		return errors.New(msg)
	}
}

type podFixture struct {
	st   *store.Store
	rn   *runners
	pods *pods
	cl   *cluster
	now  time.Time
	loop *Loop
	t    *testing.T
}

// newPodFixture: a store with these agents (harness pi, image "img"), no
// pod run, no runner connected, the loop with the fake cluster.
func newPodFixture(t *testing.T, lim domain.Limits, agents ...domain.Agent) *podFixture {
	t.Helper()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, a := range agents {
		if _, err := st.Spawn(ctx, t0, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
			return domain.SpawnAllowed{Resolved: a}, json.RawMessage(`{}`), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	f := &podFixture{st: st, rn: &runners{conn: map[domain.PodRunID]domain.AgentID{}}, now: t0.Add(time.Minute), t: t,
		cl: &cluster{images: map[domain.HarnessName]string{"pi": "img"}, pods: map[domain.PodRunID]string{}}}
	f.pods = &pods{st: st, now: &f.now}
	f.loop = New(f.st, f.rn, f.pods, Config{Limits: lim, Now: func() time.Time { return f.now }, Cluster: f.cl})
	return f
}

func agent(id domain.AgentID, mode domain.PodMode) domain.Agent {
	return domain.Agent{ID: id, Name: string(id), Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: mode},
		Spawn: domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never}, CreatedAt: t0}
}

var podLimits = domain.Limits{MaxDepth: 3, MaxChildren: 5, MaxRunningPods: 4, MaxAlwaysOnPods: 2, SleepAfterIdle: time.Hour}

// tick: one pass; its error is the test's failure.
func (f *podFixture) tick() {
	f.t.Helper()
	if err := f.loop.Tick(ctx); err != nil {
		f.t.Fatal(err)
	}
}

// live: each agent's live pod run, read from the store.
func (f *podFixture) live() map[domain.AgentID]domain.PodRunID {
	f.t.Helper()
	out := map[domain.AgentID]domain.PodRunID{}
	if _, err := f.st.Schedule(ctx, f.now, func(s domain.Snapshot) domain.Plan {
		for a, p := range s.Pods {
			out[a] = p.Run
		}
		return domain.Plan{}
	}); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// stopped: the reasons of every pod_stopped record, as stored, in order.
func (f *podFixture) stopped() []string {
	f.t.Helper()
	evs, _, err := f.st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{"pod_stopped"}}, 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		var p struct{ Reason string }
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, p.Reason)
	}
	return out
}

// turn creates a turn for the agent.
func (f *podFixture) turn(id domain.TurnID, a domain.AgentID) {
	f.t.Helper()
	if _, _, err := f.st.CreateTurn(ctx, f.now, store.NewTurn{ID: id, NewSession: domain.SessionID("se_" + string(id)), Agent: a,
		From: domain.UserPrincipal("dv_1"), Session: domain.NewSession{}, Input: "input"},
		func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		}); err != nil {
		f.t.Fatal(err)
	}
}

// turnEnd stores the turn's turn_end, from the agent's live run.
func (f *podFixture) turnEnd(id domain.TurnID, a domain.AgentID) {
	f.t.Helper()
	line := fmt.Sprintf(`{"type":"turn_end","turn_id":%q,"outcome":"completed"}`, id)
	if _, err := f.st.AppendAdapterEvents(ctx, a, f.live()[a], []domain.Event{{Seq: 1, Turn: id, At: f.now, Type: "turn_end", Payload: json.RawMessage(line)}}); err != nil {
		f.t.Fatal(err)
	}
}

// connect: the runner of each agent's live run is connected, as the gateway
// has it: recorded in the store, then listed.
func (f *podFixture) connect(as ...domain.AgentID) {
	f.t.Helper()
	live := f.live()
	for _, a := range as {
		if err := f.st.RunConnected(ctx, live[a], f.now); err != nil {
			f.t.Fatal(err)
		}
		f.rn.conn[live[a]] = a
	}
}

// unstarted: the agent's failed starts in a row, as the store has them.
func (f *podFixture) unstarted(a domain.AgentID) domain.Unstarted {
	f.t.Helper()
	var out domain.Unstarted
	if _, err := f.st.Schedule(ctx, f.now, func(s domain.Snapshot) domain.Plan {
		out = s.Unstarted[a]
		return domain.Plan{}
	}); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// settled: each of these agents has one live run, the cluster has a running
// pod for each of them and nothing else, and one more pass (later, quiet)
// starts, ends and writes nothing.
func (f *podFixture) settled(as ...domain.AgentID) {
	f.t.Helper()
	live := f.live()
	want := map[domain.PodRunID]string{}
	for _, a := range as {
		run, ok := live[a]
		if !ok {
			f.t.Fatalf("%s has no live run (live %v, cluster %v, stopped %q)", a, live, f.cl.pods, f.stopped())
		}
		want[run] = "running"
	}
	if len(live) != len(as) || !maps.Equal(f.cl.pods, want) {
		f.t.Fatalf("live runs %v, cluster %v; want one running pod for each of %v", live, f.cl.pods, as)
	}
	started, stopped := len(f.cl.started), len(f.stopped())
	f.now = f.now.Add(time.Minute)
	f.tick()
	if len(f.cl.started) != started || len(f.stopped()) != stopped || !maps.Equal(f.cl.pods, want) {
		f.t.Fatalf("a quiet pass changed things: started %v, stopped %q, cluster %v", f.cl.started[started:], f.stopped()[stopped:], f.cl.pods)
	}
}

// Without a Cluster the pass is what it was: StartPods are left alone.
func TestNoClusterStartsNothing(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.loop.cfg.Cluster = nil
	f.tick()
	if f.pods.minted != 0 || len(f.cl.started) != 0 || f.cl.syncs != 0 {
		t.Errorf("minted %d, started %v, syncs %d", f.pods.minted, f.cl.started, f.cl.syncs)
	}
}

// 7절 row 1: an always agent gets a run and its pod in the next pass, once.
// The token goes to the pod and nowhere else the loop writes.
func TestAlwaysStartsAtOnce(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.tick()
	if !slices.Equal(f.cl.started, []domain.PodRunID{"pr_s1"}) || f.live()["ag_lead"] != "pr_s1" || f.cl.tokens[0] != "pod.t1" {
		t.Fatalf("started %v, live %v, tokens %v", f.cl.started, f.live(), f.cl.tokens)
	}
	evs, _, err := f.st.EventsAfter(ctx, 0, store.EventFilter{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if strings.Contains(string(e.Payload), "pod.t1") {
			t.Errorf("the token is in a %s record", e.Type)
		}
	}
	f.settled("ag_lead")
}

// 7절 row 2: the pod is deleted, or exits; its run ends (pod_gone,
// pod_exited) and the next pass starts a new one. A runner that was seen
// connected comes back at once, however many starts failed before.
func TestADeletedPodComesBack(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		do           func(f *podFixture, run domain.PodRunID)
	}{
		{"deleted", "pod_gone", func(f *podFixture, run domain.PodRunID) { delete(f.cl.pods, run) }},
		{"exited", "pod_exited", func(f *podFixture, run domain.PodRunID) { f.cl.pods[run] = "exited" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
			fail := 3
			f.cl.failStart = func(domain.PodRunID) error {
				if fail > 0 {
					fail--
					return errors.New("no room")
				}
				return nil
			}
			for len(f.cl.started) == 0 {
				f.loop.Tick(ctx) // the failed starts are the case's own
				f.now = f.now.Add(time.Minute)
			}
			f.connect("ag_lead")
			f.tick() // seen connected: its retry is forgotten
			run := f.live()["ag_lead"]
			c.do(f, run)
			f.now = f.now.Add(DefaultSyncEvery)
			f.tick()
			if got := f.stopped(); got[len(got)-1] != c.reason || f.live()["ag_lead"] == run {
				t.Fatalf("stopped %q, live %v", got, f.live())
			}
			// Its first start after that fails too: that is its first failure
			// (the three before it were forgotten), so it is tried again at once.
			fail = 1
			f.loop.Tick(ctx)
			if got := f.stopped(); got[len(got)-1] != ReasonStartFailed {
				t.Fatalf("stopped %q, want the last %s", got, ReasonStartFailed)
			}
			f.tick() // no time passes
			if f.live()["ag_lead"] == "" || f.cl.pods[f.live()["ag_lead"]] != "running" {
				t.Fatalf("not started again at once: live %v, cluster %v", f.live(), f.cl.pods)
			}
			f.settled("ag_lead")
		})
	}
}

// 7절 row 3: no room; a new turn for an on_demand agent makes room by
// stopping the idle one (evicted) and starts the pod of the new one in the
// same pass; the evicted pod goes.
func TestRoomIsMadeForANewTurn(t *testing.T) {
	lim := podLimits
	lim.MaxRunningPods, lim.MaxAlwaysOnPods = 2, 1
	f := newPodFixture(t, lim, agent("ag_lead", domain.AlwaysOn), agent("ag_oc", domain.OnDemand), agent("ag_bot", domain.OnDemand))
	f.turn("tu_1", "ag_oc")
	f.tick()
	f.connect("ag_lead", "ag_oc")
	f.tick() // tu_1 runs
	f.turnEnd("tu_1", "ag_oc")
	f.now = f.now.Add(time.Minute)
	f.tick()
	f.settled("ag_lead", "ag_oc")
	oc := f.live()["ag_oc"]
	f.turn("tu_2", "ag_bot")
	f.tick()
	if got := f.pods.ended; !slices.Equal(got, []string{string(oc) + " evicted"}) {
		t.Errorf("ended %q, want %s evicted", got, oc)
	}
	bot := f.live()["ag_bot"]
	if bot == "" || f.cl.pods[bot] != "running" || f.cl.pods[oc] != "" {
		t.Errorf("live %v, cluster %v", f.live(), f.cl.pods)
	}
}

// 7절 row 4: every pod is working; a new always agent waits (no start), and
// gets its pod when one of them is done.
func TestAllBusyWaits(t *testing.T) {
	lim := podLimits
	lim.MaxRunningPods, lim.MaxAlwaysOnPods = 2, 1
	f := newPodFixture(t, lim, agent("ag_w1", domain.OnDemand), agent("ag_w2", domain.OnDemand))
	f.turn("tu_1", "ag_w1")
	f.turn("tu_2", "ag_w2")
	f.tick()
	f.connect("ag_w1", "ag_w2")
	f.tick() // both run
	if _, err := f.st.Spawn(ctx, f.now, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: agent("ag_late", domain.AlwaysOn)}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	started := len(f.cl.started)
	for i := 0; i < 3; i++ {
		f.now = f.now.Add(time.Minute)
		f.tick()
	}
	if len(f.cl.started) != started {
		t.Fatalf("started %v while every pod works", f.cl.started[started:])
	}
	f.turnEnd("tu_1", "ag_w1")
	f.tick()
	if _, ok := f.live()["ag_late"]; !ok {
		t.Fatalf("ag_late has no run after a pod became free: live %v, stopped %q", f.live(), f.stopped())
	}
}

// The model's property (proof/model_main.go), with a failure put at each
// step: a few passes later each always agent has one live run with one
// running pod, nothing of another run is left, and a quiet pass touches
// nothing.
func TestConvergesAfterAFailureAtEachStep(t *testing.T) {
	cases := []struct {
		name string
		set  func(f *podFixture) // before the first pass
		then func(f *podFixture) // after it settled once (nil: nothing)
	}{
		{"NewPodRun fails", func(f *podFixture) {
			fail := once("disk full")
			f.pods.failNew = func(domain.AgentID) error { return fail() }
		}, nil},
		{"Start fails", func(f *podFixture) {
			fail := once("no room")
			f.cl.failStart = func(domain.PodRunID) error { return fail() }
		}, nil},
		{"Start fails, and so does the end of its run", func(f *podFixture) {
			fs, fe := once("no room"), once("busy")
			f.cl.failStart = func(domain.PodRunID) error { return fs() }
			f.pods.failEnd = func(_ domain.PodRunID, why string) error {
				if why == ReasonStartFailed {
					return fe()
				}
				return nil
			}
		}, nil},
		{"the server dies between NewPodRun and Start", func(f *podFixture) {
			fs, fe := once("killed"), once("killed")
			f.cl.failStart = func(domain.PodRunID) error { return fs() }
			f.pods.failEnd = func(domain.PodRunID, string) error { return fe() }
			f.pods.after = nil
		}, nil},
		{"the listing fails", func(f *podFixture) { f.cl.failSync = once("unreachable") }, nil},
		{"a pod is deleted from outside", nil, func(f *podFixture) { delete(f.cl.pods, f.live()["ag_a"]) }},
		{"a pod exits", nil, func(f *podFixture) { f.cl.pods[f.live()["ag_b"]] = "exited" }},
		{"both pods go, and the end of one fails", nil, func(f *podFixture) {
			clear(f.cl.pods)
			f.pods.failEnd = func(domain.PodRunID, string) error { f.pods.failEnd = nil; return errors.New("busy") }
		}},
		{"a run is ended elsewhere", nil, func(f *podFixture) {
			if err := f.st.EndPodRun(ctx, f.live()["ag_a"], f.now, json.RawMessage(`{"reason":"crashed"}`)); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"a run is made by hand (factoryd pod-run), with no pod", nil, func(f *podFixture) {
			hash := make([]byte, store.HashLen)
			if _, err := f.st.ReplacePodRun(ctx, "ag_a", "pr_hand", hash, f.now, json.RawMessage(`{}`), "replaced"); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"a pod of no run", nil, func(f *podFixture) { f.cl.pods["pr_stray"] = "running" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn), agent("ag_b", domain.AlwaysOn))
			converge := func() {
				for i := 0; i < 8; i++ {
					f.loop.Tick(ctx) // a failure is the case's own
					f.now = f.now.Add(15 * time.Second)
				}
				f.settled("ag_a", "ag_b")
			}
			if c.set != nil {
				c.set(f)
				if c.name == "the server dies between NewPodRun and Start" {
					f.loop.Tick(ctx)
					f.loop = New(f.st, f.rn, f.pods, f.loop.cfg) // what it kept in memory is gone
				}
			}
			converge()
			if c.then != nil {
				c.then(f)
				converge()
			}
		})
	}
}

// A listing that fails ends nothing, however long: what could not be read
// is not gone. Once it reads again, the runs whose pods went are ended.
func TestAFailedListingEndsNothing(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn))
	f.tick()
	f.settled("ag_a")
	run := f.live()["ag_a"]
	clear(f.cl.pods)
	f.cl.failSync = func() error { return errors.New("unreachable") }
	for i := 0; i < 5; i++ {
		f.now = f.now.Add(time.Minute)
		if err := f.loop.Tick(ctx); err == nil || !strings.Contains(err.Error(), "unreachable") {
			t.Fatalf("err %v", err)
		}
	}
	if got := f.stopped(); len(got) != 0 || f.live()["ag_a"] != run {
		t.Fatalf("stopped %q, live %v", got, f.live())
	}
	f.cl.failSync = nil
	f.now = f.now.Add(time.Minute)
	f.tick()
	if got := f.stopped(); !slices.Equal(got, []string{"pod_gone"}) {
		t.Errorf("stopped %q", got)
	}
}

// Quiet passes read the cluster once per SyncEvery, however many there are
// (a pass runs on every commit).
func TestQuietPassesReadOncePerSyncEvery(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn))
	f.tick()
	f.settled("ag_a")
	syncs := f.cl.syncs
	for i := 0; i < 10; i++ {
		f.tick() // wake-ups, no time passes
	}
	if f.cl.syncs != syncs {
		t.Errorf("%d listings in passes at one moment", f.cl.syncs-syncs)
	}
	for i := 0; i < 20; i++ {
		f.now = f.now.Add(time.Second)
		f.tick()
	}
	if got := f.cl.syncs - syncs; got != 20/int(DefaultSyncEvery/time.Second) {
		t.Errorf("%d listings in 20 quiet passes over 20s, want one per %v", got, DefaultSyncEvery)
	}
}

// A harness whose pods cannot start, or exit at once, writes its pair of
// records (pod_started, pod_stopped) once every five minutes, not every
// pass, once the back-off has grown.
func TestAHarnessThatCannotStart(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		set          func(f *podFixture)
	}{
		{"Start fails", ReasonStartFailed, func(f *podFixture) {
			f.cl.failStart = func(domain.PodRunID) error { return errors.New("bad image") }
		}},
		{"its pods exit", "pod_exited", func(f *podFixture) { f.cl.exit = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn))
			c.set(f)
			var at []time.Time // when each run was minted
			for end := f.now.Add(time.Hour); f.now.Before(end); f.now = f.now.Add(Every) {
				n := f.pods.minted
				f.loop.Tick(ctx)
				if f.pods.minted > n {
					at = append(at, f.now)
				}
			}
			for i := 1; i < len(at); i++ {
				if gap := at[i].Sub(at[i-1]); gap < domain.StartWait(i) || gap > domain.StartWait(i)+2*Every { // after i ends in a row
					t.Errorf("start %d came %v after the one before, want %v", i+1, gap, domain.StartWait(i))
				}
			}
			last := 0
			for _, a := range at {
				if a.After(at[len(at)-1].Add(-30 * time.Minute)) {
					last++
				}
			}
			if last > 6 {
				t.Errorf("%d starts in the last 30 minutes, want one per %v", last, domain.StartWaitMost)
			}
			if got := f.stopped(); len(got) != len(at) || slices.ContainsFunc(got, func(r string) bool { return r != c.reason }) {
				t.Errorf("stopped %q, want %d × %s", got, len(at), c.reason)
			}
		})
	}
}

// Every reason a pass stops a pod with: the plan's (idle, evicted,
// agent_done), the loop's (start_failed, crashed) and the cluster's
// (pod_gone, pod_exited), each in its pod_stopped record.
func TestEachStopHasItsReason(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		f := newPodFixture(t, podLimits, agent("ag_oc", domain.OnDemand))
		f.turn("tu_1", "ag_oc")
		f.tick()
		f.connect("ag_oc")
		f.tick()
		f.turnEnd("tu_1", "ag_oc")
		f.now = f.now.Add(podLimits.SleepAfterIdle)
		f.tick()
		if got := f.stopped(); !slices.Equal(got, []string{"idle"}) || len(f.cl.pods) != 0 {
			t.Errorf("stopped %q, cluster %v", got, f.cl.pods)
		}
	})
	t.Run("agent_done", func(t *testing.T) {
		// No stored plan has it yet (DeleteDone is stage 5's): the plan as the
		// store returns it gets it.
		f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn))
		f.tick()
		f.loop.st = withStop{f.st, "ag_a", domain.StopAgentDone}
		f.tick()
		if got := f.stopped(); !slices.Equal(got, []string{"agent_done"}) {
			t.Errorf("stopped %q", got)
		}
	})
	t.Run("crashed, and it counts for the back-off", func(t *testing.T) {
		f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn))
		f.tick()
		f.tick() // the mint's commit wakes the loop: this pass reads the run
		f.now = f.now.Add(DefaultLostAfter)
		f.tick()
		if got := f.stopped(); !slices.Equal(got, []string{ReasonLost}) || f.unstarted("ag_a").N != 1 {
			t.Errorf("stopped %q, retry %+v", got, f.unstarted("ag_a"))
		}
	})
	// evicted: TestRoomIsMadeForANewTurn; start_failed and pod_exited:
	// TestAHarnessThatCannotStart; pod_gone, pod_exited:
	// TestADeletedPodComesBack.
}

// withStop is the store, with one more stop in the plan it returns.
type withStop struct {
	*store.Store
	a   domain.AgentID
	why domain.StopReason
}

func (s withStop) Schedule(ctx context.Context, now time.Time, decide func(domain.Snapshot) domain.Plan) (domain.Plan, error) {
	p, err := s.Store.Schedule(ctx, now, decide)
	if err == nil {
		p.StopPods[s.a] = s.why
	}
	return p, err
}

// A failed Schedule leaves the cluster alone: no start, no stop, no
// listing. Both ways it fails: before reading anything, and after decide
// ran (the plan was not applied).
func TestAFailedScheduleLeavesTheClusterAlone(t *testing.T) {
	for _, c := range []struct {
		name string
		st   func(*store.Store) Store
	}{
		{"before reading", func(st *store.Store) Store { return failing{st} }},
		{"after deciding", func(st *store.Store) Store { return decidedThenFailed{st} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn), agent("ag_oc", domain.OnDemand))
			f.tick()
			syncs := f.cl.syncs
			clear(f.cl.pods)
			f.loop.st = c.st(f.st)
			f.now = f.now.Add(time.Minute)
			f.turn("tu_1", "ag_oc") // StartPods would have it
			if err := f.loop.Tick(ctx); err == nil {
				t.Fatal("no error")
			}
			if f.cl.syncs != syncs || len(f.stopped()) != 0 || f.pods.minted != 1 {
				t.Errorf("syncs %d -> %d, stopped %q, minted %d", syncs, f.cl.syncs, f.stopped(), f.pods.minted)
			}
		})
	}
}

// decidedThenFailed: Schedule reads and decides, then fails, as a commit
// that fails would.
type decidedThenFailed struct{ *store.Store }

func (s decidedThenFailed) Schedule(ctx context.Context, now time.Time, decide func(domain.Snapshot) domain.Plan) (domain.Plan, error) {
	p, _ := s.Store.Schedule(ctx, now, func(snap domain.Snapshot) domain.Plan { decide(snap); return domain.Plan{} })
	return p, errors.New("commit failed")
}

// A run that is gone and lost in the same pass is ended once, as gone.
func TestARunEndsOnce(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn))
	f.tick()
	run := f.live()["ag_a"]
	clear(f.cl.pods)
	f.now = f.now.Add(DefaultLostAfter)
	f.tick()
	if want := []string{string(run) + " pod_gone"}; !slices.Equal(f.pods.ended, want) || f.unstarted("ag_a").N != 1 {
		t.Errorf("ended %q, want %q; retry %+v", f.pods.ended, want, f.unstarted("ag_a"))
	}
}

// review #102 r1: the plan counted the room of an eviction that failed to
// commit; the start that needed it waits for the next pass's plan, so the
// limit holds.
func TestAFailedEvictionStartsNothing(t *testing.T) {
	lim := podLimits
	lim.MaxRunningPods, lim.MaxAlwaysOnPods = 1, 1
	f := newPodFixture(t, lim, agent("ag_oc", domain.OnDemand), agent("ag_bot", domain.OnDemand))
	f.turn("tu_1", "ag_oc")
	f.tick()
	f.connect("ag_oc")
	f.tick() // tu_1 runs
	f.turnEnd("tu_1", "ag_oc")
	f.now = f.now.Add(time.Minute)
	f.tick()
	oc := f.live()["ag_oc"]
	f.turn("tu_2", "ag_bot")
	f.pods.failEnd = func(run domain.PodRunID, reason string) error {
		if reason == "evicted" {
			return errors.New("disk full")
		}
		return nil
	}
	f.loop.Tick(ctx) // the failed end is the case's own
	if live := f.live(); live["ag_bot"] != "" || len(f.cl.pods) != 1 || f.cl.pods[oc] != "running" {
		t.Fatalf("after the failed eviction: live %v, cluster %v", live, f.cl.pods)
	}
	f.pods.failEnd = nil
	f.tick()
	if live := f.live(); live["ag_bot"] == "" || live["ag_oc"] != "" || len(f.cl.pods) != 1 {
		t.Fatalf("next pass: live %v, cluster %v", live, f.cl.pods)
	}
}

// review #102 r1: an agent whose next start waits takes no room, so another
// agent's turn gets a pod at once.
func TestARetryingAgentHoldsNoRoom(t *testing.T) {
	lim := podLimits
	lim.MaxRunningPods, lim.MaxAlwaysOnPods = 1, 1
	f := newPodFixture(t, lim, agent("ag_lead", domain.AlwaysOn), agent("ag_oc", domain.OnDemand))
	fails := 2
	f.cl.failStart = func(domain.PodRunID) error {
		if fails > 0 {
			fails--
			return errors.New("no image")
		}
		return nil
	}
	f.loop.Tick(ctx)
	f.loop.Tick(ctx) // two failures: lead waits 10s
	if r := f.unstarted("ag_lead"); r.N != 2 || !r.HeldAt(f.now) {
		t.Fatalf("retry %+v, want n 2 and a wait", r)
	}
	f.turn("tu_1", "ag_oc")
	f.tick()
	if live := f.live(); live["ag_oc"] == "" || live["ag_lead"] != "" {
		t.Fatalf("live %v: ag_oc should have the room while ag_lead waits", live)
	}
}

// review #102 r1: a connection the gateway still lists for an ended run
// does not reset the agent's retry; one seen right before the lost check
// does, as at the start of a pass.
func TestOnlyTheLiveRunsConnectionCounts(t *testing.T) {
	t.Run("an ended run still listed", func(t *testing.T) {
		f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
		f.cl.failStart = func(domain.PodRunID) error { return errors.New("no image") }
		f.loop.Tick(ctx)
		f.rn.conn[f.cl.lastRun(f)] = "ag_lead" // the run that just ended
		for i := 0; i < 5; i++ {
			f.loop.Tick(ctx) // no time passes
		}
		if n := f.pods.minted; n != 2 {
			t.Errorf("%d starts with no time passing, want 2 (0, then a wait of %v)", n, domain.StartWait(2))
		}
	})
	t.Run("seen at the lost check", func(t *testing.T) {
		f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
		fails := 2
		f.cl.failStart = func(domain.PodRunID) error {
			if fails > 0 {
				fails--
				return errors.New("no room")
			}
			return nil
		}
		for len(f.cl.started) == 0 {
			f.loop.Tick(ctx)
			f.now = f.now.Add(time.Minute)
		}
		run := f.live()["ag_lead"]
		f.now = f.now.Add(DefaultLostAfter)
		if err := f.st.RunConnected(ctx, run, f.now); err != nil { // the gateway records it, then lists it
			t.Fatal(err)
		}
		f.rn.then = map[domain.PodRunID]domain.AgentID{run: "ag_lead"} // not at the start of the pass, then yes
		f.tick()
		if f.live()["ag_lead"] != run {
			t.Fatalf("run %s ended though its runner was there at the check: live %v", run, f.live())
		}
		f.rn.conn = map[domain.PodRunID]domain.AgentID{}
		delete(f.cl.pods, run)
		f.now = f.now.Add(DefaultSyncEvery)
		f.tick() // pod_gone
		f.tick() // no time passes
		if again := f.live()["ag_lead"]; again == "" || again == run {
			t.Fatalf("not started again at once: live %v, retry %+v", f.live(), f.unstarted("ag_lead"))
		}
	})
}

// review #102 r1: each run's LostAfter counts from its own mint, also when
// starting the ones before it took time.
func TestLostAfterCountsFromEachMint(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn), agent("ag_b", domain.AlwaysOn))
	first := true
	f.cl.failStart = func(domain.PodRunID) error {
		if first {
			first = false
			f.now = f.now.Add(DefaultLostAfter) // the first Start takes that long
		}
		return nil
	}
	f.tick()
	second := f.cl.started[1]
	f.loop.Tick(ctx) // no time passes; the first is lost by now
	if slices.Contains(f.pods.ended, string(second)+" crashed") {
		t.Errorf("%s, minted %v after the pass began, ended as crashed: %q", second, DefaultLostAfter, f.pods.ended)
	}
}

// review #102 r1: what the loop knows of a run goes with the run, also of
// one minted and ended in the same pass.
func TestNothingIsKeptOfEndedRuns(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.cl.failStart = func(domain.PodRunID) error { return errors.New("no image") }
	for i := 0; i < 5; i++ {
		f.loop.Tick(ctx)
		f.now = f.now.Add(domain.StartWaitMost)
	}
	if f.pods.minted != 5 || len(f.loop.lastSeen) != 0 {
		t.Errorf("after %d failed starts: lastSeen %v", f.pods.minted, f.loop.lastSeen)
	}
}

// review #102 r2: a pass whose snapshot cannot be read proves no run alive.
// The run that just ended as crashed is still listed by the gateway at the
// lost check of such a pass; the agent's retry stays.
func TestAnUnreadPassForgetsNoRetry(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.cl.failStart = func(domain.PodRunID) error {
		if f.pods.minted == 1 {
			return errors.New("no room")
		}
		return nil
	}
	f.loop.Tick(ctx) // pr_s1: start_failed, no wait
	f.tick()         // pr_s2 runs; its runner never comes
	f.tick()         // the mint's commit wakes the loop: this pass reads the run
	crashed := f.live()["ag_lead"]
	f.now = f.now.Add(DefaultLostAfter)
	f.tick() // pr_s2: crashed, a wait of domain.StartWait(2)
	if r := f.unstarted("ag_lead"); r.N != 2 || !r.HeldAt(f.now) {
		t.Fatalf("retry %+v after %s crashed, want n 2 and a wait", r, crashed)
	}
	f.loop.st = failing{f.st}
	f.rn.then = map[domain.PodRunID]domain.AgentID{crashed: "ag_lead"} // listed at the lost check
	f.loop.Tick(ctx)
	f.loop.st = f.st
	f.tick() // no time passes
	if f.pods.minted != 2 {
		t.Errorf("%d runs minted, want 2: the wait was forgotten (retry %+v)", f.pods.minted, f.unstarted("ag_lead"))
	}
}

// review #102 r2: the wait counts from the failed run's end, not from the
// start of the pass: a Start that took 13s leaves a wait of 10s after it,
// and the only room goes to another agent's turn.
func TestTheWaitCountsFromTheEnd(t *testing.T) {
	lim := podLimits
	lim.MaxRunningPods, lim.MaxAlwaysOnPods = 1, 1
	f := newPodFixture(t, lim, agent("ag_lead", domain.AlwaysOn), agent("ag_oc", domain.OnDemand))
	f.cl.failStart = func(domain.PodRunID) error {
		switch f.pods.minted {
		case 1:
			return errors.New("no image")
		case 2:
			f.now = f.now.Add(13 * time.Second)
			return errors.New("no image, slowly")
		}
		return nil
	}
	f.loop.Tick(ctx) // fails at once: no wait
	f.loop.Tick(ctx) // fails 13s later: a wait of domain.StartWait(2) from then
	f.turn("tu_1", "ag_oc")
	f.tick() // no time passes
	if live := f.live(); live["ag_oc"] == "" || live["ag_lead"] != "" {
		t.Fatalf("live %v: ag_oc's turn should have the room while ag_lead waits (retry %+v, now %v)", live, f.unstarted("ag_lead"), f.now)
	}
}

// review #102 r2: without a cluster (pod runs made by hand) nothing holds an
// agent back: a turn from the agent busy in the only room to one whose runs
// were lost fails at once for capacity, as it did before S3.
func TestNoClusterHoldsNothing(t *testing.T) {
	lim := podLimits
	lim.MaxRunningPods = 1
	f := newPodFixture(t, lim, agent("ag_x", domain.OnDemand), agent("ag_y", domain.OnDemand))
	f.loop.cfg.Cluster = nil
	byHand := func(a domain.AgentID, run domain.PodRunID) {
		t.Helper()
		hash := make([]byte, store.HashLen)
		copy(hash, run)
		if err := f.st.StartPodRun(ctx, a, run, hash, f.now, json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	for _, run := range []domain.PodRunID{"pr_m1", "pr_m2"} {
		byHand("ag_x", run)
		f.tick()
		f.now = f.now.Add(DefaultLostAfter)
		f.tick() // crashed: its runner never came
	}
	byHand("ag_y", "pr_y")
	f.rn.conn["pr_y"] = "ag_y"
	f.turn("tu_y", "ag_y")
	f.tick() // tu_y runs: ag_y is busy in the only room
	if _, _, err := f.st.CreateTurn(ctx, f.now, store.NewTurn{ID: "tu_1", NewSession: "se_1", Agent: "ag_x",
		From: domain.AgentPrincipal("ag_y"), Session: domain.NewSession{}, Input: "input"},
		func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		}); err != nil {
		t.Fatal(err)
	}
	f.tick()
	tu, err := f.st.Turn(ctx, "tu_1")
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := tu.State.(domain.Done); !ok || st.Outcome != domain.Failed || !strings.Contains(st.Error, string(domain.WaitCapacity)) {
		t.Errorf("tu_1 %+v, want failed for capacity at once", tu.State)
	}
}

// review #102 r3 (block): passes that cannot read the snapshot count no end
// again. A start_failed and a crashed are stored; five unread passes at the
// same time leave the count at 2 and the wait at StartWait(2), and the next
// start comes when that wait is over.
func TestUnreadPassesCountNoEndAgain(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.cl.failStart = func(domain.PodRunID) error {
		if f.pods.minted == 1 {
			return errors.New("no room")
		}
		return nil
	}
	f.loop.Tick(ctx) // pr_s1: start_failed
	f.tick()         // pr_s2: its runner never comes
	f.tick()
	f.now = f.now.Add(DefaultLostAfter)
	f.tick() // pr_s2: crashed
	before, stopped := f.unstarted("ag_lead"), f.stopped()
	if before.N != 2 {
		t.Fatalf("unstarted %+v, want N 2", before)
	}
	f.loop.st = failing{f.st}
	for range 5 {
		f.loop.Tick(ctx)
	}
	f.loop.st = f.st
	if got := f.unstarted("ag_lead"); got != before || !slices.Equal(f.stopped(), stopped) {
		t.Fatalf("after five unread passes: unstarted %+v (was %+v), stopped %q (was %q)", got, before, f.stopped(), stopped)
	}
	f.tick()
	if f.pods.minted != 2 {
		t.Fatalf("%d runs minted inside the wait, want 2", f.pods.minted)
	}
	f.now = f.now.Add(domain.StartWait(2))
	f.tick()
	if f.pods.minted != 3 {
		t.Errorf("%d runs minted after the wait of %v, want 3", f.pods.minted, domain.StartWait(2))
	}
}

// review #102 r3 (should-fix): a pod started in a pass, whose runner
// connects while the cluster is read and whose container then exits, was
// connected: its end is no failed start, and the next start does not wait.
func TestConnectedThenExitedInOnePassIsNoFailedStart(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.cl.failStart = func(domain.PodRunID) error {
		if f.pods.minted == 1 {
			return errors.New("no room")
		}
		return nil
	}
	f.loop.Tick(ctx) // pr_s1: start_failed, N 1
	f.cl.inSync = func() {
		run := f.cl.lastRun(f)
		if f.cl.pods[run] != "running" {
			return
		}
		if err := f.st.RunConnected(ctx, run, f.now); err != nil { // the gateway: recorded, then listed
			t.Fatal(err)
		}
		f.rn.conn[run] = "ag_lead"
		f.cl.pods[run] = "exited"
	}
	f.tick() // pr_s2: started, connected and exited in this pass
	f.cl.inSync = nil
	if got, u := f.stopped(), f.unstarted("ag_lead"); !slices.Equal(got, []string{ReasonStartFailed, "pod_exited"}) || u.N != 0 {
		t.Fatalf("stopped %q, unstarted %+v; want start_failed, pod_exited and no failed start left", got, u)
	}
	f.tick() // no time passes
	if f.pods.minted != 3 {
		t.Errorf("%d runs minted, want 3: the next start waited", f.pods.minted)
	}
}

// review #102 r1, r2: the connection of a run that has ended proves
// nothing, whoever still lists it: the store refuses to record it.
func TestAnEndedRunsConnectionIsRefused(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.cl.failStart = func(domain.PodRunID) error { return errors.New("no image") }
	f.loop.Tick(ctx)
	f.loop.Tick(ctx)
	before := f.unstarted("ag_lead")
	if err := f.st.RunConnected(ctx, f.cl.lastRun(f), f.now); !errors.Is(err, store.ErrRunEnded) {
		t.Fatalf("RunConnected of an ended run: %v, want ErrRunEnded", err)
	}
	if got := f.unstarted("ag_lead"); got != before || got.N != 2 {
		t.Errorf("unstarted %+v, was %+v, want N 2", got, before)
	}
}

// The loop keeps nothing that counts failed starts: its fields are these,
// and none is keyed by an agent (stage 3 module-map rule 10).
func TestTheLoopKeepsNoStartHistory(t *testing.T) {
	want := []string{"st", "rn", "pods", "cfg", "wake", "lastSeen", "lastSync", "lastCap", "lastCapAt"}
	typ := reflect.TypeOf(Loop{})
	var got []string
	for i := range typ.NumField() {
		got = append(got, typ.Field(i).Name)
		if ft := typ.Field(i).Type; ft.Kind() == reflect.Map && ft.Key() == reflect.TypeOf(domain.AgentID("")) {
			t.Errorf("Loop.%s is keyed by an agent", typ.Field(i).Name)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("Loop has fields %v, want %v: what an agent's runs did belongs to the store", got, want)
	}
}

// A run the pod steps end is not also overdue in the same pass: a pod that
// is gone after its runner was lost for LostAfter ends once, as pod_gone,
// and the pass reports no error (the lost check would end it again).
func TestARunEndedByThePodStepsIsNotAlsoOverdue(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_lead", domain.AlwaysOn))
	f.tick() // pr_s1 and its pod; its runner never comes
	f.now = f.now.Add(time.Second)
	f.tick() // pr_s1 first seen live
	run := f.live()["ag_lead"]
	f.now = f.now.Add(DefaultLostAfter + time.Second)
	delete(f.cl.pods, run)
	f.tick() // lost, and its pod gone: Sync ends it first
	if !slices.Equal(f.pods.ended, []string{string(run) + " pod_gone"}) {
		t.Errorf("ended %q, want %s once, as pod_gone", f.pods.ended, run)
	}
}

// review #115 r1: a delete that fails does not hold back what Sync judged.
// A pod of no run stays (its delete fails every time); the pod of another
// agent is deleted from outside: its run ends as pod_gone in that pass, and
// the next pass starts it again, while the error is still reported.
func TestAFailedDeleteStillEndsWhatIsGone(t *testing.T) {
	f := newPodFixture(t, podLimits, agent("ag_a", domain.AlwaysOn), agent("ag_b", domain.AlwaysOn))
	f.tick()
	f.connect("ag_a", "ag_b")
	f.settled("ag_a", "ag_b")
	f.cl.pods["pr_orphan"] = "running" // of no run
	f.cl.failDel = func() error { return errors.New("forbidden") }
	run := f.live()["ag_a"]
	delete(f.cl.pods, run)
	f.now = f.now.Add(DefaultSyncEvery)
	if err := f.loop.Tick(ctx); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("the failed delete: %v", err)
	}
	if got := f.stopped(); !slices.Equal(got, []string{"pod_gone"}) || f.live()["ag_a"] == run {
		t.Fatalf("stopped %q, live %v: want the gone pod's run ended once, pod_gone", got, f.live())
	}
	f.loop.Tick(ctx) // the delete fails again; ag_a starts again
	if f.cl.pods[f.live()["ag_a"]] != "running" || f.cl.pods["pr_orphan"] != "running" {
		t.Errorf("live %v, cluster %v: want ag_a running again and the orphan still there", f.live(), f.cl.pods)
	}
}

func TestLoopRefreshesCapacityAtSyncEveryAndGatesStarts(t *testing.T) {
	lim := podLimits
	lim.MaxRunningPods = 6
	lim.MaxAlwaysOnPods = 2
	f := newPodFixture(t, lim, agent("ag_a", domain.OnDemand), agent("ag_b", domain.OnDemand), agent("ag_al", domain.AlwaysOn))
	f.cl.cap = domain.ClusterCapacity{
		Known:            true,
		Allocatable:      domain.Resources{CPUMilli: 700, MemoryBytes: 768},
		PodCost:          domain.Resources{CPUMilli: 350, MemoryBytes: 384},
		AlwaysOnHeadroom: domain.Resources{CPUMilli: 350, MemoryBytes: 384},
	}
	f.turn("tu_a", "ag_a")
	f.turn("tu_b", "ag_b")
	f.tick()
	if f.cl.capCalls != 1 {
		t.Fatalf("first tick capCalls = %d, want 1", f.cl.capCalls)
	}
	live := f.live()
	if _, ok := live["ag_al"]; !ok {
		t.Fatalf("expected ag_al started, live=%v", live)
	}
	if _, ok := live["ag_a"]; !ok {
		t.Fatalf("expected ag_a started, live=%v", live)
	}
	if _, ok := live["ag_b"]; ok {
		t.Fatalf("ag_b should wait for capacity under 700m, live=%v", live)
	}

	f.now = f.now.Add(DefaultSyncEvery / 2)
	f.tick()
	if f.cl.capCalls != 1 {
		t.Fatalf("throttled tick capCalls = %d, want 1", f.cl.capCalls)
	}

	f.now = f.now.Add(DefaultSyncEvery)
	f.cl.failCap = func() error { return errors.New("apiserver busy") }
	if err := f.loop.Tick(ctx); err == nil || !strings.Contains(err.Error(), "apiserver busy") {
		t.Fatalf("expected capacity error, got %v", err)
	}
	if len(f.live()) != 2 {
		t.Fatalf("cached capacity should hold 2 pods across transient error, got %v", f.live())
	}

	f.now = f.now.Add(DefaultSyncEvery)
	f.cl.failCap = nil
	f.cl.cap.Allocatable = domain.Resources{CPUMilli: 1050, MemoryBytes: 1152}
	f.tick()
	if _, ok := f.live()["ag_b"]; !ok {
		t.Fatalf("ag_b should start once node capacity expands, live=%v", f.live())
	}
}
