// Package domain holds the core types and the pure rules of the agent server.
// Nothing here touches the database, Kubernetes, or the network.
//
// SKETCH (4th edition, after the adversarial review): types and signatures only.
// 5th edition adds client devices (rationale 4-7): Device, the device on the
// human Principal, server-level records, CanSeeRecord, turn_state.
// Bodies are not implemented. Every rule the review broke is stated here as a
// rule of one named function, so a test can be written against it.
package domain

import (
	"encoding/json"
	"time"
)

// ---- Identity ---------------------------------------------------------------

type (
	AgentID     string // "ag_…"
	SessionID   string // "se_…"
	TurnID      string // "tu_…"
	LoginID     string // "lg_…"
	ApprovalID  string // "ap_…"
	DeviceID    string // "dv_…"; one paired client: a CLI install, a desktop app, a phone
	PodRunID    string // one start of one pod; new on every restart
	HarnessName string // "pi", "claude-code", …
)

// Principal is who acts. Closed: the human, an agent, or the server itself.
// Build it only with the three constructors. The zero Principal is NOBODY and
// may do nothing (principalNone = 0), so a value that was never set cannot act
// as the human. It has no JSON methods: see sketch/records.go.
//
// The human always acts through a paired device, so records say which client
// sent a message or decided an approval. The one case without a device is the
// human as an addressee, Approval.Approver: UserPrincipal(""), "any device". (Later, multi-user: the device
// belongs to a user and the user id is read from it. Nothing else changes.)
type Principal struct {
	kind   principalKind
	agent  AgentID
	device DeviceID
}

type principalKind int

const (
	principalNone principalKind = iota
	principalUser
	principalAgent
	principalSystem
)

func UserPrincipal(device DeviceID) Principal {
	return Principal{kind: principalUser, device: device}
}
func AgentPrincipal(id AgentID) Principal { return Principal{kind: principalAgent, agent: id} }

// SystemPrincipal is the server acting on its own: the one turn of a OneTask
// agent's creation is sent by its creator, but an approval notice to a lead is
// sent by the system. (Later: scheduled runs.)
func SystemPrincipal() Principal { return Principal{kind: principalSystem} }

func (p Principal) Agent() (AgentID, bool) { return p.agent, p.kind == principalAgent }
func (p Principal) IsUser() bool           { return p.kind == principalUser }
func (p Principal) Device() (DeviceID, bool) { return p.device, p.kind == principalUser }

// Device is one paired client. Its token is stored hashed and shown once, at
// pairing. Revoking it ends that client and nothing else.
type Device struct {
	ID        DeviceID
	Name      string // chosen at pairing: "laptop cli", "phone"
	CreatedAt time.Time
	LastSeen  time.Time
	RevokedAt *time.Time
}

// ---- Agent ------------------------------------------------------------------

// Agent is the one unit of the server. There is no separate "task" type.
//
// One field, Lifetime, describes every kind of agent the user named:
//
//	main / lead           Standing{AlwaysOn}   pod always running
//	sub-agent             Standing{OnDemand}   kept; pod only while working
//	minted by a builder   Standing{either}     a new permanent agent
//	disposable            OneTask{task}        deleted when its task is done
type Agent struct {
	ID AgentID
	// Parent is the agent's place in the tree, nil for a root. It is not "who
	// created it": a human may create an agent under any parent. The creator is
	// in the agent_created record.
	Parent       *AgentID
	Name         string
	Harness      HarnessName // any harness registered in the chart values
	Model        string      // opaque to the server; sent to the adapter with every turn
	Instructions string      // sent to the adapter with every turn
	Lifetime     Lifetime
	Grants       Grants
	Spawn        SpawnPolicy
	CreatedAt    time.Time
	DeletedAt    *time.Time // deleted agents stay as a row so their audit records keep a name
}

// Lifetime is closed. "Disposable and always on" or "disposable without a
// task" cannot be written.
type Lifetime interface{ isLifetime() }

