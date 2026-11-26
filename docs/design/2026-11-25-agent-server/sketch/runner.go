// Runner: PID 1 of every pod the server creates. Injected by the server, never
// part of a plugin image. Bridges a child process (stdio) and the server
// (WebSocket). Two roles: agent pod and keeper pod.
//
// SKETCH (4th edition): signatures only.
package runner

import "context"

// Config comes from FACTORY_* env vars set by BuildPod / BuildKeeperPod.
type Config struct {
	ServerURL      string
	Token          string
	PodRun         string   // this start of this pod
	ChildCmd       []string // everything after `--`: the adapter, or the keeper
	SpoolDir       string   // agent role: on the agent workspace volume
	CredentialFile string   // agent role: HarnessLogin.DeliverTo, "" when the harness has no login
}

// RunAgent does, in order:
//  1. start the adapter, wait for Ready (protocol version must match);
//  2. dial the server, replay spooled records that were never acked;
//  3. loop:
//     - server "turn"/"stop"  -> adapter stdin, by R1-R4 below;
//     - server "credential"   -> write CredentialFile (0600, atomic rename);
//     - adapter line          -> stamp the time now, number it, spool it, send it;
//  4. if the adapter exits mid-turn, emit turn_end{outcome: failed} for it.
//
// R1-R4 (Shared 2026-11-25-control-loop/sketch/runnerwire.go):
//
//	R1. a "turn" this pod run has received before is ignored (the received
//	    ids are on disk with the spool);
//	R2. "stop" T: running -> abort, then kill the adapter after a grace
//	    period; never received -> its own turn_end{outcome: aborted};
//	    ended -> ignored;
//	R3. every received turn gets exactly one turn_end in the spool (the
//	    runner's own is aborted if it was told to stop the turn, else failed);
//	R4. an adapter line of another turn_id is not spooled, and the turn ends
//	    failed.
//
// The runner never interprets a harness. Records are numbered from 1 per pod
// run and kept on disk, with their timestamps, until the server acks them. A
// server restart therefore loses no record and no duration.
func RunAgent(ctx context.Context, cfg Config) error { panic("not implemented") }

// RunKeeper starts the keeper command, forwards every adapter.KeeperLine to
// the server, and remembers the last one so it can send it again after a
// reconnect. Nothing is spooled and nothing is logged: the line is a secret.
func RunKeeper(ctx context.Context, cfg Config) error { panic("not implemented") }

// ---- runner <-> server wire ---------------------------------------------------
//
// The messages are in internal/runnerwire (private, standard library only;
// design: 2026-11-25-gateway-wire). FromRunner.Event is the adapter's line as
// json.RawMessage, and seq 0 is exactly the deltas.
