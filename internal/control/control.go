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
// "turn" or "stop" to a runner.
package control

import (
	"context"
	"errors"
	"fmt"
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
)

// The pod_stopped reasons the loop's deadlines write.
const (
	ReasonLost       = "crashed"
	ReasonAbortGrace = "abort_grace"
)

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
	// The turn ends once, and its outcome is domain.OnTurnEnd of the first
	// turn_end stored, whoever wrote it: an abort is a request. That the
	// runner read "stop" does not make it aborted: an adapter that was
	// handed the abort may still answer "completed". A turn_end the runner
	// writes itself is aborted or failed by its rules R2 to R4, and a
	// stopped turn whose adapter broke the protocol is failed (R4). What does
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

// Pods ends a pod run, its Running turn with it (api.Service.EndPodRun).
// With a turn, only while that turn is still the run's Running turn with an
// abort asked for, checked in the ending transaction.
type Pods interface {
	EndPodRun(ctx context.Context, run domain.PodRunID, turn domain.TurnID, reason string) error
}

type Config struct {
	Limits     domain.Limits
	LostAfter  time.Duration    // 0 = DefaultLostAfter
	AbortGrace time.Duration    // 0 = DefaultAbortGrace
	Now        func() time.Time // nil = time.Now
	Log        func(error)      // a failed pass, from Run; nil = dropped
}

type Loop struct {
	st   Store
	rn   Runners
	pods Pods
	cfg  Config
	wake chan struct{}
	// lastSeen: when each live pod run was last seen connected, or first
	// seen live by this loop. The only state the loop keeps; it starts empty.
	lastSeen map[domain.PodRunID]time.Time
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
	return &Loop{st: st, rn: rn, pods: pods, cfg: cfg, wake: make(chan struct{}, 1), lastSeen: map[domain.PodRunID]time.Time{}}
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
//     StartPods and StopPods are left alone on purpose: in step 2 a pod
//     starts when someone runs `factoryd pod-run`.
//  2. Deadlines (overdue): end every live run that is lost or whose aborted
//     turn is past its grace. EndPodRun ends the turn in its transaction.
//  3. Tell every connected run that has a Running turn "turn", or "stop"
//     when its abort was asked for. This runs whatever came before: after a
//     server restart, a dropped connection or a lost message, the next pass
//     tells the new connection the same thing again. That is the whole
//     recovery.
func (l *Loop) Tick(ctx context.Context) error {
	now := l.cfg.Now()
	conn := l.rn.Connected()
	live := map[domain.PodRunID]bool{}
	read := false
	_, schedErr := l.st.Schedule(ctx, now, func(s domain.Snapshot) domain.Plan {
		read = true
		for a, p := range s.Pods {
			live[p.Run] = true
			p.Connected = conn[p.Run] == a
			s.Pods[a] = p
		}
		s.Limits = l.cfg.Limits
		return domain.Schedule(s)
	})
	if schedErr != nil {
		schedErr = fmt.Errorf("control: schedule: %w", schedErr)
	}
	if !read { // the live runs are unknown: keep what was seen before
		for run := range l.lastSeen {
			live[run] = true
		}
	}
	for run := range l.lastSeen {
		if !live[run] {
			delete(l.lastSeen, run)
		}
	}
	for run := range live {
		if _, ok := conn[run]; ok || l.lastSeen[run].IsZero() {
			l.lastSeen[run] = now
		}
	}
	running, err := l.st.RunningTurns(ctx)
	if err != nil {
		return errors.Join(schedErr, fmt.Errorf("control: running turns: %w", err))
	}
	errs := []error{schedErr}
	for run, why := range overdue(now, l.lastSeen, running, l.cfg) {
		var turn domain.TurnID
		switch why {
		case ReasonLost:
			// conn was read before Schedule, and ending another run takes
			// time too: its runner may have come back since. So ask again,
			// right before ending each one. A runner that comes back after
			// this check finds its token dead (401) and stops.
			if _, ok := l.rn.Connected()[run]; ok {
				l.lastSeen[run] = now
				continue
			}
		case ReasonAbortGrace:
			turn = running[run].Turn.ID // its turn_end may commit first
		}
		if err := l.pods.EndPodRun(ctx, run, turn, why); err != nil {
			errs = append(errs, fmt.Errorf("control: end pod run %s (%s): %w", run, why, err))
			continue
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