type (
	// Standing lives until someone deletes it.
	Standing struct{ Pod PodMode }
	// OneTask is created together with its task. The server sends Task as its
	// one and only turn and deletes the agent (pod, volume, subtree) as soon as
	// that turn is Done, whatever the outcome. No timer is involved. Nobody can
	// send it another turn (CanAct). Whatever must survive has to leave before
	// the turn ends: the final answer, a pushed branch, or blobs.
	OneTask struct{ Task string }
)

func (Standing) isLifetime() {}
func (OneTask) isLifetime()  {}

type PodMode string

const (
	AlwaysOn PodMode = "always"    // the pod runs for as long as the agent exists
	OnDemand PodMode = "on_demand" // the pod starts for a turn and is removed when idle (the agent stays)
)

// Grants is everything an agent's pod is allowed to hold.
// Invariant: Grants are a subset of the PARENT's, whoever creates the agent,
// the human included. A human who wants a stronger agent makes it a root.
type Grants struct {
	SecretRefs []string // names of labelled Kubernetes Secrets, injected as env
	LoginGroup string   // "" = no login; else it receives a credential from a Login of this group
}

// SpawnPolicy is what this agent may create on its own authority.
// Invariants, all enforced by DecideSpawn:
//   - a child's SpawnPolicy never exceeds its PARENT's (also when a human creates it);
//   - Standing <= Disposable: whoever may mint permanent agents freely can
//     already emulate a disposable (spawn, ask, delete), so the weaker
//     permission can never be the stricter one;
//   - a OneTask agent has Standing: Never (what it mints would die with it).
type SpawnPolicy struct {
	Disposable Permission // one-task helpers
	Standing   Permission // new permanent agents (builder bots)
}

// Permission is ordered: Never < WithApproval < Freely.
type Permission string

const (
	Never        Permission = "no"
	WithApproval Permission = "approval" // each one needs an approver (see Approver)
	Freely       Permission = "yes"
)

// SpawnRequest is what a human or an agent sends to create an agent.
type SpawnRequest struct {
	Parent       *AgentID
	Name         string
	Harness      HarnessName // "" = the parent's (a root must name one)
	Model        string      // "" = the parent's
	Instructions string
	Lifetime     Lifetime
	Grants       *Grants      // nil = the parent's (a root must give them)
	Spawn        *SpawnPolicy // nil = the parent's, capped by the invariants above
}

// World is what the creation rules look at.
type World struct {
	Tree         Tree
	Agents       map[AgentID]Agent
	Registered   map[HarnessName]bool
	AlwaysOnPods int // agents that are Standing{AlwaysOn} right now
	Limits       Limits
}

// DecideSpawn is the one place that holds the creation rules:
//   - a human may create roots and children anywhere; an agent only under itself;
//   - the harness must be registered (registration is human-only, in the chart
//     values: that is the gate for Claude Code and other user-built harnesses);
//   - Grants and SpawnPolicy obey the invariants above, checked against the
//     PARENT and, when an agent creates, also against the creator;
//   - Lifetime OneTask -> the creator's Spawn.Disposable applies,
//     Standing -> Spawn.Standing;
//   - Standing{AlwaysOn} is refused when AlwaysOnPods == Limits.MaxAlwaysOnPods.
//     That bounds how many there are; it does not promise a free slot at once
//     (Schedule rule 2);
//   - depth and child-count limits from Limits.
//
// It is called twice for a request that needs approval: when the request is
// made, and again at the moment of approval against the tree as it is then.
func DecideSpawn(by Principal, req SpawnRequest, w World) SpawnDecision {
	panic("not implemented")
}

// SpawnDecision is closed: create now, wait for an approver, or refuse.
type SpawnDecision interface{ isSpawnDecision() }

