// Package control is the server's loop: it decides which queued turn runs
// next, keeps every connected runner told what it should be doing, and ends
// a pod run that can no longer end its turn (Shared 2026-11-25-control-loop).
//
// It does not import internal/gateway or internal/api; cmd/factoryd wires
// them:
//
//	var loop *control.Loop
//	st.AfterCommit(func() { svc.Wake(); loop.Wake() })        // every commit of this process
//	gw := gateway.New(st, podAuth(svc), func() { loop.Wake() }) // connect and disconnect
//	loop = control.New(st, gw, svc, control.Config{Limits: limits})
//	go loop.Run(ctx)
//
// It is the only code that dispatches a turn and the only code that sends
// "turn" or "stop" to a runner. With a Cluster (stage 3) it is also the only
// code that starts and stops the agents' pods: it mints and ends their pod
// runs, and the cluster follows (Shared 2026-12-01-stage3-pods). It does not
// import internal/compute either; cmd/factoryd wires that too.
package control

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
)

// The loop's timings, in one place. TEMPORARY VALUES (임시값): no real
// runner has been measured yet. Revisit them when one runs (control-loop
// rationale, "위험").
const (
	// DefaultLostAfter: a live pod run whose runner has not been connected
	// for this long, counted while this server is up, is ended ("crashed").
	// Longer than any runner needs to reconnect after a server restart.
	DefaultLostAfter = 10 * time.Minute
	// DefaultAbortGrace: a Running turn whose abort was asked for this long
	// ago and that has not ended takes its pod run with it ("abort_grace").
	// Longer than the runner's own grace before it kills the adapter. It is
	// looked at when a pass runs (on a wake-up and every Every), so the run
	// is ended by the first pass after the grace whose deadline step
	// succeeds, not at the grace itself. The schedule step of that pass may
	// have failed. This is what makes abort end, whatever the pod does; it
	// does not decide how the turn ends before that.
	DefaultAbortGrace = 2 * time.Minute
	// Every: the timed pass. Not only a safety net: `factoryd pod-run` is
	// another process on the same database, and nothing else tells this one
	// about its pod run.
	Every = 3 * time.Second
	// DefaultSyncEvery: with a Cluster, the cluster is read at most this
	// often when a pass neither started nor stopped a pod. A pass runs on
	// every commit of the server (each stored record wakes it), and a
	// listing per record would be a flood. It is also the longest a deleted
	// pod goes unnoticed.
	DefaultSyncEvery = 3 * time.Second
	// The back-off of an agent whose runs keep ending without a runner
	// (retry): the next start waits 0, then retryFirst, doubling, up to
	// retryMost. So an image that cannot start writes a pair of records
	// every retryMost, not every pass.
	retryFirst = 10 * time.Second
	retryMost  = 5 * time.Minute
)

// The pod_stopped reasons the loop's deadlines write.
const (
	ReasonLost       = "crashed"
	ReasonAbortGrace = "abort_grace"
)

// ReasonStartFailed: a run was minted and its pod could not be made. The
// loop's other stage 3 reasons are the plan's domain.StopReason ("idle",
// "evicted", "agent_done") and what Cluster.Sync says ("pod_gone",
// "pod_exited").
const ReasonStartFailed = "start_failed"

// Cluster is the compute side as the loop sees it (internal/compute.Kube).
// The loop does not import internal/compute; cmd/factoryd wires it.
// Config.Cluster == nil: there is no cluster. Then the pass is exactly
// what it was before stage 3: StartPods and StopPods are left alone and a
// pod starts when someone runs `factoryd pod-run`.
type Cluster interface {
	// Image: the image of a registered harness, for the pod_started record.
	Image(h domain.HarnessName) (string, bool)
	// Start makes the pod of a run that was just minted.
	Start(ctx context.Context, a domain.Agent, run domain.PodRunID, token string) error
	// Sync deletes what belongs to no run of keep and returns the runs of
	// keep that have no usable pod, each with the reason for its pod_stopped
	// record. An error means the cluster could not be read: nothing is known.
	Sync(ctx context.Context, keep map[domain.PodRunID]domain.AgentID) (gone map[domain.PodRunID]string, err error)
}

// Store is the store as the loop sees it.
type Store interface {
	Schedule(ctx context.Context, now time.Time, decide func(domain.Snapshot) domain.Plan) (domain.Plan, error)
	RunningTurns(ctx context.Context) (map[domain.PodRunID]store.RunningTurn, error)
}

