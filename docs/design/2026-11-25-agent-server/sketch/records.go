// Package api holds the wire types of the public HTTP API: plain data with
// JSON tags, nothing else. It imports only the standard library and is what
// the CLI and any Go client import. proto/api/openapi.yaml documents the same
// shapes, and a test keeps the two agreeing.
//
// Within /api/v1 fields are only ever added; a client ignores fields and
// record types it does not know.
//
// SKETCH (6th edition): types only. Lives in proto/api, NOT in internal/domain.
//
// Why here (decided after build step 2 friction): the domain's closed types
// are Go interfaces, and Go cannot decode into an interface field, so every
// struct that held one needed its own UnmarshalJSON. On the wire a closed type
// is therefore ONE flat struct with a "type" tag (Lifetime, TurnState,
// LoginState, Principal below). The domain has no JSON of its own: internal/api
// converts in both directions, and that conversion is the boundary where a
// request is checked (unknown "type", unknown permission, missing name ->
// ErrInvalid). Ids are plain strings here.
package api

import (
	"encoding/json"
	"time"
)

// ---- Envelope --------------------------------------------------------------------
//
// Every record is this object. `payload` depends on `type`.
//
//	{"id": 4812, "agent": "ag_12", "turn": "tu_31", "source": "server",
//	 "at": "2026-11-25T08:03:11.201Z", "type": "agent_changed", "payload": {…}}
//
//	agent    omitted on server-level records (logins, devices)
//	turn     omitted on records that belong to no turn
//	source   "server" | "adapter" | "derived"
//	pod_run, seq   only when source is "adapter"
//
// source "adapter": type is the adapter event type (step_start, tool_start,
// tool_end, step_end, context, note, turn_end) and payload is the adapter's
// line as proto/adapter defines it, without "type" and "turn_id", with blob
// objects rewritten to BlobRef.

type Record struct {
	ID      int64           `json:"id"`
	Agent   string          `json:"agent,omitempty"`
	Turn    string          `json:"turn,omitempty"`
	Source  string          `json:"source"`
	PodRun  string          `json:"pod_run,omitempty"`
	Seq     int64           `json:"seq,omitempty"`
	At      time.Time       `json:"at"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// ---- Principal on the wire -------------------------------------------------------
//
//	{"type": "user", "device": "dv_01"}   a human, through that device
//	{"type": "user"}                      the human as an addressee: Approval.Approver
//	{"type": "agent", "agent": "ag_12"}
//	{"type": "system"}                    the server itself
//
// Ids only, no names: a client resolves them with GetAgent (answers for
// deleted agents too) and ListDevices (lists revoked devices too). A client
// knows its own device id from Pair, which is how it renders "me".
//
// A Principal read from JSON is data. It never carries authority: only
// Authenticate makes a domain.Principal, and the zero domain.Principal is
// nobody.
type Principal struct {
	Type   string `json:"type"` // "user" | "agent" | "system"
	Device string `json:"device,omitempty"`
	Agent  string `json:"agent,omitempty"`
}

// ---- Closed types on the wire: one flat struct each ------------------------------
// Only the fields of the variant named by Type are set.

// Lifetime: {"type":"standing","pod":"always"|"on_demand"} | {"type":"one_task","task":"…"}
type Lifetime struct {
	Type string `json:"type"`
	Pod  string `json:"pod,omitempty"`
	Task string `json:"task,omitempty"`
}

// TurnState: {"type":"queued","reason":"pod_starting"|"login_not_ready"|"capacity"}
// | {"type":"running","started_at":"…"}
// | {"type":"done","outcome":"completed"|"aborted"|"failed","final_text":"…","error":"…","ended_at":"…"}
type TurnState struct {
	Type      string     `json:"type"`
	Reason    string     `json:"reason,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	Outcome   string     `json:"outcome,omitempty"`
	FinalText string     `json:"final_text,omitempty"`
	Error     string     `json:"error,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

// LoginState: {"type":"ready","valid_until":"…"} | {"type":"needs_human","why":"…"}
// | {"type":"cooling","until":"…"}
type LoginState struct {
	Type       string     `json:"type"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	Why        string     `json:"why,omitempty"`
	Until      *time.Time `json:"until,omitempty"`
}

// AgentConfig is an Agent as it is written into records.
type AgentConfig struct {
	ID           string     `json:"id"`
	Parent       *string    `json:"parent,omitempty"`
	Name         string      `json:"name"`
	Harness      string `json:"harness"`
	Model        string      `json:"model"`
	Instructions string      `json:"instructions"`
	Lifetime     Lifetime    `json:"lifetime"`
	Grants       Grants  `json:"grants"`
	Spawn        SpawnPolicy   `json:"spawn"`
}

type Grants struct {
	SecretRefs []string `json:"secret_refs"` // names only
	LoginGroup string   `json:"login_group,omitempty"`
}

type SpawnPolicy struct {
	Disposable string `json:"disposable"` // "no" | "approval" | "yes"
	Standing   string `json:"standing"`
}

// SpawnRequest is the request as asked, before defaults were filled in.
// Omitted fields were left to "the parent's".
type SpawnRequest struct {
	Parent       *string    `json:"parent,omitempty"`
	Name         string      `json:"name"`
	Harness      string `json:"harness,omitempty"`
	Model        string      `json:"model,omitempty"`
	Instructions string      `json:"instructions"`
	Lifetime     Lifetime    `json:"lifetime"`
	Grants       *Grants `json:"grants,omitempty"`
	Spawn        *SpawnPolicy  `json:"spawn,omitempty"`
}

// ---- Payloads of server records (source "server") ---------------------------------
// Record.agent is given in each comment; "-" means a server-level record.