type (
	SpawnAllowed       struct{ Resolved Agent } // Grants and Spawn filled in
	SpawnNeedsApproval struct {
		Approver Principal
		Resolved Agent // what approval would create, as resolved now
	}
	SpawnRefused       struct {
		Why    RefuseReason
		Detail string // for a log line; clients show their own text per reason
	}
)

// RefuseReason is closed, so a client can say why in its own words.
type RefuseReason string

const (
	RefuseNotYourSubtree   RefuseReason = "not_your_subtree"   // an agent may create only under itself
	RefuseParentGone       RefuseReason = "parent_gone"        // parent missing or deleted
	RefuseParentIsOneTask  RefuseReason = "parent_is_one_task" // a disposable agent has no standing children
	RefuseUnknownHarness   RefuseReason = "unknown_harness"    // not registered in the chart values
	RefuseGrantsExceed     RefuseReason = "grants_exceed"      // a secret or login group the parent (or creator) lacks
	RefuseSpawnExceeds     RefuseReason = "spawn_exceeds"      // more creation rights than the parent, or Standing above Disposable
	RefuseNotPermitted     RefuseReason = "not_permitted"      // the creator's permission for this kind is "no"
	RefuseAlwaysOnLimit    RefuseReason = "always_on_limit"
	RefuseDepthLimit       RefuseReason = "depth_limit"
	RefuseChildrenLimit    RefuseReason = "children_limit"
	RefuseNameTaken        RefuseReason = "name_taken" // among the same parent's live children, or among roots
)

// There is no "invalid" reason. A malformed request never reaches DecideSpawn:
// internal/api rejects it with ErrInvalid while converting the wire request.
// What that conversion checks needs no World:
//   - name present; lifetime present and of a known kind (a task for one_task);
//     permissions are "no", "approval" or "yes";
//   - a root names its harness and its model;
//   - a child that names a harness names a model too (harness and model are
//     given together or left out together);
//   - a root without grants gets none; a root without spawn gets no/no.
// DecideSpawn may assume all of that.

func (SpawnAllowed) isSpawnDecision()       {}
func (SpawnNeedsApproval) isSpawnDecision() {}
func (SpawnRefused) isSpawnDecision()       {}

// Approver finds who must approve a request of the given kind from `by`:
// the nearest ancestor that is Standing and itself holds Freely for that kind;
// the human when there is none.
//
// Not "the direct parent": a bot that needs approval can create a child with
// the same permission, and would then be approving its own requests.
func Approver(by AgentID, kind Lifetime, w World) Principal { panic("not implemented") }

// Approval is a spawn waiting for an approver. On approve the server performs
// the original request as the requester; the approver never re-types it.
type Approval struct {
	ID        ApprovalID
	By        AgentID
	ByTurn    TurnID // the requester's running turn; the request lives only as long as it
	Approver  Principal
	Request   SpawnRequest
	State     ApprovalState
	CreatedAt time.Time
	Decision  *ApprovalDecision // nil while pending
}

// ApprovalDecision: who ended the request. By is the approver, the human who
// decided in its place, or SystemPrincipal for a cancellation.
type ApprovalDecision struct {
	By     Principal
	At     time.Time
	Reason string
}

// CanDecide: the named approver may decide, and so may the human, always
// (the human stands above every agent). Nobody else.
func CanDecide(by Principal, a Approval) bool { panic("not implemented") }

// Live: a pending approval may be decided only while the requester's turn
// runs. byTurn is the turn the server loaded for a.ByTurn; Live also checks
// that it is that turn and that it belongs to the requester. A dead approval
// is cancelled, never approved.
func (a Approval) Live(byTurn Turn) bool { panic("not implemented") }

// ApproveSpawn is what approving does: DecideSpawn again, as the requester,
// against the world as it is now. Allowed, or still "needs approval" with the
// decider being the approver it names now (or the human) -> SpawnAllowed.
// Anything else -> SpawnRefused; nothing is created and the reason goes into
// spawn_decided.
func ApproveSpawn(decider Principal, a Approval, w World) SpawnDecision { panic("not implemented") }