var _ Store = (*store.Store)(nil)

// Runners is the gateway as the loop sees it.
type Runners interface {
	// Connected lists the pod runs whose runner is connected now.
	Connected() map[domain.PodRunID]domain.AgentID
	// Tell makes want the state the runner of that run was last told. It
	// never blocks and sends nothing when that connection was already told
	// the same. A new connection has been told nothing.
	//
	// Tell is keyed by the run, not by a connection (decided 2026-11-28, PR
	// #38 r2). What a pass tells is what it read, and the store can have
	// moved on by the time the runner reads it: the turn's abort committed,
	// or the turn ended. It can also land on a connection that replaced the
	// one the pass saw. Both are the same case as a message already on the
	// wire, which nothing can exclude, and the runner's rules carry it: a
	// "turn" for a turn this pod run already received is ignored (R1); for a
	// turn started after its abort, the next pass, which the abort's commit
	// has already woken, tells "stop" if the turn is still Running (R2).
	// How that turn then ends is not Tell's to say. An abort is a request:
	// the outcome is domain.OnTurnEnd of the first turn_end stored, and what
	// the runner writes when it ends a turn itself is decided in
	// internal/runner (agent.end and its callers). What does
	// hold: one loop, one slot, and rows that only move forward, so a run is
	// never told "turn T" after it was told "stop T". model/stale.py checks
	// all of this with a pass in four steps; internal/runner
	// TestStaleTellConverges runs each order.
	//
	// What the loop read may be stale by the time it tells: another process
	// (`factoryd pod-run`) can end the run in between. So Tell must never
	// write to the connection of a run that has ended: the gateway checks
	// the run's token right before each socket write (not when it queues
	// the state) and closes the connection instead.
	//
	// That check narrows the window; it does not close it. A message that
	// passed it can still cross the end of the run, and the adapter may
	// start that turn. Its records are refused and the runner stops at the
	// 401 of its next dial, but what the adapter already did is not undone:
	// the same as for a turn sent just before its run ended.
	Tell(run domain.PodRunID, want runnerwire.ToRunner)
}

// Pods mints and ends pod runs (api.Service.NewPodRun, EndPodRun).
// NewPodRun stores the run with its pod_started record and returns its
// token, once. EndPodRun ends a run, its Running turn with it; with a turn,
// only while that turn is still the run's Running turn with an abort asked
// for, checked in the ending transaction.
type Pods interface {
	NewPodRun(ctx context.Context, agent domain.AgentID, image string) (domain.PodRunID, string, error)
	EndPodRun(ctx context.Context, run domain.PodRunID, turn domain.TurnID, reason string) error
}

type Config struct {
	Limits     domain.Limits
	LostAfter  time.Duration    // 0 = DefaultLostAfter
	AbortGrace time.Duration    // 0 = DefaultAbortGrace
	Now        func() time.Time // nil = time.Now
	Log        func(error)      // a failed pass, from Run; nil = dropped
	Cluster    Cluster          // nil = no cluster: pods start by `factoryd pod-run`
	SyncEvery  time.Duration    // 0 = DefaultSyncEvery
}

type Loop struct {
	st   Store
	rn   Runners
	pods Pods
	cfg  Config
	wake chan struct{}
	// What the loop keeps, in memory only (a restarted server starts from
	// nothing), all of it keyed by the live pod runs as last read:
	//
	// lastSeen: when each live run was last seen connected, or first seen
	// live by this loop. agentOf: its agent. connected: its runner was seen
	// connected at least once.
	lastSeen  map[domain.PodRunID]time.Time
	agentOf   map[domain.PodRunID]domain.AgentID
	connected map[domain.PodRunID]bool
	// With a Cluster: when the cluster was last read, and the agents whose
	// runs keep ending without a runner (retry).
	lastSync time.Time
	retry    map[domain.AgentID]retry
}

// retry is what the loop remembers about an agent whose runs keep ending
// without a runner: how many in a row, and when the next start may be
// minted.
//
//	a run of the agent ended as start_failed, pod_gone, pod_exited or
//	crashed, and its runner was never seen connected  -> n++, at = now + backoff(n)
//	a run of the agent is seen connected               -> forgotten
//
// So a healthy pod that someone deletes comes back at once, and an image
// that cannot start writes a pair of records every retryMost, not every
// pass.
type retry struct {
	n  int
	at time.Time
}

