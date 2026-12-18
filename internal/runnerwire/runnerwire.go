// Package runnerwire holds the messages a runner and the server exchange over
// the runner port: plain data with JSON tags, nothing else. It is private
// (both ends ship with the server and change together) and imports only the
// standard library, so the runner binary does not link the store or SQLite.
//
// "credential" and the keeper's messages come with the PR that first sends
// them.
package runnerwire

import (
	"encoding/json"
	"time"
)

// ToRunner is one message from the server.
type ToRunner struct {
	Type string `json:"type"` // TypeAck | TypeTurn | TypeStop

	// ack: every record of this connection's pod run up to AckSeq is stored;
	// the runner may drop them from its spool. Cumulative, so acks may be
	// skipped or repeated. The first message of every connection is an ack,
	// sent before the server reads anything: the hello. AckSeq is then the
	// seq stored for the pod run, 0 for none, PodRun is the pod run the token
	// belongs to, and the runner sends nothing before it. A runner set up
	// for another pod run stops there, before it touches any spool.
	AckSeq int64  `json:"ack_seq,omitempty"`
	PodRun string `json:"pod_run,omitempty"` // the hello only

	// turn: this pod run should be running this turn. stop: this turn should
	// end now; only TurnID is set. Both state what should be the case, so the
	// server may say the same again, and does on every new connection. What
	// the runner does with them is rules R1-R4 in internal/runner.
	TurnID       string `json:"turn_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	Input        string `json:"input,omitempty"`
	Model        string `json:"model,omitempty"`
	Instructions string `json:"instructions,omitempty"`

	LoginID    string          `json:"login_id,omitempty"`
	Credential json.RawMessage `json:"credential,omitempty"`
	ValidUntil *time.Time      `json:"valid_until,omitempty"`
}

const (
	TypeAck        = "ack"
	TypeTurn       = "turn"
	TypeStop       = "stop"
	TypeCredential = "credential"
)

type KeeperReport struct {
	Type       string          `json:"type"`
	Credential json.RawMessage `json:"credential,omitempty"`
	ValidUntil string          `json:"valid_until,omitempty"`
	Why        string          `json:"why,omitempty"`
}

// FromRunner is one adapter line from an agent pod.
type FromRunner struct {
	// PodRun names the numbering space of Seq. It must equal the pod run of
	// the connection's token: a spool left on the workspace volume by an
	// earlier pod run is caught here instead of being mixed into this one.
	PodRun string `json:"pod_run"`
	// Seq counts from 1 per pod run for records that are spooled and stored.
	// 0 means a live-only line, exactly the deltas: never spooled, stored or
	// acked.
	Seq int64 `json:"seq"`
	// At is when the runner read the line from the adapter.
	At time.Time `json:"at"`
	// Event is the adapter's line as the runner read it: one JSON object,
	// "type" and "turn_id" included. Not adapter.Event: a decode and re-encode
	// would drop zero values and change number notation.
	Event json.RawMessage `json:"event"`
}