type ApprovalState string

const (
	ApprovalPending   ApprovalState = "pending"
	ApprovalApproved  ApprovalState = "approved"
	ApprovalDenied    ApprovalState = "denied"
	ApprovalCancelled ApprovalState = "cancelled" // ByTurn ended, or By or an ancestor was deleted
)

// Action is what a caller wants to do to an agent.
type Action int

const (
	ActRead   Action = iota // see config, turns, records
	ActSend                 // send a turn
	ActManage               // update, restart, abort, delete
)

// CanAct is the single authorization rule for every agent-scoped call.
//   - human: everything, except ActSend to a OneTask agent;
//   - agent: ActRead on itself and its descendants; ActSend and ActManage on
//     strict descendants only;
//   - nobody may ActSend to a OneTask agent: its one turn is created with it.
func CanAct(by Principal, target Agent, act Action, tree Tree) bool {
	panic("not implemented")
}

// Tree answers ancestry questions. Built from the agents table.
type Tree interface {
	Parent(AgentID) (AgentID, bool)
	IsDescendant(child, ancestor AgentID) bool
	Depth(AgentID) int
	Children(AgentID) []AgentID
}

type Limits struct {
	MaxDepth        int
	MaxChildren     int
	MaxRunningPods  int
	MaxAlwaysOnPods int           // must be < MaxRunningPods, so on-demand work always has room
	SleepAfterIdle  time.Duration // OnDemand pods are removed after this much idle time
}

// DeleteEffects is everything that must happen when an agent is deleted, so
// nothing is left behind. Applied in one transaction.
type DeleteEffects struct {
	Agents          []AgentID    // the agent and its whole subtree
	EndTurns        []TurnID     // their Queued and Running turns -> Done{Aborted}
	CancelApprovals []ApprovalID // pending requests made by them, or addressed to them
}

func OnDelete(root AgentID, w World, turns []Turn, approvals []Approval) DeleteEffects {
	panic("not implemented")
}

// ---- Conversation -----------------------------------------------------------

type Session struct {
	ID    SessionID
	Agent AgentID
	// Title is set once by the server when the session is created: the first
	// line of the first input, cut to 80 characters. There is no rename.
	Title     string
	CreatedAt time.Time
}

// SessionRef says which conversation a turn belongs to. Closed.
type SessionRef interface{ isSessionRef() }

type (
	CurrentSession struct{}              // the agent's most recent session; a new one if it has none
	NewSession     struct{}              // start a fresh conversation
	ThisSession    struct{ ID SessionID }
)

func (CurrentSession) isSessionRef() {}
func (NewSession) isSessionRef()     {}
func (ThisSession) isSessionRef()    {}

// Turn is one message to an agent and everything the agent does until it stops.
type Turn struct {
	ID         TurnID
	Session    SessionID
	Agent      AgentID
	From       Principal
	ParentTurn *TurnID // set when From is an agent: the caller's running turn
	Input      string
	State      TurnState
	CreatedAt  time.Time
}

// TurnState is a closed set.
type TurnState interface{ isTurnState() }

type (
	Queued  struct{ Reason WaitReason }
	Running struct{ StartedAt time.Time }
	Done    struct {
		Outcome   Outcome
		FinalText string
		Error     string
		EndedAt   time.Time
	}
)

func (Queued) isTurnState()  {}
func (Running) isTurnState() {}
func (Done) isTurnState()    {}

type Outcome string

const (
	Completed Outcome = "completed"
	Aborted   Outcome = "aborted"
	Failed    Outcome = "failed"
)

// WaitReason: why a turn is not running yet.
//
// Rule: a turn sent by an AGENT never waits for capacity or for a login. It
// fails at once with the reason, because its sender is usually blocked waiting
// for it while holding what it needs. Human and system turns wait.
type WaitReason string

const (
	WaitPod      WaitReason = "pod_starting"
	WaitLogin    WaitReason = "login_not_ready" // every login of the group is cooling or needs a human
	WaitCapacity WaitReason = "capacity"
)