// backoff: the wait before the next start after n such ends in a row: 0,
// retryFirst, twice that, ... up to retryMost.
func backoff(n int) time.Duration {
	if n <= 1 {
		return 0
	}
	if n-2 >= 16 {
		return retryMost
	}
	return min(retryFirst<<(n-2), retryMost)
}

func New(st Store, rn Runners, pods Pods, cfg Config) *Loop {
	if cfg.LostAfter == 0 {
		cfg.LostAfter = DefaultLostAfter
	}
	if cfg.AbortGrace == 0 {
		cfg.AbortGrace = DefaultAbortGrace
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SyncEvery == 0 {
		cfg.SyncEvery = DefaultSyncEvery
	}
	return &Loop{st: st, rn: rn, pods: pods, cfg: cfg, wake: make(chan struct{}, 1), lastSeen: map[domain.PodRunID]time.Time{},
		agentOf: map[domain.PodRunID]domain.AgentID{}, connected: map[domain.PodRunID]bool{}, retry: map[domain.AgentID]retry{}}
}

// Wake asks for a pass soon. It never blocks; wake-ups that arrive during a
// pass become one more pass.
func (l *Loop) Wake() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Run makes one pass per wake-up and one every Every, until ctx ends. Passes
// never overlap. A failed pass is logged and the next one tries again.
func (l *Loop) Run(ctx context.Context) error {
	t := time.NewTicker(Every)
	defer t.Stop()
	for {
		if err := l.Tick(ctx); err != nil && ctx.Err() == nil && l.cfg.Log != nil {
			l.cfg.Log(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.wake:
		case <-t.C:
		}
	}
}

// Tick is one pass. Exported so a test drives it with a fixed clock.
//
//  1. Schedule: one step in one write transaction. decide marks each pod
//     Connected from the gateway, sets the limits and calls domain.Schedule.
//     A plan part this server cannot carry out yet is the store's error.
//     It also keeps each agent of the snapshot and each agent's live run.
//
//     With a Cluster, steps 2 to 5 (pods), only when Schedule read the
//     snapshot and succeeded in THIS pass (a failed Schedule leaves the
//     cluster alone). Without one, StartPods and StopPods are left alone: a
//     pod starts when someone runs `factoryd pod-run`.
//
//  2. Stop: each agent of plan.StopPods has its run ended with the plan's
//     reason. Only the database: the pod goes in step 4.
//
//  3. Start: each agent of plan.StartPods whose retry allows it and whose
//     harness has an image gets a run (NewPodRun) and then its pod
//     (Cluster.Start). If Start fails, the run ends as start_failed. The
//     token exists only here, between the two calls: never stored, never
//     logged.
//
//  4. Sync, when step 2 or 3 did something or SyncEvery has passed: keep is
//     the snapshot's live runs, minus the ones ended in 2 and 3, plus the
//     ones minted in 3. A listing that fails ends nothing: what could not
//     be read is not gone.
//
//  5. Each run of keep that Sync says is gone is ended with Sync's reason.
//     Its commit wakes the loop, and the next pass's Schedule starts the pod
//     again if the agent still needs one. This is the whole of "delete the
//     pod and it comes back", and of recovery after a crash between
//     NewPodRun and Start: such a run has no pod, so it is gone.
//
//  6. Deadlines (overdue): end every live run that is lost or whose aborted
//     turn is past its grace. EndPodRun ends the turn in its transaction.
//     A pod that never connects is ended here as "crashed" after LostAfter
//     (an image that cannot be pulled, a node with no room).
//
//  7. Tell every connected run that has a Running turn "turn", or "stop"
//     when its abort was asked for. This runs whatever came before: after a
//     server restart, a dropped connection or a lost message, the next pass
//     tells the new connection the same thing again. That is the whole
//     recovery.
//
// Why one loop and this order (Shared 2026-12-01-stage3-pods, proof/): it
// was walked through every crash point of steps 3 to 5, a run ended by
// anything else, and pods deleted or exiting from outside. After quiet
// passes each agent that wants a pod has one live run with one pod, nothing
// of another run is left, and a settled world is not touched again.
func (l *Loop) Tick(ctx context.Context) error {
	now := l.cfg.Now()
	conn := l.rn.Connected()
	live := map[domain.PodRunID]bool{}
	agents := map[domain.AgentID]domain.Agent{}
	runOf := map[domain.AgentID]domain.PodRunID{}
	read := false
	plan, schedErr := l.st.Schedule(ctx, now, func(s domain.Snapshot) domain.Plan {
		read = true
		for _, a := range s.Agents {
			agents[a.ID] = a
		}
		for a, p := range s.Pods {
			live[p.Run] = true
			runOf[a] = p.Run
			p.Connected = conn[p.Run] == a
			s.Pods[a] = p
		}
		s.Limits = l.cfg.Limits
		s.Held = map[domain.AgentID]bool{}
		for a, r := range l.retry {
			// The schedule makes no room for it (review #102 r1). Only when
			// the loop starts the pods: without a cluster nothing starts one
			// and a turn that cannot have room fails as it did (r2).
			if l.cfg.Cluster != nil && now.Before(r.at) {
				s.Held[a] = true
			}
		}
		return domain.Schedule(s)
	})
	if schedErr != nil {
		schedErr = fmt.Errorf("control: schedule: %w", schedErr)
	}
	errs := []error{schedErr}
	if read {
		for a, run := range runOf {
			l.agentOf[run] = a
		}
		for run, a := range conn {
			l.seenConnected(run, a, runOf)
		}
	}
	if l.cfg.Cluster != nil && read && schedErr == nil {
		ended, minted, err := l.podSteps(ctx, now, plan, agents, runOf)
		errs = append(errs, err)
		for run := range minted {
			live[run] = true // LostAfter counts from its mint
		}
		for run := range ended {
			delete(live, run) // not overdue in this pass too
		}
	}
	if !read { // the live runs are unknown: keep what was seen before
		for run := range l.lastSeen {
			live[run] = true
		}
	}
	for run := range l.lastSeen {
		if !live[run] {
			delete(l.lastSeen, run)
			delete(l.agentOf, run)
			delete(l.connected, run)
		}
	}
	for run := range l.connected {
		if !live[run] {
			delete(l.connected, run)
		}
	}
	for run := range live {
		if _, ok := conn[run]; ok || l.lastSeen[run].IsZero() {
			l.lastSeen[run] = now
		}
	}
	running, err := l.st.RunningTurns(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("control: running turns: %w", err))...)
	}
	for run, why := range overdue(now, l.lastSeen, running, l.cfg) {
		var turn domain.TurnID
		switch why {
		case ReasonLost:
			// conn was read before Schedule, and ending another run takes
			// time too: its runner may have come back since. So ask again,
			// right before ending each one. A runner that comes back after
			// this check finds its token dead (401) and stops.
			if a, ok := l.rn.Connected()[run]; ok {
				l.lastSeen[run] = now
				l.seenConnected(run, a, runOf) // empty when the snapshot was not read (review #102 r2)
				continue
			}
		case ReasonAbortGrace:
			turn = running[run].Turn.ID // its turn_end may commit first
		}
		if err := l.pods.EndPodRun(ctx, run, turn, why); err != nil {
			errs = append(errs, fmt.Errorf("control: end pod run %s (%s): %w", run, why, err))
			continue
		}
		if why == ReasonLost {
			l.failed(run)
		}
		delete(running, run)
	}
	for run, rt := range running {
		if _, ok := conn[run]; ok {
			l.rn.Tell(run, tell(rt))
		}
	}
	return errors.Join(errs...)
}

