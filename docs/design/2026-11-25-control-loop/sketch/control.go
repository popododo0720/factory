// Package control is the server's loop: it decides which queued turn runs
// next, keeps every connected runner told what it should be doing, and ends
// a pod run that can no longer end its turn.
//
// SKETCH (L, 2nd version): signatures only, not compiled. New package
// internal/control. Imports: internal/domain, internal/store (types),
// internal/runnerwire. It does not import internal/gateway or internal/api;
// cmd/factoryd wires them:
//
//	var loop *control.Loop
//	svc := api.New(st, rules, nil, nil)
//	st.AfterCommit(func() { svc.Wake(); loop.Wake() })      // every commit of this process wakes it
//	gw := gateway.New(st, podAuth(svc), func() { loop.Wake() }) // connect and disconnect wake it
//
// (Changed 2026-11-26 with the B design, ../2026-11-26-send-stream: the store
// tells when something was committed, so internal/api takes no wake and no
// caller can forget one.)
//
//	loop = control.New(st, gw, svc, control.Config{Limits: limits})
//	go loop.Run(ctx)
package control

import (
	"context"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
)

type Store interface {
	Schedule(ctx context.Context, now time.Time, decide func(domain.Snapshot) domain.Plan) (domain.Plan, error)
	RunningTurns(ctx context.Context) (map[domain.PodRunID]store.RunningTurn, error)
}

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
	// all of this with a pass in four steps.
	Tell(run domain.PodRunID, want runnerwire.ToRunner)
}

// Pods ends a pod run. api.Service implements it (the same EndPodRun that
// `factoryd pod-run` uses before it starts a new run).
type Pods interface {
	EndPodRun(ctx context.Context, run domain.PodRunID, reason string) error
}

type Config struct {
	Limits domain.Limits
	// LostAfter: a live pod run whose runner has not been connected for this
	// long, counted while this server is up, is ended ("crashed"). Default 10
	// minutes: longer than any runner needs to reconnect after a server restart.
	LostAfter time.Duration
	// AbortGrace: a Running turn whose abort was asked for this long ago and
	// that still has not ended takes its pod run with it. Default 2 minutes;
	// must be longer than the runner's own grace before it kills the adapter.
	// It is looked at when a pass runs (on a wake-up and every Every), so
	// the run is ended by the first pass after the grace whose deadline step
	// succeeds, not at the grace itself. The schedule step of that pass may
	// have failed. This is what makes abort end, whatever the pod does; it
	// does not decide how the turn ends before that.
	AbortGrace time.Duration
	Now        func() time.Time // nil = time.Now
}

type Loop struct{}

func New(st Store, rn Runners, pods Pods, cfg Config) *Loop { panic("not implemented") }

// Wake asks for a pass soon. It never blocks; wake-ups that arrive during a
// pass become one more pass.
func (l *Loop) Wake() {}

// Run makes one pass per wake-up and one every few seconds, until ctx ends.
// The timed pass is not only a safety net: `factoryd pod-run` is another
// process on the same database, and nothing else tells this one about it.
// Passes never overlap: this goroutine is the only one that dispatches a turn
// and the only one that sends "turn" or "stop" to a runner.
func (l *Loop) Run(ctx context.Context) error { panic("not implemented") }

// Tick is one pass. Exported so a test drives it with a fixed clock.
//
//  1. conn := rn.Connected(); running := st.RunningTurns().
//  2. Deadlines, decided by the pure function overdue (below): end every pod
//     run that is lost or whose aborted turn is past its grace. EndPodRun
//     ends the turn in the same transaction.
//  3. plan := st.Schedule(now, decide), where decide marks each pod
//     Connected from conn, sets Limits and calls domain.Schedule.
//  4. A plan part this server cannot carry out yet is an error, not skipped:
//     StartKeepers, EndCooling, Deliver, DeleteDone, CancelApprovals must be
//     empty (nothing they come from exists). StartPods and StopPods are left
//     alone on purpose: in step 2 a pod starts when someone runs
//     `factoryd pod-run`; the compute step acts on them.
//  5. running = st.RunningTurns(); for every connected run that has a
//     Running turn: Tell it "turn", or "stop" when AbortAt is set.
//
// Step 5 runs on every pass, whatever the plan was. That is the whole
// recovery: after a server restart, a dropped connection or a lost command,
// the next pass tells the new connection the same thing again.
//
// The only state the loop keeps in memory is when it last saw each live run
// connected (for LostAfter). It starts as "now" for every live run when the
// loop starts.
func (l *Loop) Tick(ctx context.Context) error { panic("not implemented") }

// overdue lists the live runs to end now and why. Pure.
func overdue(now time.Time, lastSeen map[domain.PodRunID]time.Time, running map[domain.PodRunID]store.RunningTurn, cfg Config) map[domain.PodRunID]string {
	panic("not implemented")
}

var _ = runnerwire.ToRunner{}