// ---- Audit records and trajectory (Turn > Step > ToolCall) --------------------

// Event is one durable audit record. The events table is append-only and is
// the only stored history; Steps, ToolCalls and the timeline are projections.
type Event struct {
	ID     int64   // assigned by the server on insert; the reading order
	Agent  AgentID // "" for server-level records (logins, devices); see CanSeeRecord
	Turn   TurnID  // "" for agent-level records
	Source EventSource
	// PodRun and Seq are set on SourceAdapter records only. Together with Agent
	// they are the replay key: a runner numbers its records from 1 per pod run.
	// Server and derived records are written once by the server and never deduped.
	PodRun PodRunID
	Seq    int64
	// At is when it happened: stamped by the runner when the adapter emitted the
	// line (it travels with the spooled record), or by the server for its own.
	At      time.Time
	Type    string
	Payload json.RawMessage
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
	ServerSpawnRequested   = "spawn_requested"   // by whom, the request, who must approve
	ServerSpawnDecided     = "spawn_decided"     // approved, denied or cancelled; by whom; reason
	ServerAgentCreated     = "agent_created"     // by whom (creator), parent, full config
	ServerAgentChanged     = "agent_changed"     // by whom, before/after of name, model, instructions
	ServerAgentDeleted     = "agent_deleted"     // by whom, or "task done" for a OneTask agent
	ServerTurnInput        = "turn_input"        // from whom (and its turn), the input, the model and instructions sent with it
	ServerTurnAbort        = "turn_abort"        // by whom, or "agent deleted"
	ServerPodStarted       = "pod_started"       // image, pod run id
	ServerPodStopped       = "pod_stopped"       // idle, evicted, restarted, deleted, or crashed
	ServerCredentialSent   = "credential_sent"   // which login's credential went to which pod; never the credential
	ServerLoginStateChange = "login_state"       // ready, cooling until, needs a human
	// turn_state is written on EVERY change of a Turn's state: queued (with the
	// reason), running, done (with the outcome the server concluded, which may
	// differ from the adapter's own turn_end). Clients follow turns with this.
	ServerTurnState     = "turn_state"
	ServerDevicePaired  = "device_paired"  // device id and name; never the token or the code
	ServerDeviceRevoked = "device_revoked" // by which device
	ServerSpawnRefused  = "spawn_refused"  // a request the rules turned down at once: by whom, the request, why
	ServerLoginAdded    = "login_added"
	ServerLoginDeleted  = "login_deleted"
)

// The payload of every type above is fixed in sketch/records.go (proto/api).

// Rule: every state a client can show changes only together with a record.
// A client that follows the records (server.Service.Follow) therefore never
// has to poll. Agent status is the one computed value; it changes only on
// pod_started, pod_stopped and turn_state.

// CanSeeRecord is the one read rule for records, used by Follow, Audit and
// Stream alike: a record of an agent needs ActRead on that agent (a deleted
// agent stays readable by whoever could read it); a server-level record is
// for the human only.
func CanSeeRecord(by Principal, e Event, w World) bool { panic("not implemented") }

// Derived record types (SourceDerived).
const (
	DerivedContextChange = "context_change" // system prompt, tool set or model differs from the previous snapshot
)

// BlobRef stands in for large content (screenshots, files) inside an event
// payload. The bytes live in the server's blob directory, addressed by hash.
type BlobRef struct {
	Blob      string `json:"blob"` // sha256 hex
	MediaType string `json:"media_type"`
	Bytes     int64  `json:"bytes"`
}

type Step struct {
	Index     int
	StartedAt time.Time
	EndedAt   time.Time
	Text      string
	Reasoning string
	Model     string
	Usage     Usage
	ToolCalls []ToolCall
}

type ToolCall struct {
	ID        string
	ParentID  string // nested sub-tool call, "" at top level
	Name      string
	Args      json.RawMessage
	Result    json.RawMessage
	IsError   bool
	StartedAt time.Time
	EndedAt   time.Time
}

