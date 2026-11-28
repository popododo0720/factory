// SKETCH: what internal/gateway gains. Signatures only, not compiled.
// The first block is needed by C already; building it in this shape saves L
// a rewrite.
package sketch

import (
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
)

type Gateway struct{}

// ---- C ---------------------------------------------------------------------------
//
// One connection per pod run. A second connection with the same token
// replaces the first, which is closed: a runner that reconnects before the
// server noticed the old connection die must not be refused.
//
// "A run that ended loses its open connection": each time the gateway pings
// a connection (every 30 s) it asks PodAuth about the token again and closes
// the connection when the run is over. No call from whoever ended the run:
// `factoryd pod-run` is another process and could not make one.
//
// New takes a third argument, wake func(), called when a connection is added
// or removed. C passes a function that does nothing; L passes the loop's.

// ---- L ---------------------------------------------------------------------------

// Connected lists the pod runs whose runner is connected now.
func (g *Gateway) Connected() map[domain.PodRunID]domain.AgentID { panic("not implemented") }

// Tell: see control.Runners. Each connection remembers the last state it was
// told and has room for one state waiting to be written; a newer one
// replaces it. The connection's own goroutine writes it, with the write
// timeout the acks have, so a slow runner cannot hold up the loop. A failed
// write closes the connection; the next one is told again.
func (g *Gateway) Tell(run domain.PodRunID, want runnerwire.ToRunner) {}

// The gateway passes no time to AppendAdapterEvents: the store reads its own
// clock (changed 2026-11-26, PR #32). It does not wake the loop after storing
// records: the store's after-commit hook does (2026-11-26,
// ../2026-11-26-send-stream). Every error of AppendAdapterEvents closes the
// connection; after store.ErrRunEnded the runner's next dial gets 401.
//
// The same rule as the store's (store_turns.go: stored, sent again, or the
// run is over) holds for what the gateway refuses itself. A message that
// decode or record() refuses for what it says (not JSON, a line CheckLine
// refuses, another pod run) will be refused again when the runner sends it
// again. So the gateway ends the pod run (EndPodRun, pod_stopped saying why)
// before it closes with 1008. Unit 5, not PR #32. Until then such a message
// stalls the run: the runner keeps dialling, so LostAfter may never end it.
