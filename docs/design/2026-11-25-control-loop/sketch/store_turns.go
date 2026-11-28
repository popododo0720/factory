// SKETCH (L, 2nd version after the adversarial pass): how a turn's state
// changes. Signatures only, not compiled. Lives in internal/store, on top of
// plan A's tables and B's CreateTurn.
package sketch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

// The rule everything below follows:
//
//	A Queued turn is ended by the server.
//	A Running turn is ended only by its runner's turn_end, or by the end of
//	its pod run. Never by anything else.
//
// So the runner never runs a turn the server has ended, and no record of a
// turn arrives after its turn_state "done".
//
// Schema additions:
//
//	-- an agent runs one turn at a time
//	CREATE UNIQUE INDEX turns_running ON turns (agent) WHERE state = 'running';
//	-- Done is final
//	CREATE TRIGGER turns_done_final BEFORE UPDATE ON turns WHEN OLD.state = 'done'
//		BEGIN SELECT RAISE(ABORT, 'a done turn does not change'); END;
//	CREATE TRIGGER turns_no_delete BEFORE DELETE ON turns
//		BEGIN SELECT RAISE(ABORT, 'turns are never deleted'); END;
//	-- an abort was asked for and the runner has not ended the turn yet
//	abort_at INTEGER, -- new column of turns; the state CHECK gains
//	                  -- "abort_at IS NULL" for 'queued' and for 'done'
//
// These hold for the plain INSERT and UPDATE the store writes. INSERT OR
// REPLACE and UPDATE OR REPLACE get around a unique index and the triggers
// (as they did for events before #16 hardened it); the store never writes
// them.
//
// Kept by the methods, not by the schema (two tables): a Running turn's agent
// has a live pod run. Dispatch needs one, StartPodRun refuses a second one,
// EndPodRun ends the turn with the run.

type Store struct{}

// setTurnState is the ONLY code that writes a turn's state after CreateTurn.
// It writes the row and the turn_state record (payload from towire, record
// time = now, the server's clock) in the caller's transaction. Unexported on
// purpose: a state change leaves the store only as one of the steps below.
func setTurnState(ctx context.Context, tx *sql.Tx, t domain.Turn, to domain.TurnState, now time.Time) error {
	panic("not implemented")
}

// Schedule runs one scheduling step in ONE write transaction: it loads the
// snapshot, calls decide, and applies the turn part of the plan decide
// returns:
//
//	Dispatch  Queued -> Running{now}
//	Requeue   Queued -> Queued{reason}
//	FailTurns Queued -> Done{Failed, Error: reason, EndedAt: now}
//
// The snapshot holds live agents, open turns, and one PodInfo per live pod
// run (LastBusy = zero while a turn runs, else the later of the run's start
// and the end of the agent's last turn). Connected is false and Limits is
// zero: decide fills them in. Approvals, Logins and Keepers stay empty until
// they exist.
//
// decide runs inside the transaction, so the plan is never older than the
// state it is applied to. Like the payload functions of devices, it must not
// call the store. The plan is returned for the parts the caller carries out.
func (s *Store) Schedule(ctx context.Context, now time.Time, decide func(domain.Snapshot) domain.Plan) (domain.Plan, error) {
	panic("not implemented")
}

// RunningTurn is what the runner of a pod run must be told.
type RunningTurn struct {
	Turn         domain.Turn
	Model        string     // the agent's, as configured now
	Instructions string     // the agent's, as configured now
	AbortAt      *time.Time // set: an abort was asked for at that time
}

// RunningTurns returns the Running turn of every live pod run that has one.
func (s *Store) RunningTurns(ctx context.Context) (map[domain.PodRunID]RunningTurn, error) {
	panic("not implemented")
}

// ErrRunEnded: the pod run is over; it stores nothing more. It is also the
// result when AppendAdapterEvents ended the run itself (below).
//
// There is no ErrForeignTurn (removed 2026-11-26, PR #32 r2): a refusal that
// leaves the run live would stop the run for good, see the rule below.
var ErrRunEnded = errors.New("store: the pod run has ended")