type Usage struct {
	Input, Output, CacheRead, CacheWrite int64
	CostUSD                              float64
}

// TurnItem is one row of a turn's detail view, in record order. Closed.
type TurnItem interface{ isTurnItem() }

type (
	StepItem struct{ Step Step }
	// RecordItem is everything that is not part of a step: turn_input,
	// turn_state, turn_abort, context_change, note, and the agent's own
	// pod_started / pod_stopped / credential_sent written while the turn was open.
	RecordItem struct{ Event Event }
)

func (StepItem) isTurnItem()   {}
func (RecordItem) isTurnItem() {}

// ProjectTurn folds records into the rows of one turn. `events` are the
// agent's records from the turn's first record to its last, the turn-less
// ones in between included. Pure; the UI and CLI read this.
func ProjectTurn(turn TurnID, events []Event) []TurnItem { panic("not implemented") }

// DiffContext compares two consecutive adapter "context" snapshots of a session
// and returns the derived record to append, or nil when nothing changed.
// Adapters send full snapshots, never diffs.
func DiffContext(prev, next json.RawMessage) *ContextChange { panic("not implemented") }

type ContextChange struct {
	SystemPromptChanged bool
	ToolsAdded          []string
	ToolsRemoved        []string
	ModelFrom, ModelTo  string // both "" when the model is unchanged
}

// Timeline is the per-turn time split: waiting for input, model time
// (step_start..step_end minus tools), tool time. Computed from Event.At.
type Timeline struct {
	Input, Model, Tools []Span
}

type Span struct{ From, To time.Time }

func ProjectTimeline(turn TurnID, events []Event) Timeline { panic("not implemented") }

// AgentStatus is computed, never stored (StatusOf). Moved here from server.go:
// it is a pure rule.
type AgentStatus string

const (
	Asleep   AgentStatus = "asleep"   // OnDemand without a pod, or deleted
	Starting AgentStatus = "starting" // should have a pod and is not connected yet: pod created, or an
	//                                   AlwaysOn agent still waiting for room (never "asleep")
	Idle     AgentStatus = "idle"     // pod up, no turn
	Working  AgentStatus = "working"  // turn running
	Waiting  AgentStatus = "waiting"  // turn queued; see the turn's WaitReason
)

// StatusOf also returns the current turn: the running one, else the oldest queued.
func StatusOf(a Agent, pod *PodInfo, turns []Turn) (AgentStatus, *Turn) { panic("not implemented") }

// DefaultCooling is how long a login cools when "limited" names no retry time.
const DefaultCooling = 5 * time.Minute

// ---- Logins (subscription credentials) ---------------------------------------

// Login is one subscription login. Its files live on a volume that exactly one
// pod ever mounts: the login's keeper pod. Agent pods never see that volume.
//
// The keeper runs the harness's own keeper command, which keeps the login
// fresh and prints a short-lived credential without the refresh token. The
// server passes that credential, as an opaque blob, to the agent pods of the
// group. So an agent can lose a token that expires soon, and nothing else, and
// no agent can write anything another agent's pod will read.
//
// A Login is therefore not a resource a pod holds: any number of pods may use
// one, and the server can move a running pod to another login of the group by
// sending it a different credential.
type Login struct {
	ID      LoginID
	Harness HarnessName
	Group   string
	State   LoginState
}

type LoginState interface{ isLoginState() }

type (
	LoginReady      struct{ ValidUntil time.Time } // the credential the keeper last published
	LoginNeedsHuman struct{ Why string }           // keeper says so; also the state of a new login
	LoginCooling    struct{ Until time.Time }      // an adapter reported "limited"
)

func (LoginReady) isLoginState()      {}
func (LoginNeedsHuman) isLoginState() {}
func (LoginCooling) isLoginState()    {}

// ---- Scheduling ---------------------------------------------------------------

