package domain

import (
	"encoding/json"
	"time"
)

// Event is one durable audit record. The events table is append-only and is
// the only stored history; Steps, ToolCalls and the timeline are projections.
type Event struct {
	ID     int64   // assigned by the server on insert; the reading order
	Agent  AgentID // "" for server-level records (logins, devices); see CanSeeRecord
	Turn   TurnID  // "" for agent-level records
	Source EventSource
	// PodRun and Seq are set on SourceAdapter records only. Together with Agent
	// they are the replay key: a runner numbers its records from 1 per pod run.
	PodRun PodRunID
	Seq    int64
	// At is when it happened: stamped by the runner when the adapter emitted the
	// line (it travels with the spooled record), or by the server for its own.
	At      time.Time
	Type    string
	Payload json.RawMessage
}

// ReplayKey identifies an adapter record across runner resends.
type ReplayKey struct {
	Agent  AgentID
	PodRun PodRunID
	Seq    int64
}

// ReplayKey returns the dedupe key of an adapter record. Server and derived
// records have none: they are written once by the server and never deduped.
func (e Event) ReplayKey() (ReplayKey, bool) {
	if e.Source != SourceAdapter {
		return ReplayKey{}, false
	}
	return ReplayKey{Agent: e.Agent, PodRun: e.PodRun, Seq: e.Seq}, true
}

// EventSource tells a reader how far to trust a record.
type EventSource string

const (
	// SourceServer: the server's own actions. An agent cannot forge these.
	SourceServer EventSource = "server"
	// SourceAdapter: reported from inside the pod; self-reported by the harness.
	SourceAdapter EventSource = "adapter"
	// SourceDerived: computed by the server from adapter records. As trustworthy
	// as its inputs, no more.
	SourceDerived EventSource = "derived"
)

// Server-written record types (SourceServer).
const (
	ServerSpawnRequested   = "spawn_requested"
	ServerSpawnDecided     = "spawn_decided"
	ServerAgentCreated     = "agent_created"
	ServerAgentChanged     = "agent_changed"
	ServerAgentDeleted     = "agent_deleted"
	ServerTurnInput        = "turn_input"
	ServerTurnAbort        = "turn_abort"
	ServerPodStarted       = "pod_started"
	ServerPodStopped       = "pod_stopped"
	ServerCredentialSent   = "credential_sent"
	ServerLoginStateChange = "login_state"
	// turn_state is written on EVERY change of a Turn's state.
	ServerTurnState        = "turn_state"
	ServerDevicePaired     = "device_paired"
	ServerDeviceRevoked    = "device_revoked"
	ServerSpawnRefused     = "spawn_refused" // a request the rules turned down at once
	ServerLoginAdded       = "login_added"
	ServerLoginDeleted     = "login_deleted"
	ServerWatchCreated     = "watch_created"
	ServerWatchEvalStarted = "watch_eval_started"
	ServerWatchPassed      = "watch_passed"
	ServerWatchFailed      = "watch_failed"
	ServerWatchTripped     = "watch_tripped"
	ServerWatchReset       = "watch_reset"
	ServerWatchPaused      = "watch_paused"
)

// The payload of every type above is fixed in proto/api (wire types).

// Derived record types (SourceDerived).
const (
	DerivedContextChange = "context_change"
)

// Adapter record types (SourceAdapter): the adapter's own line types, stored
// with the line as payload. Mirrors proto/adapter, which domain may not import.
const (
	adapterStepStart = "step_start"
	adapterToolStart = "tool_start"
	adapterToolEnd   = "tool_end"
	adapterStepEnd   = "step_end"
	adapterNote      = "note"
	adapterTurnEnd   = "turn_end"
	adapterContext   = "context"
)

// IsContext reports whether e is an adapter "context" record: a full
// snapshot of what the next step runs with, which the store compares with
// the conversation's one before (DiffContext).
func IsContext(e Event) bool { return e.Source == SourceAdapter && e.Type == adapterContext }

// TurnEnd reads an adapter turn_end record for OnTurnEnd. ok is false for
// any other record. A turn_end whose payload does not read gives outcome "",
// which OnTurnEnd fails: a turn_end always ends its turn.
func TurnEnd(e Event) (outcome string, d TurnEndDetail, ok bool) {
	if e.Source != SourceAdapter || e.Type != adapterTurnEnd {
		return "", TurnEndDetail{}, false
	}
	var l struct {
		Outcome     string `json:"outcome"`
		FinalText   string `json:"final_text"`
		Error       string `json:"error"`
		RetryAfterS int64  `json:"retry_after_s"`
	}
	if json.Unmarshal(e.Payload, &l) != nil {
		return "", TurnEndDetail{}, true
	}
	return l.Outcome, TurnEndDetail{FinalText: l.FinalText, Error: l.Error, RetryAfter: time.Duration(l.RetryAfterS) * time.Second}, true
}

// adapterLine is the part of an adapter line the projections read. Field
// names follow proto/adapter/SPEC.md.
type adapterLine struct {
	Step         int64           `json:"step"`
	Text         string          `json:"text"`
	Reasoning    string          `json:"reasoning"`
	Model        string          `json:"model"`
	Usage        *adapterUsage   `json:"usage"`
	CallID       string          `json:"call_id"`
	ParentCallID string          `json:"parent_call_id"`
	Name         string          `json:"name"`
	Args         json.RawMessage `json:"args"`
	Result       json.RawMessage `json:"result"`
	IsError      bool            `json:"is_error"`
	SystemPrompt string          `json:"system_prompt"`
	// Tools: the schema says only "an array", so an item may be anything;
	// toolNames reads the names it can (TestAdapterLineTakesWhatTheSchemaAllows).
	Tools []json.RawMessage `json:"tools"`
}

// toolNames is the set of names of the tools that are objects with a
// string "name", spelled exactly so: an item is free-form, and a struct
// decoder would also take "Name" or "NAME" for it. Other items name no tool.
func toolNames(tools []json.RawMessage) map[string]bool {
	m := map[string]bool{}
	for _, raw := range tools {
		var obj map[string]json.RawMessage
		var name string
		if json.Unmarshal(raw, &obj) == nil && json.Unmarshal(obj["name"], &name) == nil && name != "" {
			m[name] = true
		}
	}
	return m
}

type adapterUsage struct {
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cache_read"`
	CacheWrite int64   `json:"cache_write"`
	CostUSD    float64 `json:"cost_usd"`
}

// BlobRef stands in for large content (screenshots, files) inside an event
// payload. The bytes live in the server's blob directory, addressed by hash.
type BlobRef struct {
	Blob      string `json:"blob"` // sha256 hex
	MediaType string `json:"media_type"`
	Bytes     int64  `json:"bytes"`
}
