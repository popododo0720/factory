// Package runnerwire holds the messages a runner and the server exchange over
// the runner port: plain data with JSON tags, nothing else. It is private
// (both ends ship with the server and change together) and imports only the
// standard library, so the runner binary does not link the store or SQLite.
//
// Only what the gateway uses so far; "turn", "abort", "credential" and the
// keeper's messages come with the PR that first sends them.
package runnerwire

import (
	"encoding/json"
	"time"
)

// ToRunner is one message from the server.
type ToRunner struct {
	Type string `json:"type"` // TypeAck

	// ack: every record of this connection's pod run up to AckSeq is stored;
	// the runner may drop them from its spool. Cumulative, so acks may be
	// skipped or repeated.
	AckSeq int64 `json:"ack_seq,omitempty"`
}

const TypeAck = "ack"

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