// podSteps is steps 2 to 5 of Tick: the runs it ended and minted.
func (l *Loop) podSteps(ctx context.Context, now time.Time, plan domain.Plan, agents map[domain.AgentID]domain.Agent, runOf map[domain.AgentID]domain.PodRunID) (ended map[domain.PodRunID]bool, minted map[domain.PodRunID]domain.AgentID, err error) {
	cl := l.cfg.Cluster
	ended, minted = map[domain.PodRunID]bool{}, map[domain.PodRunID]domain.AgentID{}
	var errs []error
	end := func(run domain.PodRunID, why string) bool {
		if err := l.pods.EndPodRun(ctx, run, "", why); err != nil {
			errs = append(errs, fmt.Errorf("control: end pod run %s (%s): %w", run, why, err))
			return false
		}
		ended[run] = true
		return true
	}
	// 2. Stop.
	stopFailed := false
	for _, a := range slices.Sorted(maps.Keys(plan.StopPods)) {
		if run, ok := runOf[a]; ok && !end(run, string(plan.StopPods[a])) {
			stopFailed = true
		}
	}
	// 3. Start. The plan counted the room of every stop: when one failed,
	// no start this pass; the next pass plans with what is there (review
	// #102 r1: two pods ran with a limit of one).
	for _, a := range plan.StartPods {
		if stopFailed {
			break
		}
		ag, ok := agents[a]
		if !ok {
			continue
		}
		image, ok := cl.Image(ag.Harness)
		if !ok { // the server's config is checked for this when it starts
			errs = append(errs, fmt.Errorf("control: no image for harness %q of agent %s", ag.Harness, a))
			continue
		}
		run, token, err := l.pods.NewPodRun(ctx, a, image)
		if err != nil {
			errs = append(errs, fmt.Errorf("control: new pod run of %s: %w", a, err))
			continue
		}
		minted[run] = a
		l.agentOf[run] = a
		// LostAfter counts from its own mint, and what is kept of the run
		// goes with it, also when it ends in this pass (review #102 r1).
		l.lastSeen[run] = l.cfg.Now()
		if err := cl.Start(ctx, ag, run, token); err != nil {
			errs = append(errs, fmt.Errorf("control: start the pod of run %s: %w", run, err))
			if end(run, ReasonStartFailed) { // else it is kept, has no pod, and step 5 ends it
				l.failed(run)
			}
		}
	}
	// 4. Sync.
	if len(ended) == 0 && len(minted) == 0 && now.Sub(l.lastSync) < l.cfg.SyncEvery {
		return ended, minted, errors.Join(errs...)
	}
	keep := map[domain.PodRunID]domain.AgentID{}
	for a, run := range runOf {
		keep[run] = a
	}
	for run, a := range minted {
		keep[run] = a
	}
	for run := range ended {
		delete(keep, run)
	}
	l.lastSync = now
	gone, err := cl.Sync(ctx, keep)
	if err != nil {
		return ended, minted, errors.Join(append(errs, fmt.Errorf("control: read the cluster: %w", err))...)
	}
	// 5. End what is gone.
	for _, run := range slices.Sorted(maps.Keys(gone)) {
		if _, kept := keep[run]; kept && end(run, gone[run]) {
			l.failed(run)
		}
	}
	return ended, minted, errors.Join(errs...)
}

