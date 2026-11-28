// SKETCH: additions to internal/runnerwire, and what they ask of the runner
// (plan C). Not compiled.
package sketch

type ToRunner struct {
	Type string `json:"type"` // "ack" | "turn" | "stop"

	// ack (as today)
	AckSeq int64 `json:"ack_seq,omitempty"`

	// turn: the agent should be running this turn.
	// stop: this turn should end now. Only TurnID is set.
	TurnID       string `json:"turn_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	Input        string `json:"input,omitempty"`
	Model        string `json:"model,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

// The server states what should be the case; it may say the same thing
// again, and on every new connection it does. The runner's side:
//
//  R1. "turn" with a turn_id this pod run has received before: ignore it.
//      The received ids are kept on disk with the spool, so this also holds
//      after the runner process restarts inside the same pod run.
//  R2. "stop" T:
//        T is running        -> end it: abort to the adapter; after a grace
//                               period (well under the server's AbortGrace)
//                               kill the adapter.
//        T was never received -> mark it received and write its turn_end
//                               {outcome: aborted} yourself. The server waits
//                               for that turn_end; without it the turn would
//                               never end.
//        T has ended         -> ignore.
//  R3. Every received turn gets exactly one turn_end in the spool: the
//      adapter's, or the runner's own when the adapter exits without one, or
//      when the runner restarts and finds a received turn without one. The
//      runner's own says {outcome: aborted} if it was told to stop that turn,
//      else {outcome: failed}.
//  R4. An adapter line whose turn_id is not the running turn's is a
//      violation of the adapter spec (rule turn.id). The runner does not
//      spool it and ends the turn as failed, also when it was told to stop
//      that turn: R4 comes before R3. The server ends the pod run on
//      a record of a turn that is not the agent's Running turn (changed
//      2026-11-26, store_turns.go: stored, sent again, or the run is over).
//
// The server never sends "turn" while the turn it sent before has no stored
// turn_end. A runner that sees it anyway has met a server bug; it ends the
// new turn as failed at once and says why (changed 2026-11-26: no queue in
// the runner; see 2026-11-26-runner/sketch/runner.go). That turn_end is a
// record of a turn that is not Running, so the server ends the pod run when
// it arrives: the disagreement ends the run, it does not stall it.
//
// The old "abort" message is "stop".
