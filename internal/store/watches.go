package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

const watchesSchema = `
CREATE TABLE IF NOT EXISTS watches (
	id                 TEXT    PRIMARY KEY CHECK (id <> ''),
	agent              TEXT    NOT NULL REFERENCES agents (id),
	check_prompt       TEXT    NOT NULL CHECK (check_prompt <> ''),
	eval_command       TEXT    NOT NULL CHECK (eval_command <> ''),
	eval_harness       TEXT    NOT NULL CHECK (eval_harness <> ''),
	eval_model         TEXT    NOT NULL CHECK (eval_model <> ''),
	interval_ns        INTEGER NOT NULL CHECK (interval_ns > 0),
	max_repeat_errors  INTEGER NOT NULL CHECK (max_repeat_errors >= 1),
	state              TEXT    NOT NULL CHECK (state IN ('idle', 'checking', 'evaluating', 'tripped', 'paused')),
	active_turn        TEXT    REFERENCES turns (id),
	eval_agent         TEXT    REFERENCES agents (id),
	eval_turn          TEXT    REFERENCES turns (id),
	last_error_hash    TEXT    NOT NULL,
	last_error_summary TEXT    NOT NULL,
	consecutive_errors INTEGER NOT NULL CHECK (consecutive_errors >= 0),
	trip_count         INTEGER NOT NULL CHECK (trip_count >= 0),
	last_check_at      INTEGER,
	next_check_at      INTEGER NOT NULL,
	tripped_at         INTEGER,
	escalation_turn    TEXT    REFERENCES turns (id),
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL,
	CHECK (CASE state
		WHEN 'idle'       THEN active_turn IS NULL AND eval_agent IS NULL AND eval_turn IS NULL AND tripped_at IS NULL AND consecutive_errors < max_repeat_errors
		WHEN 'checking'   THEN active_turn IS NOT NULL AND eval_agent IS NULL AND eval_turn IS NULL AND tripped_at IS NULL AND consecutive_errors < max_repeat_errors
		WHEN 'evaluating' THEN active_turn IS NULL AND eval_agent IS NOT NULL AND eval_turn IS NOT NULL AND tripped_at IS NULL AND consecutive_errors < max_repeat_errors
		WHEN 'tripped'    THEN active_turn IS NULL AND eval_agent IS NULL AND eval_turn IS NULL AND tripped_at IS NOT NULL AND last_error_hash <> '' AND consecutive_errors >= max_repeat_errors
		ELSE                   active_turn IS NULL AND eval_agent IS NULL AND eval_turn IS NULL AND tripped_at IS NULL END)
) STRICT;
CREATE INDEX IF NOT EXISTS watches_agent ON watches (agent, created_at, id);
CREATE INDEX IF NOT EXISTS watches_active ON watches (state, next_check_at) WHERE state IN ('idle', 'checking', 'evaluating');
`

const (
	watchColumns    = `id, agent, check_prompt, eval_command, eval_harness, eval_model, interval_ns, max_repeat_errors, state, active_turn, eval_agent, eval_turn, last_error_hash, last_error_summary, consecutive_errors, trip_count, last_check_at, next_check_at, tripped_at, escalation_turn, created_at, updated_at`
	qActiveWatches  = `SELECT id FROM watches WHERE state IN ('idle', 'checking', 'evaluating')`
	qAgentOpenTurns = `SELECT 1 FROM turns WHERE agent = ? AND state <> 'done' LIMIT 1`
)

type WatchMint struct {
	CheckTurn    domain.TurnID
	CheckSession domain.SessionID
	EvalAgent    domain.AgentID
	EvalTurn     domain.TurnID
	EvalSession  domain.SessionID
	EscTurn      domain.TurnID
	EscSession   domain.SessionID
}

