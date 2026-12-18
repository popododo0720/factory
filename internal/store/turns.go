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

// The reads CreateTurn makes under the write lock. Each one finds its rows
// through an index, never by reading a table whole (TestLockedReadsUseAnIndex):
// turns and sessions only grow, and every other writer waits meanwhile.
// qTurnByKey says send_key <> ” so that SQLite may use the partial index.
const (
	qTurnByKey     = `SELECT ` + turnColumns + ` FROM turns WHERE from_kind = ? AND from_id = ? AND send_key = ? AND send_key <> ''`
	qSessionOf     = `SELECT id FROM sessions WHERE id = ? AND agent = ?`
	qNewestSession = `SELECT id FROM sessions WHERE agent = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`
)

// NewTurn is what Send asks for. The ids are minted by the caller before
// the transaction, as for agents and pod runs.
type NewTurn struct {
	ID         domain.TurnID
	NewSession domain.SessionID // used only when a session is made
	Agent      domain.AgentID
	From       domain.Principal
	ParentTurn *domain.TurnID
	Async      bool
	Session    domain.SessionRef
	Input      string
	Key        string // "" = none
}

// CreateTurn stores a Queued{""} turn in ONE write transaction (Shared
// 2026-11-26-send-stream):
//
//  1. Key set and a turn of the same sender (From) has it: that turn is
//     returned, created false, nothing is written and prepare is not
//     called. This comes first, so a repeat answers the same whatever
//     happened since; whether the repeat asked for the same is the caller's.
//  2. The target agent, as stored (a deleted one too); none is ErrNotFound.
//  3. The session: CurrentSession = the agent's newest one, or a new one;
//     NewSession = a new one (id NewSession, title domain.SessionTitle of
//     the input); ThisSession = that session if it is the agent's, else
//     ErrNotFound.
//  4. prepare(target, the turn as it will be stored). Its error aborts the
//     step, nothing is written, and the error is returned as it is: this is
//     where internal/api refuses, with the agent the transaction sees. Else
//     it returns the turn_input payload.
//  5. The session row if new, the turn row, turn_input, and turn_state
//     through setTurnState, all at now. Both records carry the turn's agent
//     and its id (events.turn): Stream reads a turn's records by it.
//
// prepare runs inside the transaction, which holds the store's only
// connection: it only decides and encodes, and never calls the store.
func (s *Store) CreateTurn(ctx context.Context, now time.Time, n NewTurn,
	prepare func(target domain.Agent, t domain.Turn, tree domain.Tree) (turnInput json.RawMessage, err error)) (t domain.Turn, created bool, err error) {
	if !storable(now) {
		return domain.Turn{}, false, errTime
	}
	kind, from, err := fromColumns(n.From)
	if err != nil {
		return domain.Turn{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Turn{}, false, err
	}
	defer tx.Rollback()
	if n.Key != "" {
		first, err := scanTurn(tx.QueryRowContext(ctx, qTurnByKey, kind, from, n.Key))
		switch {
		case err == nil:
			return first, false, nil
		case !errors.Is(err, sql.ErrNoRows):
			return domain.Turn{}, false, err
		}
	}
	target, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, string(n.Agent)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Turn{}, false, ErrNotFound
	}
	if err != nil {
		return domain.Turn{}, false, err
	}
	t = domain.Turn{ID: n.ID, Agent: n.Agent, From: n.From, ParentTurn: n.ParentTurn, Async: n.Async, Input: n.Input, State: domain.Queued{}, CreatedAt: now}
	var tree domain.Tree
	if caller, isAgent := n.From.Agent(); isAgent {
		if t.ParentTurn == nil {
			rt, _, err := runningTurn(ctx, tx, caller)
			if err != nil {
				return domain.Turn{}, false, err
			}
			if rt != nil {
				pid := rt.ID
				t.ParentTurn = &pid
			}
		}
		if tree, err = ancestorTree(ctx, tx, target.ID, caller); err != nil {
			return domain.Turn{}, false, err
		}
	} else {
		tree = domain.NewTree(map[domain.AgentID]domain.Agent{target.ID: target})
	}
	if t.Session, err = session(ctx, tx, now, n); err != nil {
		return domain.Turn{}, false, err
	}
	in, err := prepare(target, t, tree)
	if err != nil {
		return domain.Turn{}, false, err
	}
	var parent any
	if t.ParentTurn != nil {
		parent = string(*t.ParentTurn)
	}
	async := 0
	if t.Async {
		async = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO turns (id, session, agent, from_kind, from_id, parent_turn, async, send_key, input, state, wait_reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', '', ?)`,
		string(t.ID), string(t.Session), string(t.Agent), kind, from, parent, async, n.Key, t.Input, nanos(now)); err != nil {
		return domain.Turn{}, false, err
	}
	if err := insertRecord(ctx, tx, t.Agent, t.ID, domain.ServerTurnInput, now, in); err != nil {
		return domain.Turn{}, false, err
	}
	if err := setTurnState(ctx, tx, t, t.State, now); err != nil {
		return domain.Turn{}, false, err
	}
	if err := s.commit(tx); err != nil {
		return domain.Turn{}, false, err
	}
	return t, true, nil
}

// session resolves n.Session for a turn of n.Agent, making the session
// when it asks for a new one.
func session(ctx context.Context, tx *sql.Tx, now time.Time, n NewTurn) (domain.SessionID, error) {
	var id string
	switch r := n.Session.(type) {
	case domain.ThisSession:
		err := tx.QueryRowContext(ctx, qSessionOf, string(r.ID), string(n.Agent)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return domain.SessionID(id), err
	case domain.CurrentSession:
		err := tx.QueryRowContext(ctx, qNewestSession, string(n.Agent)).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return domain.SessionID(id), err
		}
	case domain.NewSession:
	default:
		return "", fmt.Errorf("store: %T is not a session ref", n.Session)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, agent, title, created_at) VALUES (?, ?, ?, ?)`,
		string(n.NewSession), string(n.Agent), domain.SessionTitle(n.Input), nanos(now))
	return n.NewSession, err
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
	payload, err := towire.JSON(wire.TurnStatePayload{State: st})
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

const turnColumns = `id, session, agent, from_kind, from_id, parent_turn, async, input, state, wait_reason, started_at, outcome, final_text, error, ended_at, created_at`

func scanTurn(r scanner) (domain.Turn, error) {
	var (
		t                                  domain.Turn
		kind, from, state                  string
		parent, reason, outcome, text, msg sql.NullString
		async                              int
		started, ended                     sql.NullInt64
		created                            int64
	)
	if err := r.Scan(&t.ID, &t.Session, &t.Agent, &kind, &from, &parent, &async, &t.Input, &state, &reason, &started, &outcome, &text, &msg, &ended, &created); err != nil {
		return domain.Turn{}, err
	}
	t.Async = async != 0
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