// seenConnected: the runner of run is connected as agent a. It counts (its
// run was connected, its agent's retry is forgotten) only when run is a's
// live run in this pass's snapshot, runOf: the gateway may still list a run
// that has ended (review #102 r1), and what the loop kept from before (its
// lastSeen, when the snapshot could not be read) is no proof that a run
// lives (r2). It takes the snapshot's map, not a run, so that nothing else
// can stand in for it.
func (l *Loop) seenConnected(run domain.PodRunID, a domain.AgentID, runOf map[domain.AgentID]domain.PodRunID) {
	if runOf[a] != run {
		return
	}
	l.connected[run] = true
	delete(l.retry, a)
}

// failed: run has just ended without a pod to work in. If its runner was
// never seen connected, its agent's next start waits (retry), counted from
// now, when the end has committed: not from the pass's start, which a slow
// Start or end may have left far behind (review #102 r2).
func (l *Loop) failed(run domain.PodRunID) {
	a, ok := l.agentOf[run]
	if !ok || l.connected[run] {
		return
	}
	r := l.retry[a]
	r.n++
	r.at = l.cfg.Now().Add(backoff(r.n))
	l.retry[a] = r
}

// tell is what the runner of a run with this Running turn should be told.
func tell(rt store.RunningTurn) runnerwire.ToRunner {
	if rt.AbortAt != nil {
		return runnerwire.ToRunner{Type: runnerwire.TypeStop, TurnID: string(rt.Turn.ID)}
	}
	return runnerwire.ToRunner{Type: runnerwire.TypeTurn, TurnID: string(rt.Turn.ID), SessionID: string(rt.Turn.Session),
		Input: rt.Turn.Input, Model: rt.Model, Instructions: rt.Instructions}
}

// overdue lists the live runs to end now and why. Pure. A lost run is ended
// as lost even when its turn's abort is also past its grace.
func overdue(now time.Time, lastSeen map[domain.PodRunID]time.Time, running map[domain.PodRunID]store.RunningTurn, cfg Config) map[domain.PodRunID]string {
	out := map[domain.PodRunID]string{}
	for run, seen := range lastSeen {
		if now.Sub(seen) >= cfg.LostAfter {
			out[run] = ReasonLost
		}
	}
	for run, rt := range running {
		if _, lost := out[run]; !lost && rt.AbortAt != nil && now.Sub(*rt.AbortAt) >= cfg.AbortGrace {
			out[run] = ReasonAbortGrace
		}
	}
	return out
}
