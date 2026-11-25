// Runner: PID 1 of every pod the server creates. Injected by the server, never
// part of a plugin image. Bridges a child process (stdio) and the server
// (WebSocket). Two roles: agent pod and keeper pod.
//
// SKETCH (4th edition): signatures only.
package runner

import (
	"context"
	"encoding/json"
	"time"

	"factory/proto/adapter"
)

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
//     - server "turn"/"abort" -> adapter stdin;
//     - server "credential"   -> write CredentialFile (0600, atomic rename);
//     - adapter line          -> stamp the time now, number it, spool it, send it;
//  4. if the adapter exits mid-turn, emit turn_end{outcome: failed} for it.
//
// The runner never interprets a harness. Records are numbered from 1 per pod
// run and kept on disk, with their timestamps, until the server acks them. A
// server restart therefore loses no record and no duration.
func RunAgent(ctx context.Context, cfg Config) error { panic("not implemented") }

// RunKeeper starts the keeper command, forwards every adapter.KeeperLine to
// the server, and remembers the last one so it can send it again after a
// reconnect. Nothing is spooled and nothing is logged: the line is a secret.
func RunKeeper(ctx context.Context, cfg Config) error { panic("not implemented") }

// ---- runner <-> server wire (private; may change with the server) --------------

type ToRunner struct {
	Type string `json:"type"` // "turn" | "abort" | "ack" | "credential"

	// turn, abort
	TurnID       string `json:"turn_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	Input        string `json:"input,omitempty"`
	Model        string `json:"model,omitempty"`
	Instructions string `json:"instructions,omitempty"`

	// ack
	AckSeq int64 `json:"ack_seq,omitempty"`

	// credential (agent role)
	Credential json.RawMessage `json:"credential,omitempty"`
}

// FromRunner: agent role. Seq 0 = live-only delta, not spooled.
type FromRunner struct {
	PodRun string        `json:"pod_run"`
	Seq    int64         `json:"seq"`
	At     time.Time     `json:"at"` // when the adapter emitted it
	Event  adapter.Event `json:"event"`
}

// FromKeeper: keeper role.
type FromKeeper struct {
	Line adapter.KeeperLine `json:"line"`
}
