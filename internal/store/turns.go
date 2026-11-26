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

// Turns (Shared 2026-11-25-control-loop). The rule the steps keep:
//
//	A Queued turn is ended by the server. A Running turn is ended only by
//	its runner's turn_end, or by the end of its pod run.
//
// A turn's state is written by setTurnState alone, always with its
// turn_state record, and setTurnState is called only from the store's step
// methods (CreateTurn here; Schedule, AppendAdapterEvents, AbortTurn and
// EndPodRun with the control loop). The schema keeps one running turn per
// agent, a done turn final, and every turn (migration 3).

var (
	// ErrOneTaskTarget: a one-task agent takes no turns but its task.
	ErrOneTaskTarget = errors.New("store: a one-task agent takes no other turn")
	// ErrNoSession: the session named is not a session of the agent.
	ErrNoSession = errors.New("store: no such session of the agent")
)

// CreateTurn makes the turn t asks for, Queued{""}, in ONE write transaction
// with its turn_input and turn_state records at now, and returns it with
// created true. From t it takes ID, Agent, From, ParentTurn and Input; the
// session comes from ref, CreatedAt is now.
//
//   - key "" is no key. A key already used by the same sender (From) returns
//     the turn made with it and created false, and writes nothing: a client
//     that lost the answer sends again. Checked first, so the answer is the
//     same after the agent is gone;
//   - the agent must be live (ErrNotFound) and Standing (ErrOneTaskTarget);
//   - CurrentSession is the agent's newest session, or a new one if it has
//     none; NewSession is a new one; ThisSession must be one of the agent's
//     (ErrNoSession). A new session gets the id newSession and its title
//     from the input (domain.SessionTitle).
func (s *Store) CreateTurn(ctx context.Context, now time.Time, t domain.Turn, ref domain.SessionRef, newSession domain.SessionID, key string) (domain.Turn, bool, error) {
	if !storable(now) {
		return domain.Turn{}, false, errTime
	}
	kind, id, err := fromColumns(t.From)
	if err != nil {
		return domain.Turn{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Turn{}, false, err
	}
	defer tx.Rollback()
	if key != "" {
		first, err := scanTurn(tx.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE from_kind = ? AND from_id = ? AND send_key = ?`, kind, id, key))
		switch {
		case err == nil:
			return first, false, nil
		case !errors.Is(err, sql.ErrNoRows):
			return domain.Turn{}, false, err
		}
	}
	var (
		lifetime string
		deleted  sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `SELECT lifetime, deleted_at FROM agents WHERE id = ?`, string(t.Agent)).Scan(&lifetime, &deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && deleted.Valid:
		return domain.Turn{}, false, ErrNotFound
	case err != nil:
		return domain.Turn{}, false, err
	case lifetime != "standing":
		return domain.Turn{}, false, ErrOneTaskTarget
	}
	if t.Session, err = session(ctx, tx, now, t.Agent, ref, newSession, t.Input); err != nil {
		return domain.Turn{}, false, err
	}
	t.State, t.CreatedAt = domain.Queued{}, now
	var parent any
	if t.ParentTurn != nil {
		parent = string(*t.ParentTurn)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO turns (id, session, agent, from_kind, from_id, parent_turn, send_key, input, state, wait_reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'queued', '', ?)`,
		string(t.ID), string(t.Session), string(t.Agent), kind, id, parent, key, t.Input, nanos(now)); err != nil {
		return domain.Turn{}, false, err
	}
	in, err := json.Marshal(towire.TurnInput(t))
	if err != nil {
		return domain.Turn{}, false, err
	}
	if err := insertRecord(ctx, tx, t.Agent, t.ID, domain.ServerTurnInput, now, in); err != nil {
		return domain.Turn{}, false, err
	}
	if err := setTurnState(ctx, tx, t, t.State, now); err != nil {
		return domain.Turn{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Turn{}, false, err
	}
	return t, true, nil
}

// session resolves ref for a turn of agent, making the session when ref
// asks for a new one.
func session(ctx context.Context, tx *sql.Tx, now time.Time, agent domain.AgentID, ref domain.SessionRef, newID domain.SessionID, input string) (domain.SessionID, error) {
	switch r := ref.(type) {
	case domain.ThisSession:
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE id = ? AND agent = ?`, string(r.ID), string(agent)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNoSession
		}
		return domain.SessionID(id), err
	case domain.CurrentSession:
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE agent = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, string(agent)).Scan(&id)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return domain.SessionID(id), err
		}
	case domain.NewSession:
	default:
		return "", fmt.Errorf("store: %T is not a session ref", ref)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, agent, title, created_at) VALUES (?, ?, ?, ?)`,
		string(newID), string(agent), domain.SessionTitle(input), nanos(now))
	return newID, err
}

// setTurnState is the ONLY code that writes a turn's state. It writes the
// state columns of t's row (an abort asked for ends with any change) and the
// turn_state record, at now, the server's clock, in the caller's
// transaction. Unexported on purpose: a state change leaves the store only
// as one of its steps.
func setTurnState(ctx context.Context, tx *sql.Tx, t domain.Turn, to domain.TurnState, now time.Time) error {
	st, err := towire.TurnState(to)
	if err != nil {
		return err
	}
	var reason, outcome, text, errText, started, ended any
	switch to := to.(type) {
	case domain.Queued:
		reason = string(to.Reason)
	case domain.Running:
		if !storable(to.StartedAt) {
			return errTime
		}
		started = nanos(to.StartedAt)
	case domain.Done:
		if !storable(to.EndedAt) {
			return errTime
		}
		outcome, text, errText, ended = string(to.Outcome), to.FinalText, to.Error, nanos(to.EndedAt)
	}
	res, err := tx.ExecContext(ctx, `UPDATE turns SET state = ?, wait_reason = ?, started_at = ?, outcome = ?, final_text = ?, error = ?, ended_at = ?, abort_at = NULL
		WHERE id = ? AND agent = ?`, st.Type, reason, started, outcome, text, errText, ended, string(t.ID), string(t.Agent))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("store: turn %s of %s: %d rows, %v", t.ID, t.Agent, n, err)
	}
	payload, err := json.Marshal(wire.TurnStatePayload{State: st})
	if err != nil {
		return err
	}
	return insertRecord(ctx, tx, t.Agent, t.ID, domain.ServerTurnState, now, payload)
}

// Turn returns one turn; ErrNotFound for none.
func (s *Store) Turn(ctx context.Context, id domain.TurnID) (domain.Turn, error) {
	t, err := scanTurn(s.db.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id = ?`, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Turn{}, ErrNotFound
	}
	return t, err
}

// fromColumns: the zero Principal (nobody) sends nothing.
func fromColumns(p domain.Principal) (kind, id string, err error) {
	if dev, ok := p.Device(); ok && dev != "" {
		return "user", string(dev), nil
	}
	if ag, ok := p.Agent(); ok && ag != "" {
		return "agent", string(ag), nil
	}
	if p.IsSystem() {
		return "system", "", nil
	}
	return "", "", errors.New("store: a turn needs a sender: a device, an agent or the system")
}

const turnColumns = `id, session, agent, from_kind, from_id, parent_turn, input, state, wait_reason, started_at, outcome, final_text, error, ended_at, created_at`

func scanTurn(r scanner) (domain.Turn, error) {
	var (
		t                                  domain.Turn
		kind, from, state                  string
		parent, reason, outcome, text, msg sql.NullString
		started, ended                     sql.NullInt64
		created                            int64
	)
	if err := r.Scan(&t.ID, &t.Session, &t.Agent, &kind, &from, &parent, &t.Input, &state, &reason, &started, &outcome, &text, &msg, &ended, &created); err != nil {
		return domain.Turn{}, err
	}
	switch kind {
	case "user":
		t.From = domain.UserPrincipal(domain.DeviceID(from))
	case "agent":
		t.From = domain.AgentPrincipal(domain.AgentID(from))
	default:
		t.From = domain.SystemPrincipal()
	}
	if parent.Valid {
		p := domain.TurnID(parent.String)
		t.ParentTurn = &p
	}
	switch state {
	case "queued":
		t.State = domain.Queued{Reason: domain.WaitReason(reason.String)}
	case "running":
		t.State = domain.Running{StartedAt: time.Unix(0, started.Int64).UTC()}
	default:
		t.State = domain.Done{Outcome: domain.Outcome(outcome.String), FinalText: text.String, Error: msg.String, EndedAt: time.Unix(0, ended.Int64).UTC()}
	}
	t.CreatedAt = time.Unix(0, created).UTC()
	return t, nil
}