func (s *Store) CreateWatch(ctx context.Context, now time.Time, w domain.Watch,
	prepare func(target domain.Agent, tree domain.Tree) (json.RawMessage, error)) (domain.Watch, error) {
	if !storable(now) || !storable(w.NextCheckAt) {
		return domain.Watch{}, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Watch{}, err
	}
	defer tx.Rollback()
	target, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, string(w.Agent)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Watch{}, ErrNotFound
	}
	if err != nil {
		return domain.Watch{}, err
	}
	tree, err := ancestorTree(ctx, tx, target.ID)
	if err != nil {
		return domain.Watch{}, err
	}
	payload, err := prepare(target, tree)
	if err != nil {
		return domain.Watch{}, err
	}
	w.CreatedAt = now.UTC()
	w.UpdatedAt = now.UTC()
	if _, err := tx.ExecContext(ctx, `INSERT INTO watches (
		id, agent, check_prompt, eval_command, eval_harness, eval_model, interval_ns, max_repeat_errors,
		state, active_turn, eval_agent, eval_turn, last_error_hash, last_error_summary,
		consecutive_errors, trip_count, last_check_at, next_check_at, tripped_at, escalation_turn, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, '', '', 0, 0, NULL, ?, NULL, NULL, ?, ?)`,
		string(w.ID), string(w.Agent), w.CheckPrompt, w.EvalCommand, string(w.EvalHarness), w.EvalModel,
		int64(w.Interval), w.MaxRepeatErrors, string(w.State), nanos(w.NextCheckAt), nanos(w.CreatedAt), nanos(w.UpdatedAt)); err != nil {
		return domain.Watch{}, err
	}
	if err := insertServerRecord(ctx, tx, w.Agent, domain.ServerWatchCreated, now, payload); err != nil {
		return domain.Watch{}, err
	}
	if err := s.commit(tx); err != nil {
		return domain.Watch{}, err
	}
	return w, nil
}

func (s *Store) Watch(ctx context.Context, id domain.WatchID) (domain.Watch, error) {
	w, err := scanWatch(s.db.QueryRowContext(ctx, `SELECT `+watchColumns+` FROM watches WHERE id = ?`, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Watch{}, ErrNotFound
	}
	return w, err
}

func (s *Store) Watches(ctx context.Context, subtreeOf domain.AgentID) ([]domain.Watch, error) {
	var rows *sql.Rows
	var err error
	if subtreeOf == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+watchColumns+` FROM watches ORDER BY created_at, id`)
	} else {
		rows, err = s.db.QueryContext(ctx, `WITH RECURSIVE sub(id) AS (
			SELECT ? UNION SELECT a.id FROM agents a JOIN sub ON a.parent = sub.id
		) SELECT `+watchColumns+` FROM watches WHERE agent IN (SELECT id FROM sub) ORDER BY created_at, id`, string(subtreeOf))
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Watch
	for rows.Next() {
		w, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) UpdateWatch(ctx context.Context, now time.Time, id domain.WatchID,
	mutate func(w domain.Watch, target domain.Agent, tree domain.Tree) (domain.Watch, string, json.RawMessage, error)) (domain.Watch, error) {
	if !storable(now) {
		return domain.Watch{}, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Watch{}, err
	}
	defer tx.Rollback()
	w, err := scanWatch(tx.QueryRowContext(ctx, `SELECT `+watchColumns+` FROM watches WHERE id = ?`, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Watch{}, ErrNotFound
	}
	if err != nil {
		return domain.Watch{}, err
	}
	target, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, string(w.Agent)))
	if err != nil {
		return domain.Watch{}, err
	}
	tree, err := ancestorTree(ctx, tx, target.ID)
	if err != nil {
		return domain.Watch{}, err
	}
	next, evType, payload, err := mutate(w, target, tree)
	if err != nil {
		return domain.Watch{}, err
	}
	if evType == "" {
		return next, nil
	}
	if err := saveWatchRow(ctx, tx, next); err != nil {
		return domain.Watch{}, err
	}
	if err := insertServerRecord(ctx, tx, next.Agent, evType, now, payload); err != nil {
		return domain.Watch{}, err
	}
	if err := s.commit(tx); err != nil {
		return domain.Watch{}, err
	}
	return next, nil
}

func (s *Store) ActiveWatchIDs(ctx context.Context) ([]domain.WatchID, error) {
	rows, err := s.db.QueryContext(ctx, qActiveWatches)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []domain.WatchID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, domain.WatchID(id))
	}
	return ids, rows.Err()
}