type PodInfo struct {
	Run       PodRunID
	Connected bool      // its runner is connected to the server
	LastBusy  time.Time // end of its last turn; zero while a turn runs
	Login     *LoginID  // whose credential it holds now
}

// Snapshot is everything the scheduler looks at. Loaded in one transaction.
type Snapshot struct {
	Now       time.Time
	Agents    []Agent
	Turns     []Turn // Queued and Running only
	Approvals []Approval
	Logins    []Login
	Pods      map[AgentID]PodInfo
	Keepers   map[LoginID]bool // keeper pod is up
	Limits    Limits
}

// Plan is what should change. The server applies it; applying twice is harmless.
type Plan struct {
	StartPods       []AgentID
	StopPods        []AgentID // idle OnDemand pods: past SleepAfterIdle, or evicted to make room
	StartKeepers    []LoginID // every Login has a keeper pod
	// EndCooling: logins whose cooling time has passed. The server sets each to
	// LoginReady (when it holds a valid credential from the keeper) or to
	// LoginNeedsHuman, and writes login_state. Without this a cooling login
	// would stay cooling forever and its change would leave no record.
	EndCooling      []LoginID
	Deliver         map[AgentID]LoginID
	Dispatch        []TurnID
	Requeue         map[TurnID]WaitReason
	FailTurns       map[TurnID]string
	DeleteDone      []AgentID    // OneTask agents whose turn is Done
	CancelApprovals []ApprovalID // ByTurn is no longer Running
}

// Schedule is the whole dispatch policy as one pure function. Its rules:
//
//  1. Every Login without a keeper pod -> StartKeepers. Every LoginCooling
//     whose Until has passed -> EndCooling.
//  2. Every Standing{AlwaysOn} agent without a pod -> StartPods when there is
//     room, evicting the longest-idle OnDemand pod if needed; else it waits
//     for the next tick. Always-on pods obey MaxRunningPods like any other:
//     when every slot is held by a WORKING on-demand pod, a new always-on
//     agent has no pod until one finishes (found by review: two on-demand
//     pods at work, then an always-on agent is created). They are started
//     before queued turns.
//  3. A queued turn whose agent has no pod: start one if there is room; else
//     evict the longest-idle OnDemand pod and start; else the turn waits
//     (human, system) or fails (agent) with WaitCapacity.
//  4. A queued turn whose pod is connected: if the agent has a LoginGroup,
//     pick a LoginReady login of the group (keep the current one when it is
//     ready) -> Deliver; none ready -> wait (human, system) or fail (agent)
//     with WaitLogin. Then Dispatch.
//  5. An OnDemand pod idle past SleepAfterIdle -> StopPods. Runs before 2 and
//     3, so expired pods free their room before anything is evicted.
//  6. A OneTask agent whose turn is Done -> DeleteDone.
//  7. A pending Approval whose ByTurn is not Running -> CancelApprovals.
func Schedule(s Snapshot) Plan { panic("not implemented") }

// OnTurnEnd maps an adapter outcome to the turn's final state and login effect.
// "limited" marks the login cooling and "auth_required" marks it as needing a
// human; in both cases the turn goes back to Queued and rule 4 of Schedule
// either moves the pod to another login of the group or applies the
// wait-or-fail rule. They never reach the user as outcomes.
//
// held is the login whose credential the pod held for the turn (nil for an
// agent without a login group); at is the turn_end record's time. Without a
// held login, "limited" and "auth_required" fail the turn: there is nothing to
// move to. "limited" without a retry time cools the login for DefaultCooling.
func OnTurnEnd(t Turn, adapterOutcome string, detail TurnEndDetail, held *LoginID, at time.Time) (TurnState, *LoginChange) {
	panic("not implemented")
}

type TurnEndDetail struct {
	FinalText  string
	Error      string
	RetryAfter time.Duration
}

type LoginChange struct {
	Login LoginID
	To    LoginState
}