// spawn_requested: an approval was opened. agent = the requester.
type SpawnRequestedPayload struct {
	Approval string  `json:"approval"`
	By       Principal   `json:"by"`      // always an agent
	ByTurn   string      `json:"by_turn"` // the request dies with this turn
	Approver Principal   `json:"approver"`
	Request  SpawnRequest `json:"request"`
}

// spawn_decided: the approval ended. agent = the requester.
type SpawnDecidedPayload struct {
	Approval string    `json:"approval"`
	State    string `json:"state"`            // "approved" | "denied" | "cancelled"
	By       Principal     `json:"by"`               // the approver, the human in its place, or system (cancelled)
	Reason   string        `json:"reason,omitempty"` // free text from the decider; for cancelled: "turn_ended" | "agent_deleted"
	Created  *string      `json:"created,omitempty"` // with "approved": the new agent
	Refused  string  `json:"refused,omitempty"` // approved, but the rules no longer allow it: nothing was created
}

// spawn_refused: a request the rules turned down at once. agent = the
// requester, or the parent when the human asked.
type SpawnRefusedPayload struct {
	By      Principal    `json:"by"`
	Request SpawnRequest  `json:"request"`
	Why     string `json:"why"`
	Detail  string       `json:"detail,omitempty"`
}

// agent_created. agent = the new agent.
type AgentCreatedPayload struct {
	By       Principal   `json:"by"` // the creator: human, or the requesting agent
	Agent    AgentConfig `json:"agent"`
	Approval *string `json:"approval,omitempty"` // when it went through an approval
}

// agent_changed. agent = the changed agent. Only the fields that changed are present.
type AgentChangedPayload struct {
	By           Principal `json:"by"`
	Model        *Change   `json:"model,omitempty"`
	Instructions *Change   `json:"instructions,omitempty"`
}

type Change struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// agent_deleted. agent = the deleted agent; one record per agent of the subtree.
type AgentDeletedPayload struct {
	By     Principal `json:"by"`             // system for "task_done"
	Reason string    `json:"reason"`         // "requested" | "task_done" | "parent_deleted"
	Root   *string  `json:"root,omitempty"` // with "parent_deleted": the agent the delete was asked for
}

// turn_input. agent = the receiver.
type TurnInputPayload struct {
	From         Principal `json:"from"`
	ParentTurn   *string   `json:"parent_turn,omitempty"` // when From is an agent
	Session      string `json:"session"`
	Input        string    `json:"input"`
}

// turn_state: written on every change. agent = the turn's agent.
type TurnStatePayload struct {
	State TurnState `json:"state"`
}

// turn_abort. agent = the turn's agent.
type TurnAbortPayload struct {
	By     Principal `json:"by"`
	Reason string    `json:"reason"` // "requested" | "agent_deleted"
}

// pod_started. agent = the pod's agent.
type PodStartedPayload struct {
	PodRun  string    `json:"pod_run"`
	Harness string `json:"harness"`
	Image   string      `json:"image"`
}

// pod_stopped. agent = the pod's agent.
type PodStoppedPayload struct {
	PodRun string   `json:"pod_run"`
	Reason string     `json:"reason"`       // "idle" | "evicted" | "restarted" | "deleted" | "crashed"
	By     *Principal `json:"by,omitempty"` // with "restarted" and "deleted"
}

// credential_sent. agent = the receiving agent. Never the credential.
type CredentialSentPayload struct {
	Login      string   `json:"login"`
	PodRun     string  `json:"pod_run"`
	ValidUntil time.Time `json:"valid_until"`
}

// login_added, login_deleted. agent = "-".
type LoginAddedPayload struct {
	Login   string     `json:"login"`
	Harness string `json:"harness"`
	Group   string      `json:"group"`
	By      Principal   `json:"by"`
}

type LoginDeletedPayload struct {
	Login string   `json:"login"`
	By    Principal `json:"by"`
}

// login_state. agent = "-".
type LoginStatePayload struct {
	Login   string     `json:"login"`
	Harness string `json:"harness"`
	Group   string      `json:"group"`
	State   LoginState  `json:"state"`
	// Cause: the turn whose "limited" or "auth_required" caused the change.
	// Absent when the keeper reported it.
	CauseAgent *string `json:"cause_agent,omitempty"`
	CauseTurn  *string  `json:"cause_turn,omitempty"`
}

// device_paired. agent = "-". Never the token or the code.
type DevicePairedPayload struct {
	Device string   `json:"device"`
	Name   string     `json:"name"`
	By     *Principal `json:"by,omitempty"` // who issued the code; absent for a `factoryd pair` code
}

// device_revoked. agent = "-".
type DeviceRevokedPayload struct {
	Device string  `json:"device"`
	By     Principal `json:"by"`
}

// ---- Payload of the derived record (source "derived") ------------------------------

// context_change. agent and turn = where the snapshot changed. Compared
// with the previous "context" of the same conversation (session); it comes
// right after that record, at the same time. A conversation's first
// "context" gets none (2026-11-30-agent-update-cli 3-4).
type ContextChange struct {
	SystemPromptChanged bool     `json:"system_prompt_changed"`
	ToolsAdded          []string `json:"tools_added,omitempty"`
	ToolsRemoved        []string `json:"tools_removed,omitempty"`
	ModelFrom           string   `json:"model_from,omitempty"` // both absent when the model is unchanged
	ModelTo             string   `json:"model_to,omitempty"`
}

// PayloadOf decodes a record's payload into the struct for its type. One
// switch, so a record type cannot be added without its payload type; a test in
// internal/api checks that the switch covers exactly the domain's record type
// constants. Adapter records return the raw object.
func PayloadOf(r Record) (any, error) { panic("not implemented") }