func (s *Store) AdvanceWatch(ctx context.Context, now time.Time, id domain.WatchID, mint WatchMint, registered map[domain.HarnessName]bool,
	prepare func(domain.WatchStepInput) (domain.WatchStepOutput, error)) (domain.Watch, domain.WatchAction, error) {
	if !storable(now) {
		return domain.Watch{}, domain.WatchNoop, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Watch{}, domain.WatchNoop, err
	}
	defer tx.Rollback()
	w, err := scanWatch(tx.QueryRowContext(ctx, `SELECT `+watchColumns+` FROM watches WHERE id = ?`, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Watch{}, domain.WatchNoop, ErrNotFound
	}
	if err != nil {
		return domain.Watch{}, domain.WatchNoop, err
	}
	if w.State == domain.WatchPaused || w.State == domain.WatchTripped {
		return w, domain.WatchNoop, nil
	}
	in := domain.WatchStepInput{
		Now:           now.UTC(),
		Watch:         w,
		NextCheckTurn: mint.CheckTurn,
		NextEvalAgent: mint.EvalAgent,
		NextEvalTurn:  mint.EvalTurn,
	}
	target, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, string(w.Agent)))
	switch {
	case err == nil:
		in.AgentExists = true
		in.AgentDeleted = target.DeletedAt != nil
		in.Parent = target.Parent
	case !errors.Is(err, sql.ErrNoRows):
		return domain.Watch{}, domain.WatchNoop, err
	}
	if in.AgentExists && !in.AgentDeleted {
		var one int
		err := tx.QueryRowContext(ctx, qAgentOpenTurns, string(w.Agent)).Scan(&one)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return domain.Watch{}, domain.WatchNoop, err
		}
		in.AgentHasOpenTurn = err == nil
	}
	if target.Parent != nil {
		var lifetime string
		var deleted sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT lifetime, deleted_at FROM agents WHERE id = ?`, string(*target.Parent)).Scan(&lifetime, &deleted); err == nil {
			in.ParentDeleted = deleted.Valid
			in.ParentIsOneTask = lifetime == "one_task"
		} else if !errors.Is(err, sql.ErrNoRows) {
			return domain.Watch{}, domain.WatchNoop, err
		} else {
			in.ParentDeleted = true
		}
	}
	if w.ActiveTurn != nil {
		t, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id = ?`, string(*w.ActiveTurn)))
		if err == nil {
			in.ActiveTurn = &t
		} else if !errors.Is(err, sql.ErrNoRows) {
			return domain.Watch{}, domain.WatchNoop, err
		}
	}
	if w.EvalTurn != nil {
		t, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id = ?`, string(*w.EvalTurn)))
		if err == nil {
			in.EvalTurn = &t
		} else if !errors.Is(err, sql.ErrNoRows) {
			return domain.Watch{}, domain.WatchNoop, err
		}
	}

	stepFn := prepare
	if stepFn == nil {
		stepFn = func(s domain.WatchStepInput) (domain.WatchStepOutput, error) {
			return domain.StepWatch(s), nil
		}
	}
	out, err := stepFn(in)
	if err != nil {
		return domain.Watch{}, domain.WatchNoop, err
	}
	if !out.Changed || out.Action == domain.WatchNoop {
		return out.Watch, domain.WatchNoop, nil
	}

	next := out.Watch
	switch out.Action {
	case domain.WatchPause:
		payload, err := towire.JSON(wire.WatchStatePayload{
			By:    towire.Principal(domain.SystemPrincipal()),
			Watch: string(next.ID),
			State: string(domain.WatchPaused),
		})
		if err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := saveWatchRow(ctx, tx, next); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := insertServerRecord(ctx, tx, next.Agent, domain.ServerWatchPaused, now, payload); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}

	case domain.WatchStartCheck:
		tu := domain.Turn{
			ID:        mint.CheckTurn,
			Agent:     next.Agent,
			From:      domain.SystemPrincipal(),
			Async:     true,
			Input:     out.CheckPrompt,
			State:     domain.Queued{},
			CreatedAt: now.UTC(),
		}
		if err := insertQueuedTurnTx(ctx, tx, now, tu, mint.CheckSession, domain.NewSession{}, "", false); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := saveWatchRow(ctx, tx, next); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}

	case domain.WatchStartEval:
		if len(registered) > 0 && !registered[next.EvalHarness] {
			return domain.Watch{}, domain.WatchNoop, fmt.Errorf("store: unregistered eval harness %q", next.EvalHarness)
		}
		evalAg := domain.Agent{
			ID:           mint.EvalAgent,
			Name:         string(mint.EvalAgent),
			Harness:      next.EvalHarness,
			Model:        next.EvalModel,
			Instructions: domain.SealedEvalInstructions,
			Lifetime:     domain.OneTask{Task: out.EvalPrompt},
			Spawn:        domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never},
			CreatedAt:    now.UTC(),
		}
		if err := insertOneTaskAgent(ctx, tx, evalAg); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		acPayload, err := towire.JSON(wire.AgentCreatedPayload{
			By:    towire.Principal(domain.SystemPrincipal()),
			Agent: towire.AgentConfig(evalAg),
		})
		if err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := insertServerRecord(ctx, tx, evalAg.ID, domain.ServerAgentCreated, now, acPayload); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		evalTurn := domain.Turn{
			ID:        mint.EvalTurn,
			Agent:     evalAg.ID,
			From:      domain.SystemPrincipal(),
			Async:     true,
			Input:     out.EvalPrompt,
			State:     domain.Queued{},
			CreatedAt: now.UTC(),
		}
		if err := insertQueuedTurnTx(ctx, tx, now, evalTurn, mint.EvalSession, domain.NewSession{}, "", false); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		workerTurn := ""
		if w.ActiveTurn != nil {
			workerTurn = string(*w.ActiveTurn)
		}
		evPayload, err := towire.JSON(wire.WatchEvalStartedPayload{
			Watch:      string(next.ID),
			EvalAgent:  string(evalAg.ID),
			EvalTurn:   string(evalTurn.ID),
			WorkerTurn: workerTurn,
		})
		if err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := saveWatchRow(ctx, tx, next); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := insertServerRecord(ctx, tx, next.Agent, domain.ServerWatchEvalStarted, now, evPayload); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}

	case domain.WatchRecordPass, domain.WatchRecordFail:
		evTurn := ""
		if w.EvalTurn != nil {
			evTurn = string(*w.EvalTurn)
		}
		evType := domain.ServerWatchPassed
		if out.Action == domain.WatchRecordFail {
			evType = domain.ServerWatchFailed
		}
		payload, err := towire.JSON(wire.WatchOutcomePayload{
			Watch:             string(next.ID),
			EvalTurn:          evTurn,
			ConsecutiveErrors: next.ConsecutiveErrors,
			ErrorHash:         out.ErrorHash,
			ErrorSummary:      out.ErrorSummary,
		})
		if err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := saveWatchRow(ctx, tx, next); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := insertServerRecord(ctx, tx, next.Agent, evType, now, payload); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}

	case domain.WatchTrip:
		var escID string
		if out.EscalateTo != nil && out.EscalationKey != "" {
			first, err := scanTurn(tx.QueryRowContext(ctx, qTurnByKey, "agent", string(next.Agent), out.EscalationKey))
			switch {
			case err == nil:
				tid := first.ID
				next.EscalationTurn = &tid
				escID = string(tid)
			case errors.Is(err, sql.ErrNoRows):
				escTurn := domain.Turn{
					ID:        mint.EscTurn,
					Agent:     *out.EscalateTo,
					From:      domain.AgentPrincipal(next.Agent),
					Async:     true,
					Input:     out.EscalationPrompt,
					State:     domain.Queued{},
					CreatedAt: now.UTC(),
				}
				if err := insertQueuedTurnTx(ctx, tx, now, escTurn, mint.EscSession, domain.CurrentSession{}, out.EscalationKey, true); err != nil {
					return domain.Watch{}, domain.WatchNoop, err
				}
				tid := escTurn.ID
				next.EscalationTurn = &tid
				escID = string(tid)
			default:
				return domain.Watch{}, domain.WatchNoop, err
			}
		}
		payload, err := towire.JSON(wire.WatchTrippedPayload{
			Watch:             string(next.ID),
			ErrorHash:         next.LastErrorHash,
			ErrorSummary:      next.LastErrorSummary,
			ConsecutiveErrors: next.ConsecutiveErrors,
			EscalationTurn:    escID,
		})
		if err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := saveWatchRow(ctx, tx, next); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
		if err := insertServerRecord(ctx, tx, next.Agent, domain.ServerWatchTripped, now, payload); err != nil {
			return domain.Watch{}, domain.WatchNoop, err
		}
	}

	if err := s.commit(tx); err != nil {
		return domain.Watch{}, domain.WatchNoop, err
	}
	return next, out.Action, nil
}

func insertQueuedTurnTx(ctx context.Context, tx *sql.Tx, now time.Time, t domain.Turn, newSess domain.SessionID, ref domain.SessionRef, sendKey string, report bool) error {
	kind, from, err := fromColumns(t.From)
	if err != nil {
		return err
	}
	sessID, err := session(ctx, tx, now, NewTurn{
		ID:         t.ID,
		NewSession: newSess,
		Agent:      t.Agent,
		Session:    ref,
		Input:      t.Input,
	})
	if err != nil {
		return err
	}
	t.Session = sessID
	async := 0
	if t.Async {
		async = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO turns (id, session, agent, from_kind, from_id, parent_turn, async, send_key, input, state, wait_reason, created_at)
		VALUES (?, ?, ?, ?, ?, NULL, ?, ?, ?, 'queued', '', ?)`,
		string(t.ID), string(t.Session), string(t.Agent), kind, from, async, sendKey, t.Input, nanos(now)); err != nil {
		return err
	}
	ti := towire.TurnInput(t)
	ti.Report = report
	inPayload, err := towire.JSON(ti)
	if err != nil {
		return err
	}
	if err := insertRecord(ctx, tx, t.Agent, t.ID, domain.ServerTurnInput, now, inPayload); err != nil {
		return err
	}
	return setTurnState(ctx, tx, t, domain.Queued{}, now)
}