// AppendAdapterEvents keeps the signature of plan A. It takes no `now`: the
// store reads its own clock inside the transaction (changed 2026-11-26, PR
// #32), so the gateway's call does not change.
//
// The server answers a batch in one of three ways, never a fourth:
//
//   - stored: the ack;
//   - not now: nothing is stored, no ack, the gateway closes the connection
//     and the runner sends the same records again (a seq gap, a busy or
//     failing database);
//   - never: the pod run is ended, in the transaction of that call.
//
// "Refused, and the run lives on" does not exist. The runner's spool is one
// sequence: a record the server will never store holds back every record
// behind it, the turn_end of the Running turn included. LostAfter does not
// help: it counts time without a connection, and that runner keeps dialling.
//
// The rules, all inside the transaction that stores the records:
//
//   - the pod run must be the agent's and live, else ErrRunEnded and nothing
//     is stored. The end of a run ends its turn, so a record let in after it
//     would be a record of a finished turn. The gateway closes the
//     connection; the runner's next dial gets 401 and it exits;
//   - a record at or below the stored seq is a replay: skipped, not checked;
//   - a new record must be a record of the agent's Running turn. One that is
//     not (a turn that is Queued or Done, a turn of another agent, or any
//     turn when none is Running) is a "never". The new records before it in
//     the batch stay stored; it and the ones after it are not; the run ends
//     as in EndPodRun, by the same code: pod_stopped saying why, and the
//     Running turn, if any, Done{Aborted} when an abort was asked for, else
//     Done{Failed, "the runner sent a record of turn X, which is not
//     running"}. That commits, and the result is ErrRunEnded wrapping the
//     reason. This happens only when the server and the runner disagree
//     about which turn runs, which is a bug in one of them; ending the run
//     makes it visible and frees the agent for a new pod run;
//   - a turn_end ends the Running turn: domain.OnTurnEnd (held = nil until
//     logins exist) and setTurnState. The `at` given to OnTurnEnd is the
//     record's time cut to [the turn's StartedAt, now], the start winning:
//     the record's time comes from the pod, and a time in the future would
//     make the pod look busy for ever to Schedule. After it the agent has no
//     Running turn, so a later record of the batch falls under the rule
//     above.
//
// So "the turn_end is stored" and "the turn is over" cannot come apart, no
// record of a turn comes after its turn_state "done", and no record can
// stall a live run. A batch that stores nothing (the hello, replays) commits
// nothing.
func (s *Store) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (ackedSeq int64, err error) {
	panic("not implemented")
}

// AbortTurn takes an abort request, with its turn_abort record (payload: who
// and why, the caller's).
//
//	Queued   -> Done{Aborted} now.
//	Running  -> stays Running; abort_at = now. The runner is told to stop it,
//	            and its turn_end ends it.
//	Running with abort_at set, or Done -> nothing changes, nothing is written.
func (s *Store) AbortTurn(ctx context.Context, turn domain.TurnID, now time.Time, payload json.RawMessage) (domain.Turn, error) {
	panic("not implemented")
}

// EndPodRun: same signature as plan A. Addition: the agent's Running turn, if
// any, ends in the same transaction: Done{Aborted} when an abort was asked
// for, else Done{Failed, "the pod stopped during the turn"}.
func (s *Store) EndPodRun(ctx context.Context, run domain.PodRunID, now time.Time, payload json.RawMessage) error {
	panic("not implemented")
}

// ---- internal/domain: one addition ---------------------------------------------

// TurnEnd reads an adapter turn_end record for OnTurnEnd. ok is false for
// any other record. Lives next to adapterLine, which already reads adapter
// payloads.
func TurnEnd(e domain.Event) (outcome string, d domain.TurnEndDetail, ok bool) {
	panic("not implemented")
}
