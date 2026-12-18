// Package api holds the wire types of the public HTTP API: plain data with
// JSON tags, nothing else. It imports only the standard library and is what
// the CLI and any Go client import.
//
// Within /api/v1 fields are only ever added; a client ignores fields and
// record types it does not know.
//
// A closed type is ONE flat struct with a "type" tag (Principal below): Go
// cannot decode into an interface field. internal/domain has no JSON of its
// own; internal/api converts in both directions and checks requests there.
// Ids are plain strings here.
//
// This part has what pairing, devices and creating agents need (rationale
// 4-7, Shared 2026-11-26-spawn).
package api

import (
	"encoding/json"
	"time"
)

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
	Type   string `json:"type"` // PrincipalUser | PrincipalAgent | PrincipalSystem
	Device string `json:"device,omitempty"`
	Agent  string `json:"agent,omitempty"`
}

const (
	PrincipalUser   = "user"
	PrincipalAgent  = "agent"
	PrincipalSystem = "system"
)

// ---- Devices -----------------------------------------------------------------------

// Device is one paired client: a CLI install, a desktop app, a phone.
// ListDevices lists revoked devices too.
type Device struct {
	ID        string     `json:"id"`   // "dv_…"
	Name      string     `json:"name"` // chosen at pairing: "laptop cli", "phone"
	CreatedAt time.Time  `json:"created_at"`
	LastSeen  time.Time  `json:"last_seen"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// ---- Pairing and devices: requests and responses ------------------------------------
//
//	POST   /api/v1/pairings       Pairing           a code for the next device; a paired human only
//	POST   /api/v1/pair           PairRequest -> Paired   no token
//	GET    /api/v1/devices        DeviceList
//	DELETE /api/v1/devices/{id}   204               a device may revoke itself
//
// Every call but /pair sends "Authorization: Bearer <device token>". The token
// travels in that header only: never in a URL or a cookie.

// Pairing is shown once to the human who asked for it.
type Pairing struct {
	Code      string    `json:"code"` // "K7QD-2M9X"; case, dashes and spaces do not matter when typed
	ExpiresAt time.Time `json:"expires_at"`
	// Link is the server address and the code in one string, for a QR code:
	// "<public url>/#pair=K7QD-2M9X". Absent when the server has no public URL.
	Link string `json:"link,omitempty"`
}

// PairRequest trades a code for a device.
type PairRequest struct {
	Code string `json:"code"`
	Name string `json:"name"` // 1 to 64 characters: "laptop cli", "phone"
}

// Paired answers PairRequest. Token is shown here once and never again.
type Paired struct {
	Device Device `json:"device"`
	Token  string `json:"token"`
}

// DeviceList answers GET /api/v1/devices: every device, revoked ones too,
// oldest first.
type DeviceList struct {
	Devices []Device `json:"devices"`
}

// ---- Agents ------------------------------------------------------------------------
//
//	POST  /api/v1/agents        SpawnRequest -> Agent (201)   the human only, for now
//	GET   /api/v1/agents        AgentList                     live agents, oldest first, a page at a time
//	GET   /api/v1/agents/{id}   Agent                         a deleted one too
//	PATCH /api/v1/agents/{id}   AgentPatch -> Agent (200)     the human only, for now
//
// A refusal by the creation rules is 409 refused, with reason one of the
// RefuseReason values of internal/domain (name_taken, depth_limit, ...).
//
// The list comes a page at a time, as records do:
//
//	GET /api/v1/agents?after=ag_…&limit=N&name=…   -> AgentList
//
//	after  the agents after that one; absent = from the first. Any agent's
//	       id, a deleted one's too (it may be deleted while you read); the
//	       id of no agent is 400 invalid.
//	limit  1 to 500; absent = 100. A page also ends before the agent that
//	       would bring the answer over 1 MiB.
//	name   only the agents of exactly that name (several parents may each
//	       have one). A name an agent may have (SpawnRequest's name: UTF-8,
//	       1 to 64 characters, ...); another is 400 invalid.
//
// No parameter is the first page, not every agent. An agent live all
// through a read until End is in it once.
//
// A PATCH is one commit: the agent and its agent_changed record. It touches
// no turn: none is stopped, started again or put back in the queue. The
// model and the instructions travel with each "turn" message the server
// sends a pod (proto/adapter/SPEC.md, "turn"). The server's control loop
// reads them from the agent once per pass, with the running turns, and
// every "turn" message of that pass carries what it read. So the boundary
// is that read, not the message or its delivery:
//
//   - a pass that reads after the commit sends the new values; a turn still
//     queued at the commit runs with them;
//   - a pass that read before the commit may send a turn's message with
//     the old values after the commit. The next pass sends that turn again
//     with the new values. A runner that has already received the turn
//     ignores the repeat, and the turn runs to its end with the old values.
//     A message still waiting in the gateway's slot, not yet taken by the
//     connection's writer, may be replaced by the newer one, and then the
//     turn starts with the new values; one the writer has taken arrives
//     with the old values.
//
// What a turn really ran with is in its adapter "context" record.
//
// A PATCH that changes nothing (the same values) answers 200 with the agent
// and writes nothing, so a resend is safe. Refusals:
//
//	400 invalid     the body is not one JSON object; it names neither field;
//	                a field is not a string; model is empty; a field this
//	                server cannot change (see below)
//	403 forbidden   an agent's token
//	404 not_found   no such agent
//	409 refused     reason agent_deleted
//
// Unlike every other request body, a field this server does not know is
// refused here, not ignored. In a patch each field is an order to change
// something. A newer client that sends {"name": ...} to this server would
// otherwise get 200 and an agent that was not renamed. A field of Agent
// that cannot be changed (name, harness, ...) is named in the message; any
// other key is refused without naming it, as a message never repeats the
// request.

// Lifetime is closed: {"type":"standing","pod":"always"|"on_demand"} or
// {"type":"one_task","task":"..."}. A request may only ask for standing yet.
type Lifetime struct {
	Type string `json:"type"` // LifetimeStanding | LifetimeOneTask
	Pod  string `json:"pod,omitempty"`
	Task string `json:"task,omitempty"`
}

const (
	LifetimeStanding = "standing"
	LifetimeOneTask  = "one_task"
	PodAlways        = "always"
	PodOnDemand      = "on_demand"
)

// Grants is what an agent's pod may hold.
type Grants struct {
	SecretRefs []string `json:"secret_refs"` // names only; [] for none, never null
	LoginGroup string   `json:"login_group,omitempty"`
}

// SpawnPolicy is what an agent may create on its own: "no", "approval" or
// "yes" each.
type SpawnPolicy struct {
	Disposable string `json:"disposable"`
	Standing   string `json:"standing"`
}

// AgentConfig is an agent as records carry it.
type AgentConfig struct {
	ID           string      `json:"id"`               // "ag_..."
	Parent       *string     `json:"parent,omitempty"` // absent = a root
	Name         string      `json:"name"`
	Harness      string      `json:"harness"`
	Model        string      `json:"model"`
	Instructions string      `json:"instructions"`
	Lifetime     Lifetime    `json:"lifetime"`
	Grants       Grants      `json:"grants"`
	Spawn        SpawnPolicy `json:"spawn"`
}

// AgentIDPrefix starts every agent id the server makes.
// A client tells an id from a name by it (cmd/factory resolveAgent): an
// agent whose name starts with it is named there by its id.
const AgentIDPrefix = "ag_"

// Agent answers POST /agents and GET /agents/{id}, and is each item of GET
// /agents: the config, flat, and its times. Its state (status, children,
// current turn) is added to this same object with turns.
type Agent struct {
	ID           string      `json:"id"`
	Parent       *string     `json:"parent,omitempty"`
	Name         string      `json:"name"`
	Harness      string      `json:"harness"`
	Model        string      `json:"model"`
	Instructions string      `json:"instructions"`
	Lifetime     Lifetime    `json:"lifetime"`
	Grants       Grants      `json:"grants"`
	Spawn        SpawnPolicy `json:"spawn"`
	CreatedAt    time.Time   `json:"created_at"`
	DeletedAt    *time.Time  `json:"deleted_at,omitempty"`
}

// AgentList answers GET /api/v1/agents: a page of the live agents, oldest
// first (created, then id).
type AgentList struct {
	Agents []Agent `json:"agents"` // [] for none
	// After is the after this page was read from, as asked ("" for the
	// first page): a reader takes a page only for the cursor it sent.
	After string `json:"after"`
	// Name is the name filter this page was read with, as asked ("" for
	// none): an empty page has no agent to tell it by.
	Name string `json:"name"`
	// Next is the after of the next page: the last agent's id, or the
	// after asked when the page is empty ("" for none).
	Next string `json:"next"`
	// End is true when no live agent came after this page when it was
	// read. A reader that wants all of them asks again until End.
	End bool `json:"end"`
}

// SpawnRequest is the body of POST /api/v1/agents, and the request as asked
// in spawn_refused. Without parent it makes a root, which names its harness
// and model; a child names both or neither (then it runs its parent's).
// Without grants a root gets none and a child its parent's; without spawn a
// root gets no/no and a child its parent's.
type SpawnRequest struct {
	Parent       *string      `json:"parent,omitempty"`
	Name         string       `json:"name"` // 1 to 64 characters, no control characters; unique among live siblings
	Harness      string       `json:"harness,omitempty"`
	Model        string       `json:"model,omitempty"`
	Instructions string       `json:"instructions"`
	Lifetime     Lifetime     `json:"lifetime"`
	Grants       *Grants      `json:"grants,omitempty"`
	Spawn        *SpawnPolicy `json:"spawn,omitempty"`
}

// AgentPatch is the body of PATCH /api/v1/agents/{id}. A field left out
// stays as it is.
type AgentPatch struct {
	Model        *string `json:"model,omitempty"`        // not empty; the server does not know what the name means
	Instructions *string `json:"instructions,omitempty"` // "" = none
}

// ---- Turns -------------------------------------------------------------------------
//
//	POST /api/v1/agents/{id}/turns   SendRequest -> Turn   201 new, 200 a repeat of the key
//	GET  /api/v1/turns/{id}          Turn
//
// The human only, for now. A Send returns at once; the turn waits queued
// until the agent's pod runs it. Refusals: no such agent, or a session
// that is not the agent's, 404; 409 refused with reason agent_deleted,
// one_task_target, or key_reused (the key was used for another agent or
// another input).

// SessionRef is closed: {"type":"current"} (the agent's newest
// conversation, a new one if it has none), {"type":"new"}, or
// {"type":"this","id":"se_…"}.
type SessionRef struct {
	Type string `json:"type"` // SessionCurrent | SessionNew | SessionThis
	ID   string `json:"id,omitempty"`
}

const (
	SessionCurrent = "current"
	SessionNew     = "new"
	SessionThis    = "this"
)

// SendRequest is the body of POST /api/v1/agents/{id}/turns.
type SendRequest struct {
	Session *SessionRef `json:"session,omitempty"` // absent = current
	Input   string      `json:"input"`             // not empty; taken as it is
	// Key, when set, makes a resend safe: the same key from the same device
	// answers with the turn it made, in its own session and its state now;
	// Session is then checked for shape only, not looked up. Like an id:
	// ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$
	Key   string `json:"key,omitempty"`
	Async bool   `json:"async,omitempty"`
}

// ReportRequest is the body of POST /api/v1/report (upward async escalation).
type ReportRequest struct {
	Session *SessionRef `json:"session,omitempty"`
	Input   string      `json:"input"`
	Key     string      `json:"key,omitempty"`
}

// TurnState is closed:
//
//	{"type":"queued","reason":""|"pod_starting"|"login_not_ready"|"capacity"}
//	{"type":"running","started_at":"…"}
//	{"type":"done","outcome":"completed"|"aborted"|"failed","final_text":"…","error":"…","ended_at":"…"}
//
// A queued turn always carries reason; "" is a reason (not looked at yet).
// A done turn always carries final_text and error, "" when there is none.
type TurnState struct {
	Type      string     `json:"type"` // TurnQueued | TurnRunning | TurnDone
	Reason    *string    `json:"reason,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	Outcome   string     `json:"outcome,omitempty"`
	FinalText *string    `json:"final_text,omitempty"`
	Error     *string    `json:"error,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

const (
	TurnQueued  = "queued"
	TurnRunning = "running"
	TurnDone    = "done"
)

// The outcomes of a done turn.
const (
	OutcomeCompleted = "completed"
	OutcomeAborted   = "aborted"
	OutcomeFailed    = "failed"
)

// Turn is one message to an agent and everything the agent does until it
// stops.
type Turn struct {
	ID         string    `json:"id"` // "tu_…"
	Session    string    `json:"session"`
	Agent      string    `json:"agent"`
	From       Principal `json:"from"`
	ParentTurn *string   `json:"parent_turn,omitempty"` // when from is an agent: its running turn
	Async      bool      `json:"async,omitempty"`
	Input      string    `json:"input"`
	State      TurnState `json:"state"`
	CreatedAt  time.Time `json:"created_at"`
}

// ---- Records and streams -------------------------------------------------------------
//
//	GET /api/v1/turns/{id}/stream   the records of one turn, from the first
//	GET /api/v1/follow              every record the caller may see, from now; ?types=a,b
//
// Both are SSE (text/event-stream), the human only for now. Each record is
//
//	event: record
//	id: 124
//	data: {"id":124,"agent":"ag_…","turn":"tu_…","source":"server","at":"…","type":"turn_state","payload":{…}}
//
// with data on one line. Sent again with Last-Event-ID, a stream goes on
// after that record. A line starting ":" is a keepalive. Other event names
// may be added later (deltas, without an id): a client skips the ones it
// does not know. A turn's stream ends once the turn is done and every record
// is sent; a client that did not get turn_state done before it ended comes
// back with Last-Event-ID.

// Record is one stored record.
type Record struct {
	ID      int64           `json:"id"`
	Agent   string          `json:"agent,omitempty"` // absent = a server-level record
	Turn    string          `json:"turn,omitempty"`
	Source  string          `json:"source"` // "server" | "adapter" | "derived"
	PodRun  string          `json:"pod_run,omitempty"`
	Seq     int64           `json:"seq,omitempty"`
	At      time.Time       `json:"at"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// MaxRecordBytes is the most one Record takes, as JSON, in an answer of this
// API. An answer of GET /records is one record, or several that together are
// far below this, so a reader that takes MaxRecordBytes + 1 MiB per answer
// reads every page.
//
// It is a promise of the server, not something a client works out. The
// largest record is an adapter line (proto/adapter MaxLineBytes) of U+2028,
// which JSON writes as six bytes for three; the server's JSON does not
// escape for HTML, and a context_change carries a bounded summary. The
// gateway's TestTheLargestRecordFitsMaxRecordBytes holds the server to it.
// The value may go down in a later version, never up.
const MaxRecordBytes = 33 << 20

// MaxTurnBytes is the most one Turn takes, as JSON, in an answer of this
// API (POST /agents/{id}/turns, GET /turns/{id}, abort). A client reads a
// Turn answer up to this; other answers are far smaller. A done state
// holds the final text and the error of one adapter line, which its
// turn_state record holds too (MaxRecordBytes); the input is a request body
// of at most 64 KiB, which JSON writes at most six times over (a control
// character is \u0001). internal/api's TestTheLargestInputFitsMaxTurnBytes
// and the gateway's TestTheLargestTurnFitsMaxTurnBytes hold the server to
// it. The value may go down in a later version, never up.
const MaxTurnBytes = MaxRecordBytes + 1<<20

// Reading records back, with an end, where /follow has none:
//
//	GET /api/v1/records?agent=ag_…&subtree=true&types=a,b&after=N&limit=N   -> RecordPage
//
// The human only, for now.
//
//	agent     absent = every record the caller may see, the ones of no agent
//	          too (devices); set = that agent's only. 404 for an agent that
//	          never existed.
//	subtree   true: the agent and every agent below it; only with agent.
//	          false is the same as absent.
//	types     as /follow: up to 32 record types, comma separated.
//	after     read the records with an id above it; absent = from the first.
//	before    read the records with an id below it, NEWEST FIRST; 0 = from
//	          the newest. Not together with after (400 invalid). Same limit,
//	          same 1 MiB, same bounded span of ids as after. Records added
//	          later have higher ids and do not come this way: /follow has
//	          them, or a new read from before=0. A server older than
//	          before ignores it: a client reading down stops on a page
//	          whose ids do not go down below its before, whose next is not
//	          from 1 to below its before, or whose end is not next == 1.
//	limit     1 to 500; absent = 100. A page also ends before the record
//	          that would bring its payloads over 1 MiB; a record larger than
//	          that is a page alone.
//
// Records come oldest first, unless before is given. With agent, a page looks at no record newer
// than the agents it read: an agent made below during the read has its
// records come on reading again from next.

// RecordPage answers GET /api/v1/records.
type RecordPage struct {
	Records []Record `json:"records"` // in id order (with before: highest id first); [] for none
	// Next is the id to pass as after for the next page. It may move on
	// while Records is empty: a read with types or agent looks at a bounded
	// span of ids each time.
	//
	// With before: the id to pass as before for the next, older page. It is
	// never below 1: 0 would mean "from the newest" again.
	Next int64 `json:"next"`
	// End is true once every record that existed when this read began has
	// been looked at. A reader that wants "all of it" asks again until End.
	// With before: no id below Next is left to look at (Next is 1).
	End bool `json:"end"`
}

type RecordSearchHit struct {
	Record  Record `json:"record"`
	Snippet string `json:"snippet"`
}

type RecordSearchPage struct {
	Hits []RecordSearchHit `json:"hits"`
}

type HandoffTurn struct {
	TurnID    string   `json:"turn_id"`
	Input     string   `json:"input,omitempty"`
	Outcome   string   `json:"outcome,omitempty"`
	FinalText string   `json:"final_text,omitempty"`
	Error     string   `json:"error,omitempty"`
	Tools     []string `json:"tools,omitempty"`
}

type SessionHandoff struct {
	Agent     string        `json:"agent"`
	Session   string        `json:"session,omitempty"`
	Turns     int           `json:"turns"`
	Completed int           `json:"completed"`
	Failed    int           `json:"failed"`
	Aborted   int           `json:"aborted"`
	Items     []HandoffTurn `json:"items"`
	Summary   string        `json:"summary"`
}

// ---- Record payloads ---------------------------------------------------------------

// Server record types this part writes. Their payloads follow.
const (
	RecordDevicePaired  = "device_paired"
	RecordDeviceRevoked = "device_revoked"
	RecordPodStarted    = "pod_started"
	RecordPodStopped    = "pod_stopped"
	RecordAgentCreated  = "agent_created"
	RecordAgentChanged  = "agent_changed"
	RecordSpawnRefused  = "spawn_refused"
	RecordTurnInput     = "turn_input"
	RecordTurnState     = "turn_state"
	RecordTurnAbort     = "turn_abort"
)

// RecordContextChange is the one record type with source "derived".
const RecordContextChange = "context_change"

// TurnInputPayload is the payload of turn_input, written when a turn is
// made. The record's agent and turn are the turn's. The model and the
// instructions the turn ran with are not here: they are read when the turn
// is sent to the pod, and the adapter's context record has them.
type TurnInputPayload struct {
	From       Principal `json:"from"`
	ParentTurn *string   `json:"parent_turn,omitempty"`
	Async      bool      `json:"async,omitempty"`
	Report     bool      `json:"report,omitempty"`
	Session    string    `json:"session"`
	Input      string    `json:"input"`
}

// TurnStatePayload is the payload of turn_state, written on every change of
// a turn's state, the first one included. The record's agent and turn are
// the turn's; its time is the server's clock.
type TurnStatePayload struct {
	State TurnState `json:"state"`
}

// TurnAbortPayload is the payload of turn_abort: someone asked a turn to
// end. The record's agent and turn are the turn's. A Queued turn's
// turn_state done (aborted) follows in the same commit. A Running turn's
// follows when it ends; its outcome is set by what ends it, not by the
// abort (openapi.yaml, abortTurn).
type TurnAbortPayload struct {
	By     Principal `json:"by"`
	Reason string    `json:"reason"` // "requested"
}

// AgentCreatedPayload is the payload of agent_created. The record's agent is
// the new agent.
type AgentCreatedPayload struct {
	By    Principal   `json:"by"`
	Agent AgentConfig `json:"agent"`
}

// AgentChangedPayload is the payload of agent_changed: a PATCH that changed
// something. The record's agent is the changed agent; it has no turn. Only
// the fields that changed are present, and at least one is.
type AgentChangedPayload struct {
	By           Principal `json:"by"`
	Model        *Change   `json:"model,omitempty"`
	Instructions *Change   `json:"instructions,omitempty"`
}

// Change is a value before and after, both in full.
type Change struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// ContextChangePayload is the payload of context_change, the one record with
// source "derived": the server computed it from two adapter "context"
// records, and it is as true as they are.
//
// It follows, as the next record, the adapter "context" record that differs
// from the one before it in the same conversation (session), and carries
// that record's agent, turn and time. A conversation's first "context" has
// nothing before it and gets none. A "context" equal to the one before gets
// none.
//
// It compares three things the harness reported, and nothing else: the
// model string, the system_prompt string, and the set of tool names (the
// "name" of each tool that is an object with a string "name"). It says
// neither why they differ nor whether a change of the agent's settings
// (agent_changed, source "server") took effect: a setting the harness does
// not report, or reports one turn and leaves out the next, may show as a
// change or not at all; a tool whose description or parameters change under
// the same name shows as none; and a conversation's first turn has nothing
// to compare with.
//
// It is a line to read, not a copy: the server lists tool names up to a
// size it chooses and counts the rest (tools_added_omitted,
// tools_removed_omitted), and leaves out model names it finds too long
// (model_omitted). Whether anything changed is decided on the whole
// difference, so a record may list nothing and only count. Where an
// omitted field is present, the line is partial; the two "context" records
// have all of it.
type ContextChangePayload struct {
	SystemPromptChanged bool     `json:"system_prompt_changed"`
	ToolsAdded          []string `json:"tools_added,omitempty"`   // names, sorted
	ToolsRemoved        []string `json:"tools_removed,omitempty"` // names, sorted
	ModelFrom           string   `json:"model_from,omitempty"`    // both absent when the model is the same
	ModelTo             string   `json:"model_to,omitempty"`
	// What this record leaves out; the two "context" records have all of it.
	ToolsAddedOmitted   int  `json:"tools_added_omitted,omitempty"`   // added names not in tools_added
	ToolsRemovedOmitted int  `json:"tools_removed_omitted,omitempty"` // removed names not in tools_removed
	ModelOmitted        bool `json:"model_omitted,omitempty"`         // the model changed; its names are too long to repeat here
	// The two "context" records compared, by id: ContextTo is the one this
	// record follows, ContextFrom the one before it in the same
	// conversation (it may be of the same turn). Absent in a record from
	// before they were written. Read one with GET /records?after=<id-1>&limit=1.
	ContextFrom int64 `json:"context_from,omitempty"`
	ContextTo   int64 `json:"context_to,omitempty"`
}

// SpawnRefusedPayload is the payload of spawn_refused: a request the creation
// rules turned down. The record's agent is the parent named, if it exists;
// none for a root.
type SpawnRefusedPayload struct {
	By      Principal    `json:"by"`
	Request SpawnRequest `json:"request"`
	Why     string       `json:"why"` // a refuse reason
	Detail  string       `json:"detail,omitempty"`
}

// DevicePairedPayload is the payload of device_paired. The record has no
// agent. Never the token or the code.
type DevicePairedPayload struct {
	Device string     `json:"device"`
	Name   string     `json:"name"`
	By     *Principal `json:"by,omitempty"` // who issued the code; absent for a `factoryd pair` code
}

// DeviceRevokedPayload is the payload of device_revoked. The record has no
// agent.
type DeviceRevokedPayload struct {
	Device string    `json:"device"`
	By     Principal `json:"by"`
}

// PodStartedPayload is the payload of pod_started. The record's agent is the
// pod's agent. Never the pod token.
type PodStartedPayload struct {
	PodRun  string `json:"pod_run"`
	Harness string `json:"harness"`
	Image   string `json:"image"` // "" for a runner started by hand
}

// PodStoppedPayload is the payload of pod_stopped: a pod run ended. The
// record's agent is the pod's agent. Reason is why: "crashed" (its runner
// was gone too long), "abort_grace" (an aborted turn did not end in time),
// "turn_mismatch" (its runner sent a record of a turn that is not running),
// "replaced" (`factoryd pod-run` started the agent's next run),
// "bad_message" (its runner sent a message that can never be stored),
// "not_delivered" (`factoryd pod-run` could not hand out its token). A
// server that starts and stops the agents' pods itself also writes "idle"
// (an on_demand pod had no turn for sleepAfterIdle), "evicted" (an on_demand
// pod, idle or waiting for a login, made room for another), "agent_done"
// (the pod of a finished one-task agent, or of an agent below it),
// "start_failed" (the run was made but its pod could not be), "pod_gone"
// (its pod is gone or being deleted) and "pod_exited" (its pod's container
// ended). Reasons are only ever added.
type PodStoppedPayload struct {
	PodRun string `json:"pod_run"`
	Reason string `json:"reason"`
}

// ---- Watches and Sealed Eval -------------------------------------------------------

const WatchIDPrefix = "wa_"

const (
	WatchIdle       = "idle"
	WatchChecking   = "checking"
	WatchEvaluating = "evaluating"
	WatchTripped    = "tripped"
	WatchPaused     = "paused"
)

type CreateWatchRequest struct {
	Agent           string `json:"agent"`
	CheckPrompt     string `json:"check_prompt"`
	EvalCommand     string `json:"eval_command"`
	EvalHarness     string `json:"eval_harness,omitempty"`
	EvalModel       string `json:"eval_model,omitempty"`
	IntervalS       int64  `json:"interval_s"`
	MaxRepeatErrors int    `json:"max_repeat_errors,omitempty"`
	Paused          bool   `json:"paused,omitempty"`
}

type Watch struct {
	ID                string     `json:"id"`
	Agent             string     `json:"agent"`
	CheckPrompt       string     `json:"check_prompt"`
	EvalCommand       string     `json:"eval_command"`
	EvalHarness       string     `json:"eval_harness"`
	EvalModel         string     `json:"eval_model"`
	IntervalS         int64      `json:"interval_s"`
	MaxRepeatErrors   int        `json:"max_repeat_errors"`
	State             string     `json:"state"`
	ActiveTurn        *string    `json:"active_turn,omitempty"`
	EvalAgent         *string    `json:"eval_agent,omitempty"`
	EvalTurn          *string    `json:"eval_turn,omitempty"`
	LastErrorHash     string     `json:"last_error_hash,omitempty"`
	LastErrorSummary  string     `json:"last_error_summary,omitempty"`
	ConsecutiveErrors int        `json:"consecutive_errors"`
	TripCount         int        `json:"trip_count"`
	LastCheckAt       *time.Time `json:"last_check_at,omitempty"`
	NextCheckAt       time.Time  `json:"next_check_at"`
	TrippedAt         *time.Time `json:"tripped_at,omitempty"`
	EscalationTurn    *string    `json:"escalation_turn,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type WatchList struct {
	Watches []Watch `json:"watches"`
}

const (
	RecordAgentDeleted     = "agent_deleted"
	RecordWatchCreated     = "watch_created"
	RecordWatchEvalStarted = "watch_eval_started"
	RecordWatchPassed      = "watch_passed"
	RecordWatchFailed      = "watch_failed"
	RecordWatchTripped     = "watch_tripped"
	RecordWatchReset       = "watch_reset"
	RecordWatchPaused      = "watch_paused"
)

type AgentDeletedPayload struct {
	By     Principal `json:"by"`
	Reason string    `json:"reason"`
	Root   *string   `json:"root,omitempty"`
}

type WatchCreatedPayload struct {
	By    Principal `json:"by"`
	Watch Watch     `json:"watch"`
}

type WatchEvalStartedPayload struct {
	Watch      string `json:"watch"`
	EvalAgent  string `json:"eval_agent"`
	EvalTurn   string `json:"eval_turn"`
	WorkerTurn string `json:"worker_turn"`
}

type WatchOutcomePayload struct {
	Watch             string `json:"watch"`
	EvalTurn          string `json:"eval_turn,omitempty"`
	ConsecutiveErrors int    `json:"consecutive_errors"`
	ErrorHash         string `json:"error_hash,omitempty"`
	ErrorSummary      string `json:"error_summary,omitempty"`
}

type WatchTrippedPayload struct {
	Watch             string `json:"watch"`
	ErrorHash         string `json:"error_hash"`
	ErrorSummary      string `json:"error_summary"`
	ConsecutiveErrors int    `json:"consecutive_errors"`
	EscalationTurn    string `json:"escalation_turn,omitempty"`
}

type WatchStatePayload struct {
	By    Principal `json:"by"`
	Watch string    `json:"watch"`
	State string    `json:"state"`
}

// ---- Logins and Keeper Credentials -------------------------------------------------

const LoginIDPrefix = "lg_"

const (
	LoginReady      = "ready"
	LoginNeedsHuman = "needs_human"
	LoginCooling    = "cooling"
)

type CreateLoginRequest struct {
	Harness string `json:"harness"`
	Group   string `json:"group"`
}

type SetCredentialRequest struct {
	Credential json.RawMessage `json:"credential"`
	ValidUntil time.Time       `json:"valid_until"`
}

type LoginState struct {
	Type       string     `json:"type"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	Until      *time.Time `json:"until,omitempty"`
	Why        string     `json:"why,omitempty"`
}

type Login struct {
	ID        string     `json:"id"`
	Harness   string     `json:"harness"`
	Group     string     `json:"group"`
	State     LoginState `json:"state"`
	CreatedAt time.Time  `json:"created_at"`
}

type LoginList struct {
	Logins []Login `json:"logins"`
}

const (
	RecordLoginAdded     = "login_added"
	RecordLoginDeleted   = "login_deleted"
	RecordLoginState     = "login_state"
	RecordCredentialSent = "credential_sent"
)

type LoginAddedPayload struct {
	Login   string    `json:"login"`
	Harness string    `json:"harness"`
	Group   string    `json:"group"`
	By      Principal `json:"by"`
}

type LoginDeletedPayload struct {
	Login string    `json:"login"`
	By    Principal `json:"by"`
}

type LoginStatePayload struct {
	Login      string     `json:"login"`
	Harness    string     `json:"harness"`
	Group      string     `json:"group"`
	State      LoginState `json:"state"`
	CauseAgent *string    `json:"cause_agent,omitempty"`
	CauseTurn  *string    `json:"cause_turn,omitempty"`
}

type CredentialSentPayload struct {
	Login      string    `json:"login"`
	PodRun     string    `json:"pod_run"`
	ValidUntil time.Time `json:"valid_until"`
}

// ---- Errors ------------------------------------------------------------------------

// ErrorResponse is the body of every failed call:
//
//	{"error": {"code": "…", "message": "…", "reason": "…", "retry_after_s": 30}}
type ErrorResponse struct {
	Error Error `json:"error"`
}

// Error: code is closed (ErrorCode). message is English, for logs; a client
// shows its own text per code. reason is set with ErrRefused, always and
// never empty (a refuse reason, or "agent_deleted", "one_task_target",
// "key_reused" for a Send); retry_after_s with
// ErrPairingLocked: the time left, rounded UP to whole seconds, so it is
// always at least 1 and never omitted.
type Error struct {
	Code        ErrorCode `json:"code"`
	Message     string    `json:"message"`
	Reason      string    `json:"reason,omitempty"`
	RetryAfterS int64     `json:"retry_after_s,omitempty"`
}

// ErrorCode is the closed list of error codes.
type ErrorCode string

const (
	ErrUnauthenticated ErrorCode = "unauthenticated" // no token, unknown or revoked: back to the connect screen
	ErrForbidden       ErrorCode = "forbidden"       // the rules say this principal may not
	ErrNotFound        ErrorCode = "not_found"
	ErrInvalid         ErrorCode = "invalid" // malformed request; message names the field
	ErrRefused         ErrorCode = "refused" // a rule turned it down; see reason
	// ErrPairingCode: the code is wrong, expired or already used. Not told
	// apart, on purpose: the server keeps only hashes of live codes, and a
	// guesser learns nothing.
	ErrPairingCode   ErrorCode = "pairing_code_invalid"
	ErrPairingLocked ErrorCode = "pairing_locked" // too many wrong codes server-wide
	ErrUnavailable   ErrorCode = "unavailable"    // starting or shutting down; try again
)

// ErrorCodes returns every ErrorCode, in a new slice.
func ErrorCodes() []ErrorCode {
	return []ErrorCode{
		ErrUnauthenticated, ErrForbidden, ErrNotFound, ErrInvalid, ErrRefused,
		ErrPairingCode, ErrPairingLocked, ErrUnavailable,
	}
}