func saveWatchRow(ctx context.Context, tx *sql.Tx, w domain.Watch) error {
	if !storable(w.NextCheckAt) || !storable(w.UpdatedAt) {
		return errTime
	}
	res, err := tx.ExecContext(ctx, `UPDATE watches SET
		state = ?, active_turn = ?, eval_agent = ?, eval_turn = ?,
		last_error_hash = ?, last_error_summary = ?, consecutive_errors = ?, trip_count = ?,
		last_check_at = ?, next_check_at = ?, tripped_at = ?, escalation_turn = ?, updated_at = ?
		WHERE id = ?`,
		string(w.State), optTurnCol(w.ActiveTurn), optAgentCol(w.EvalAgent), optTurnCol(w.EvalTurn),
		w.LastErrorHash, w.LastErrorSummary, w.ConsecutiveErrors, w.TripCount,
		optTimeCol(w.LastCheckAt), nanos(w.NextCheckAt), optTimeCol(w.TrippedAt), optTurnCol(w.EscalationTurn), nanos(w.UpdatedAt),
		string(w.ID))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("store: watch %s update: %d rows, %v", w.ID, n, err)
	}
	return nil
}

func scanWatch(r scanner) (domain.Watch, error) {
	var (
		w                               domain.Watch
		agent, harness, state           string
		intervalNs                      int64
		activeTurn, evalAgent, evalTurn sql.NullString
		escTurn                         sql.NullString
		lastCheck, trippedAt            sql.NullInt64
		nextCheck, createdAt, updatedAt int64
	)
	if err := r.Scan(&w.ID, &agent, &w.CheckPrompt, &w.EvalCommand, &harness, &w.EvalModel,
		&intervalNs, &w.MaxRepeatErrors, &state, &activeTurn, &evalAgent, &evalTurn,
		&w.LastErrorHash, &w.LastErrorSummary, &w.ConsecutiveErrors, &w.TripCount,
		&lastCheck, &nextCheck, &trippedAt, &escTurn, &createdAt, &updatedAt); err != nil {
		return domain.Watch{}, err
	}
	w.Agent = domain.AgentID(agent)
	w.EvalHarness = domain.HarnessName(harness)
	w.Interval = time.Duration(intervalNs)
	w.State = domain.WatchState(state)
	if activeTurn.Valid {
		id := domain.TurnID(activeTurn.String)
		w.ActiveTurn = &id
	}
	if evalAgent.Valid {
		id := domain.AgentID(evalAgent.String)
		w.EvalAgent = &id
	}
	if evalTurn.Valid {
		id := domain.TurnID(evalTurn.String)
		w.EvalTurn = &id
	}
	if escTurn.Valid {
		id := domain.TurnID(escTurn.String)
		w.EscalationTurn = &id
	}
	if lastCheck.Valid {
		t := time.Unix(0, lastCheck.Int64).UTC()
		w.LastCheckAt = &t
	}
	w.NextCheckAt = time.Unix(0, nextCheck).UTC()
	if trippedAt.Valid {
		t := time.Unix(0, trippedAt.Int64).UTC()
		w.TrippedAt = &t
	}
	w.CreatedAt = time.Unix(0, createdAt).UTC()
	w.UpdatedAt = time.Unix(0, updatedAt).UTC()
	return w, nil
}

func optTurnCol(id *domain.TurnID) any {
	if id == nil {
		return nil
	}
	return string(*id)
}

func optAgentCol(id *domain.AgentID) any {
	if id == nil {
		return nil
	}
	return string(*id)
}

func optTimeCol(t *time.Time) any {
	if t == nil {
		return nil
	}
	return nanos(*t)
}
