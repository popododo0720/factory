package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

// The control loop's steps (Shared 2026-11-25-control-loop, L1): Schedule
// and RunningTurns here; AppendAdapterEvents, AbortTurn and EndPodRun end
// turns as their records come.

// The reads Schedule makes under the write lock. Each finds its rows through
// an index, a partial one for the open sets (TestLockedReadsUseAnIndex):
// done turns, deleted agents and ended runs only grow.
const (
	qLiveAgents = `SELECT ` + agentColumns + ` FROM agents WHERE deleted_at IS NULL`
	qOpenTurns  = `SELECT ` + turnColumns + ` FROM turns WHERE state <> 'done'`
	qLiveRuns   = `SELECT id, agent, started_at FROM pod_runs WHERE ended_at IS NULL`
	qLastEnd    = `SELECT MAX(ended_at) FROM turns WHERE agent = ? AND state = 'done'`
)

// Schedule runs one scheduling step in ONE write transaction: it reads the
// snapshot, calls decide, and applies the turn part of the plan decide
// returns, through setTurnState:
//
//	Dispatch  Queued -> Running{now}
//	Requeue   Queued -> Queued{reason} (the same reason: nothing written)
//	FailTurns Queued -> Done{Failed, Error: reason, EndedAt: now}
//
// The snapshot holds the live agents, the open turns, and a PodInfo for each
// live pod run: LastBusy is zero while the agent runs a turn, else the later
// of the run's start and the end of the agent's last turn. Connected is
// false and Limits zero: decide fills them in. Approvals, Logins and
// Keepers stay empty until they exist.
//
// A plan that names a turn that is not Queued, names a turn twice, or
// dispatches a turn whose agent has no live pod run is an error, and so is
// any part that does not exist yet (StartKeepers, EndCooling, Deliver,
// DeleteDone, CancelApprovals): nothing is written. StartPods and StopPods
// are left to the caller, with the plan returned.
//
// decide runs inside the transaction, so the plan is never older than the
// state it is applied to. Like prepare in CreateTurn, it must not call the
// store.
func (s *Store) Schedule(ctx context.Context, now time.Time, decide func(domain.Snapshot) domain.Plan) (domain.Plan, error) {
	if !storable(now) {
		return domain.Plan{}, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Plan{}, err
	}
	defer tx.Rollback()
	snap, err := snapshot(ctx, tx, now)
	if err != nil {
		return domain.Plan{}, err
	}
	// The plan is checked against the state as read, kept before decide
	// runs: decide may change what it is given.
	open := map[domain.TurnID]domain.Turn{}
	for _, t := range snap.Turns {
		open[t.ID] = t
	}
	liveRun := map[domain.AgentID]bool{}
	for a := range snap.Pods {
		liveRun[a] = true
	}
	liveLogins := map[domain.LoginID]domain.Login{}
	for _, l := range snap.Logins {
		liveLogins[l.ID] = l
	}
	p := decide(snap)
	if err := unsupported(p); err != nil {
		return domain.Plan{}, err
	}
	wrote := false
	named := map[domain.TurnID]bool{}
	queued := func(id domain.TurnID) (domain.Turn, error) {
		t, ok := open[id]
		if _, q := t.State.(domain.Queued); !ok || !q || named[id] {
			return domain.Turn{}, fmt.Errorf("store: the plan names turn %s, which is not queued or named twice", id)
		}
		named[id] = true
		return t, nil
	}
	for _, id := range p.Dispatch {
		t, err := queued(id)
		if err != nil {
			return domain.Plan{}, err
		}
		if !liveRun[t.Agent] {
			return domain.Plan{}, fmt.Errorf("store: the plan dispatches turn %s, but agent %s has no live pod run", id, t.Agent)
		}
		if err := setTurnState(ctx, tx, t, domain.Running{StartedAt: now}, now); err != nil {
			return domain.Plan{}, err
		}
		wrote = true
	}
	for _, id := range sortedKeys(p.Requeue) {
		t, err := queued(id)
		if err != nil {
			return domain.Plan{}, err
		}
		to := domain.Queued{Reason: p.Requeue[id]}
		if t.State == domain.TurnState(to) {
			continue
		}
		if err := setTurnState(ctx, tx, t, to, now); err != nil {
			return domain.Plan{}, err
		}
		wrote = true
	}
	for _, id := range sortedKeys(p.FailTurns) {
		t, err := queued(id)
		if err != nil {
			return domain.Plan{}, err
		}
		if err := setTurnState(ctx, tx, t, domain.Done{Outcome: domain.Failed, Error: p.FailTurns[id], EndedAt: now}, now); err != nil {
			return domain.Plan{}, err
		}
		wrote = true
	}
	for _, id := range p.StartKeepers {
		if _, ok := liveLogins[id]; !ok {
			return domain.Plan{}, fmt.Errorf("store: the plan starts keeper for unknown login %s", id)
		}
	}
	endedCooling := map[domain.LoginID]bool{}
	for _, id := range p.EndCooling {
		if endedCooling[id] {
			return domain.Plan{}, fmt.Errorf("store: the plan names cooling login %s twice", id)
		}
		endedCooling[id] = true
		var (
			state      string
			validUntil sql.NullInt64
			deleted    sql.NullInt64
		)
		if err := tx.QueryRowContext(ctx, `SELECT state, valid_until, deleted_at FROM logins WHERE id = ?`, string(id)).Scan(&state, &validUntil, &deleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return domain.Plan{}, fmt.Errorf("store: the plan ends cooling on unknown login %s", id)
			}
			return domain.Plan{}, err
		}
		if deleted.Valid || state != wire.LoginCooling {
			return domain.Plan{}, fmt.Errorf("store: the plan ends cooling on login %s which is not cooling", id)
		}
		var vu *time.Time
		if validUntil.Valid {
			t := time.Unix(0, validUntil.Int64).UTC()
			vu = &t
		}
		if err := applyLoginChangeTx(ctx, tx, now, id, domain.EndCoolingState(vu, now), nil, nil); err != nil {
			return domain.Plan{}, err
		}
		wrote = true
	}
	for _, agID := range slices.Sorted(maps.Keys(p.Deliver)) {
		loginID := p.Deliver[agID]
		podInfo, ok := snap.Pods[agID]
		if !ok || !liveRun[agID] {
			return domain.Plan{}, fmt.Errorf("store: the plan delivers login %s to agent %s with no live pod run", loginID, agID)
		}
		var (
			state      string
			validUntil sql.NullInt64
			credLen    int
			deleted    sql.NullInt64
		)
		if err := tx.QueryRowContext(ctx, `SELECT state, valid_until, COALESCE(length(credential), 0), deleted_at FROM logins WHERE id = ?`, string(loginID)).Scan(&state, &validUntil, &credLen, &deleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return domain.Plan{}, fmt.Errorf("store: the plan delivers unknown login %s", loginID)
			}
			return domain.Plan{}, err
		}
		if deleted.Valid || state != wire.LoginReady || !validUntil.Valid || credLen == 0 {
			return domain.Plan{}, fmt.Errorf("store: the plan delivers login %s which has no ready credential", loginID)
		}
		vu := time.Unix(0, validUntil.Int64).UTC()
		if !vu.After(now) {
			return domain.Plan{}, fmt.Errorf("store: the plan delivers expired login %s", loginID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pod_run_logins (pod_run, login, delivered_at) VALUES (?, ?, ?)
			ON CONFLICT (pod_run) DO UPDATE SET login = excluded.login, delivered_at = excluded.delivered_at`,
			string(podInfo.Run), string(loginID), nanos(now)); err != nil {
			return domain.Plan{}, err
		}
		csPayload, err := towire.JSON(wire.CredentialSentPayload{Login: string(loginID), PodRun: string(podInfo.Run), ValidUntil: vu})
		if err != nil {
			return domain.Plan{}, err
		}
		if err := insertServerRecord(ctx, tx, agID, domain.ServerCredentialSent, now, csPayload); err != nil {
			return domain.Plan{}, err
		}
		wrote = true
	}
	deletedDone := map[domain.AgentID]bool{}
	for _, id := range p.DeleteDone {
		if deletedDone[id] {
			return domain.Plan{}, fmt.Errorf("store: the plan names done agent %s twice", id)
		}
		deletedDone[id] = true
		var lifetime string
		var deleted sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT lifetime, deleted_at FROM agents WHERE id = ?`, string(id)).Scan(&lifetime, &deleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return domain.Plan{}, fmt.Errorf("store: the plan deletes unknown agent %s", id)
			}
			return domain.Plan{}, err
		}
		if deleted.Valid || lifetime != "one_task" {
			return domain.Plan{}, fmt.Errorf("store: the plan deletes agent %s, which is not a live one-task agent", id)
		}
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM turns WHERE agent = ? AND state <> 'done' LIMIT 1`, string(id)).Scan(&one); err == nil {
			return domain.Plan{}, fmt.Errorf("store: the plan deletes one-task agent %s with open turns", id)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return domain.Plan{}, err
		}
		res, err := tx.ExecContext(ctx, `UPDATE agents SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`, nanos(now), string(id))
		if err != nil {
			return domain.Plan{}, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return domain.Plan{}, fmt.Errorf("store: delete done agent %s: %d rows, %v", id, n, err)
		}
		payload, err := towire.JSON(wire.AgentDeletedPayload{By: towire.Principal(domain.SystemPrincipal()), Reason: "task_done"})
		if err != nil {
			return domain.Plan{}, err
		}
		if err := insertServerRecord(ctx, tx, id, domain.ServerAgentDeleted, now, payload); err != nil {
			return domain.Plan{}, err
		}
		wrote = true
	}
	if !wrote { // a quiet step: no commit, so no AfterCommit to wake anyone
		return p, nil
	}
	if err := s.commit(tx); err != nil {
		return domain.Plan{}, err
	}
	return p, nil
}

func sortedKeys[V any](m map[domain.TurnID]V) []domain.TurnID {
	ids := make([]domain.TurnID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// unsupported: the parts of a plan for what does not exist yet.
func unsupported(p domain.Plan) error {
	var parts []string
	for name, n := range map[string]int{"CancelApprovals": len(p.CancelApprovals)} {
		if n > 0 {
			parts = append(parts, name)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	slices.Sort(parts)
	return fmt.Errorf("store: the plan has %s, which the store does not apply yet", strings.Join(parts, ", "))
}

// snapshot reads what Schedule decides on, in tx.
func snapshot(ctx context.Context, tx *sql.Tx, now time.Time) (domain.Snapshot, error) {
	snap := domain.Snapshot{Now: now, Pods: map[domain.AgentID]domain.PodInfo{}}
	var err error
	if snap.Agents, err = scanAgents(tx.QueryContext(ctx, qLiveAgents)); err != nil {
		return domain.Snapshot{}, err
	}
	rows, err := tx.QueryContext(ctx, qOpenTurns)
	if err != nil {
		return domain.Snapshot{}, err
	}
	running := map[domain.AgentID]bool{}
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			rows.Close()
			return domain.Snapshot{}, err
		}
		if _, ok := t.State.(domain.Running); ok {
			running[t.Agent] = true
		}
		snap.Turns = append(snap.Turns, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.Snapshot{}, err
	}
	rows, err = tx.QueryContext(ctx, qLiveRuns)
	if err != nil {
		return domain.Snapshot{}, err
	}
	type run struct {
		id, agent string
		started   int64
	}
	var runs []run
	for rows.Next() {
		var r run
		if err := rows.Scan(&r.id, &r.agent, &r.started); err != nil {
			rows.Close()
			return domain.Snapshot{}, err
		}
		runs = append(runs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.Snapshot{}, err
	}
	for _, r := range runs {
		info := domain.PodInfo{Run: domain.PodRunID(r.id)}
		if !running[domain.AgentID(r.agent)] {
			var end sql.NullInt64
			if err := tx.QueryRowContext(ctx, qLastEnd, r.agent).Scan(&end); err != nil {
				return domain.Snapshot{}, err
			}
			busy := r.started
			if end.Valid {
				busy = max(busy, end.Int64)
			}
			info.LastBusy = time.Unix(0, busy).UTC()
		}
		snap.Pods[domain.AgentID(r.agent)] = info
	}
	rows, err = tx.QueryContext(ctx, `SELECT agent, n, last_end FROM unstarted`)
	if err != nil {
		return domain.Snapshot{}, err
	}
	defer rows.Close()
	snap.Unstarted = map[domain.AgentID]domain.Unstarted{}
	for rows.Next() {
		var (
			agent   string
			n, last int64
		)
		if err := rows.Scan(&agent, &n, &last); err != nil {
			return domain.Snapshot{}, err
		}
		snap.Unstarted[domain.AgentID(agent)] = domain.Unstarted{N: int(n), LastEnd: time.Unix(0, last).UTC()}
	}
	if err := rows.Err(); err != nil {
		return domain.Snapshot{}, err
	}
	lRows, err := tx.QueryContext(ctx, qLiveLogins)
	if err != nil {
		return domain.Snapshot{}, err
	}
	defer lRows.Close()
	for lRows.Next() {
		rec, err := scanLogin(lRows)
		if err != nil {
			return domain.Snapshot{}, err
		}
		snap.Logins = append(snap.Logins, rec.Login)
	}
	if err := lRows.Err(); err != nil {
		return domain.Snapshot{}, err
	}
	prRows, err := tx.QueryContext(ctx, `SELECT pr.agent, prl.login FROM pod_run_logins prl JOIN pod_runs pr ON pr.id = prl.pod_run WHERE pr.ended_at IS NULL`)
	if err != nil {
		return domain.Snapshot{}, err
	}
	defer prRows.Close()
	for prRows.Next() {
		var agID, loginID string
		if err := prRows.Scan(&agID, &loginID); err != nil {
			return domain.Snapshot{}, err
		}
		if info, ok := snap.Pods[domain.AgentID(agID)]; ok {
			lid := domain.LoginID(loginID)
			info.Login = &lid
			snap.Pods[domain.AgentID(agID)] = info
		}
	}
	if err := prRows.Err(); err != nil {
		return domain.Snapshot{}, err
	}
	return snap, nil
}

// RunningTurn is what the runner of a pod run must be told.
type RunningTurn struct {
	Turn         domain.Turn
	Model        string     // the agent's, as configured now
	Instructions string     // the agent's, as configured now
	AbortAt      *time.Time // set: an abort was asked for at that time
}

var qRunningTurns = `SELECT t.` + strings.ReplaceAll(turnColumns, ", ", ", t.") + `, r.id, a.model, a.instructions, t.abort_at
	FROM turns t JOIN pod_runs r ON r.agent = t.agent AND r.ended_at IS NULL JOIN agents a ON a.id = t.agent
	WHERE t.state = 'running'`

// RunningTurns returns the Running turn of every live pod run that has one.
func (s *Store) RunningTurns(ctx context.Context) (map[domain.PodRunID]RunningTurn, error) {
	rows, err := s.db.QueryContext(ctx, qRunningTurns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[domain.PodRunID]RunningTurn{}
	for rows.Next() {
		var (
			rt    RunningTurn
			run   string
			abort sql.NullInt64
		)
		if rt.Turn, err = scanTurn(more{rows, []any{&run, &rt.Model, &rt.Instructions, &abort}}); err != nil {
			return nil, err
		}
		if abort.Valid {
			at := time.Unix(0, abort.Int64).UTC()
			rt.AbortAt = &at
		}
		out[domain.PodRunID(run)] = rt
	}
	return out, rows.Err()
}

// more scans columns after the ones its scanner's reader asks for.
type more struct {
	r    scanner
	tail []any
}

func (m more) Scan(dest ...any) error { return m.r.Scan(append(dest, m.tail...)...) }

// endTurn ends t, the Running turn e is of, when e is a turn_end
// (AppendAdapterEvents).
func endTurn(ctx context.Context, tx *sql.Tx, t domain.Turn, e domain.Event, now time.Time) (bool, error) {
	outcome, detail, ok := domain.TurnEnd(e)
	if !ok {
		return false, nil
	}
	r, ok := t.State.(domain.Running)
	if !ok {
		return false, fmt.Errorf("store: turn %s is not running", t.ID)
	}
	at := e.At // the pod's clock: never after now, and never before the start, whatever the clocks say
	if at.After(now) {
		at = now
	}
	if at.Before(r.StartedAt) {
		at = r.StartedAt
	}
	var held *domain.LoginID
	if e.PodRun != "" {
		var lid string
		err := tx.QueryRowContext(ctx, `SELECT login FROM pod_run_logins WHERE pod_run = ?`, string(e.PodRun)).Scan(&lid)
		if err == nil {
			id := domain.LoginID(lid)
			held = &id
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	to, ch := domain.OnTurnEnd(t, outcome, detail, held, at)
	if ch != nil {
		if err := applyLoginChangeTx(ctx, tx, now, ch.Login, ch.To, &t.Agent, &t.ID); err != nil {
			return false, err
		}
	}
	return true, setTurnState(ctx, tx, t, to, now)
}

// runningTurn is the agent's Running turn, nil for none, and whether an
// abort was asked for it.
func runningTurn(ctx context.Context, tx *sql.Tx, agent domain.AgentID) (*domain.Turn, bool, error) {
	var abort sql.NullInt64
	t, err := scanTurn(more{tx.QueryRowContext(ctx, `SELECT `+turnColumns+`, abort_at FROM turns WHERE agent = ? AND state = 'running'`, string(agent)),
		[]any{&abort}})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &t, abort.Valid, nil
}

// AbortTurn takes an abort request, with its turn_abort record (payload: who
// and why, the caller's), at now:
//
//	Queued  -> Done{Aborted} now.
//	Running -> stays Running, abort_at = now. Its runner is told to stop it,
//	           and its turn_end ends it (or the end of its pod run).
//	Running with abort_at set, or Done -> nothing changes, nothing is written.
//
// It returns the turn as it is after. ErrNotFound for an unknown turn.
func (s *Store) AbortTurn(ctx context.Context, turn domain.TurnID, now time.Time, payload json.RawMessage) (domain.Turn, error) {
	if !storable(now) {
		return domain.Turn{}, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Turn{}, err
	}
	defer tx.Rollback()
	var abort sql.NullInt64
	t, err := scanTurn(more{tx.QueryRowContext(ctx, `SELECT `+turnColumns+`, abort_at FROM turns WHERE id = ?`, string(turn)), []any{&abort}})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Turn{}, ErrNotFound
	}
	if err != nil {
		return domain.Turn{}, err
	}
	switch t.State.(type) {
	case domain.Queued:
		if err := insertRecord(ctx, tx, t.Agent, t.ID, domain.ServerTurnAbort, now, payload); err != nil {
			return domain.Turn{}, err
		}
		to := domain.Done{Outcome: domain.Aborted, EndedAt: now}
		if err := setTurnState(ctx, tx, t, to, now); err != nil {
			return domain.Turn{}, err
		}
		t.State = to
	case domain.Running:
		if abort.Valid {
			return t, nil
		}
		if err := insertRecord(ctx, tx, t.Agent, t.ID, domain.ServerTurnAbort, now, payload); err != nil {
			return domain.Turn{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET abort_at = ? WHERE id = ?`, nanos(now), string(t.ID)); err != nil {
			return domain.Turn{}, err
		}
	default:
		return t, nil
	}
	if err := s.commit(tx); err != nil {
		return domain.Turn{}, err
	}
	return t, nil
}
