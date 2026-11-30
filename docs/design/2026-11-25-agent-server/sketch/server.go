// Server-side module signatures: config from the chart, API service, store,
// runner gateway, compute (Kubernetes). One process: `factoryd`.
//
// SKETCH (4th edition): signatures only.
// 5th edition adds what client apps need (rationale 4-7): pairing and devices,
// Follow, ListTurns, ListLogins, an idempotency key on Send, PublicURL; and
// what the screens asked for: GetAgent, AgentView.Current, SpawnOptions,
// TurnDetail, LoginView, DeleteLogin, a wider AuditQuery.
package server

import (
	"context"
	"encoding/json"
	"io"
	"time"

	corev1 "k8s.io/api/core/v1"

	"factory/internal/domain"
	"factory/internal/runnerwire"
)

// ---- Config: what the Helm chart values own ------------------------------------

// Harness is the whole registration surface of a plugin: five fields.
// Harnesses are registered in ONE place: the Helm chart values (`harnesses:`).
// There is no API, CLI or table to add or store one. Agents may spawn any
// registered harness, so adding one to the values is the human's consent to
// its image, egress and login use. Users never write pod specs; BuildPod
// derives the pod from this.
type Harness struct {
	Name    domain.HarnessName `yaml:"name"`
	Image   string             `yaml:"image"`
	Adapter []string           `yaml:"adapter"` // command that speaks the adapter protocol
	Login   *HarnessLogin      `yaml:"login"`   // nil = env secrets only
	Egress  []string           `yaml:"egress"`  // FQDNs the harness may reach; "*" = public internet
}

// HarnessLogin describes a subscription login. See domain.Login for why agent
// pods get a credential and never the login files.
type HarnessLogin struct {
	// VolumePath: where the login volume is mounted. Only in the keeper pod.
	VolumePath string `yaml:"volumePath"`
	// Command: what the human runs inside the keeper pod to log in, e.g. ["pi"].
	Command []string `yaml:"command"`
	// Keeper: long-running command in the keeper pod. It keeps the login fresh
	// and prints the pod-facing credential (adapter.KeeperLine) whenever it changes.
	Keeper []string `yaml:"keeper"`
	// DeliverTo: file path inside AGENT pods where the runner writes the current
	// credential (mode 0600, replaced atomically). The adapter reads it.
	DeliverTo string `yaml:"deliverTo"`
}

// Config is everything a human sets at install time. Nothing in here is
// editable through the API: the chart values own it.
type Config struct {
	Harnesses map[domain.HarnessName]Harness
	Limits    domain.Limits
	Cluster   ClusterConfig
	// PublicURL is the address clients outside the cluster type in (https).
	// It is only printed into pairing links; the server does not listen on it.
	PublicURL string
}

// ClusterConfig comes from the chart values, through LoadConfig.
type ClusterConfig struct {
	Namespace     string
	RuntimeClass  string   // "kata"; used for every pod the server creates
	ServerURL     string   // reachable from agent pods
	RunnerImage   string   // carries the runner and the `factory` CLI
	WorkspaceSize string   // per-agent volume
	BaseEgress    []string // extra FQDNs for every harness
	SecretLabel   string   // only Secrets with this label may be granted
}

// LoadConfig reads the file the chart renders from its values (a ConfigMap
// mounted into the server) and validates it at the boundary: Limits obey
// MaxAlwaysOnPods < MaxRunningPods, a login block has all four fields, and so
// on. Everything behind it trusts the Config value. Called at start and when
// the file changes. A harness that disappears from the file can no longer be
// spawned; its existing agents keep their records.
func LoadConfig(path string) (Config, error) { panic("not implemented") }

// ---- API service (HTTP handlers call this; CLI and UI call HTTP) --------------

// The HTTP API is a PUBLIC contract (proto/api, OpenAPI): desktop and phone
// apps are released separately from the server, so within /api/v1 fields and
// calls are only ever added. Rules of the HTTP layer:
//   - two listeners: "api" (this Service; may be put behind an Ingress) and
//     "runner" (Gateway; cluster-internal only, never routed from outside);
//   - the token travels in the Authorization header only. No cookies, and no
//     token in a URL (URLs end up in proxy logs). Because nothing is sent
//     automatically by a browser, any origin may call the API;
//   - every closed type (SpawnResult, WaitResult, TurnState, Lifetime,
//     SessionRef, LoginState) is a JSON object with a "type" tag;
//   - streams are SSE; the event id is the record id, so a client that
//     reconnects with Last-Event-ID continues where it stopped.

// Every failed call answers with one shape:
//
//	{"error": {"code": "…", "message": "…", "reason": "…", "retry_after_s": 30}}
//
// code is closed (ErrorCode). message is English, for logs; a client shows its
// own text per code. ErrInvalid is also the answer to a malformed spawn
// request, found while the wire request is converted (see domain.RefuseReason).
// reason is set with "refused" (a domain.RefuseReason, or
// "one_task_target" for a Send to a disposable agent); retry_after_s with
// "pairing_locked".
type ErrorCode string

const (
	ErrUnauthenticated ErrorCode = "unauthenticated" // no token, unknown or revoked: back to the connect screen
	ErrForbidden       ErrorCode = "forbidden"       // domain.CanAct or CanDecide said no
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

// Authenticate is the one place a bearer token becomes a Principal:
// a device token -> UserPrincipal(device), a pod token -> AgentPrincipal:
// the token of the agent's live pod run; the runner port reads the same token
// as (agent, pod run).
// Unknown or revoked -> error. Tokens are stored hashed.
func Authenticate(ctx context.Context, st Store, bearer string) (domain.Principal, error) {
	panic("not implemented")
}

// Service is the entire application surface. Every method takes the caller's
// Principal and applies domain.CanAct / domain.DecideSpawn.
type Service interface {
	// Clients (rationale 4-7)
	// Info needs no token: a client checks the address and the API version
	// before it asks for a pairing code.
	Info(ctx context.Context) ServerInfo
	// NewPairing makes a one-time code: human only, valid ten minutes, single
	// use. The very first code comes from `factoryd pair`, run inside the
	// server pod (kubectl exec), which writes the same row.
	NewPairing(ctx context.Context, by domain.Principal) (Pairing, error)
	// Pair needs no token. It trades a code for a new device and its token; the
	// token is returned once and never again. Wrong codes are counted
	// server-wide and Pair is refused for a while after too many.
	Pair(ctx context.Context, code string, deviceName string) (domain.Device, string, error)
	ListDevices(ctx context.Context, by domain.Principal) ([]domain.Device, error)
	// RevokeDevice also closes every stream that device has open. A device may
	// revoke itself (sign out). With no device left, `factoryd pair` again.
	RevokeDevice(ctx context.Context, by domain.Principal, id domain.DeviceID) error

	// Agents
	Spawn(ctx context.Context, by domain.Principal, req domain.SpawnRequest) (SpawnResult, error)
	// ListAgents returns the live agents the caller may read. Deleted ones are
	// not listed; they are reached through a parent turn's Children, through
	// Audit, or by id with GetAgent.
	ListAgents(ctx context.Context, by domain.Principal) ([]AgentView, error)
	// GetAgent also answers for a deleted agent (DeletedAt set, Status asleep).
	GetAgent(ctx context.Context, by domain.Principal, id domain.AgentID) (AgentView, error)
	// SpawnOptions is what a create form needs for a child of `parent`
	// (nil = a root agent): what may be chosen and how much room is left.
	SpawnOptions(ctx context.Context, by domain.Principal, parent *domain.AgentID) (SpawnOptions, error)
	// UpdateAgent changes model or instructions (no name, for now). One
	// commit: the agent and agent_changed; no turn is touched. The boundary
	// is the control loop's read of the values (once per pass, with the
	// running turns): a pass that reads after the commit sends the new
	// values. A pass that read before may send the old ones after the
	// commit; the next pass repeats the turn with the new ones, which a
	// runner that already received the turn ignores (a message still in the
	// gateway's slot may be replaced instead; one the writer took arrives). What a turn ran with is in its adapter
	// "context" record. No pod restart is needed.
	UpdateAgent(ctx context.Context, by domain.Principal, id domain.AgentID, patch AgentPatch) (domain.Agent, error)
	// RestartPod replaces the agent's pod. Needed for an always-on agent to
	// pick up a rotated Secret, since env is read at pod start.
	RestartPod(ctx context.Context, by domain.Principal, id domain.AgentID) error
	// DeleteAgent deletes the subtree and applies domain.OnDelete in one transaction.
	DeleteAgent(ctx context.Context, by domain.Principal, id domain.AgentID) error

	// Chat
	// Send creates a turn and returns at once. Refused for OneTask targets.
	// key is chosen by the caller: a repeat with the same key from the same
	// caller returns the first turn instead of making a second one (a phone
	// retries on a bad network). "" = no check. created is false for a repeat.
	Send(ctx context.Context, by domain.Principal, to domain.AgentID, session domain.SessionRef, input string, key string) (t domain.Turn, created bool, err error)
	ListSessions(ctx context.Context, by domain.Principal, agent domain.AgentID) ([]domain.Session, error)
	// ListTurns is the chat history of one session, newest first, `limit` turns
	// older than `before` ("" = from the newest). Input and final text only;
	// steps come from Trajectory.
	ListTurns(ctx context.Context, by domain.Principal, session domain.SessionID, before domain.TurnID, limit int) ([]domain.Turn, error)
	Abort(ctx context.Context, by domain.Principal, turn domain.TurnID) error
	// WaitTurn blocks until the turn is Done, or until an approval addressed to
	// the caller is pending. Returning the approval to a waiting approver is what
	// prevents the deadlock "lead waits for child, child waits for the lead's
	// approval". The caller decides it and calls WaitTurn again on the same turn
	// (`factory wait <turn>`).
	WaitTurn(ctx context.Context, by domain.Principal, turn domain.TurnID) (WaitResult, error)

	// Approvals
	// An approver that is not waiting on anything is told by a turn from
	// domain.SystemPrincipal. Approvers are always Standing agents or the human.
	// ListApprovals returns the pending ones: for an agent, those addressed to
	// it; for the human, all of them, each naming its Approver. The human may
	// decide any of them (domain.CanDecide). Decided ones are read from Audit.
	ListApprovals(ctx context.Context, by domain.Principal) ([]domain.Approval, error)
	// Decide runs domain.DecideSpawn again against the current tree before it
	// creates anything: a parent deleted or a limit reached in the meantime
	// turns an approve into a refusal. The first decision wins; a second one
	// (another device, a retry) gets the decided approval back, not an error.
	Decide(ctx context.Context, by domain.Principal, id domain.ApprovalID, approve bool, reason string) error
	// WaitApproval blocks the requester (`factory run`, `factory spawn`) until
	// its request is approved, denied or cancelled.
	WaitApproval(ctx context.Context, by domain.Principal, id domain.ApprovalID) (domain.Approval, *domain.Agent, error)

	// Records (Shared 2026-11-26-send-stream). No record is held in memory:
	// a stream (HTTP SSE: one turn's, or Follow, every agent's) keeps one
	// cursor and reads the database after it.
	// Records is one page after q.After that the caller may see
	// (domain.CanSeeRecord), in id order, and next, where to read on.
	Records(ctx context.Context, by domain.Principal, q RecordQuery) ([]domain.Event, int64, error)
	// LastRecord is the newest id: where a Follow without Last-Event-ID starts.
	// The client opens Follow, then reads the lists, then treats each record
	// as "this changed, read it again"; after a drop it passes the last id.
	LastRecord(ctx context.Context, by domain.Principal) (int64, error)
	// Changed is closed at the next commit (Store.AfterCommit): a hint, so a
	// stream takes it before it reads and also reads again on a timer.
	Changed() <-chan struct{}
	// Trajectory is one turn in one call: its rows, time split, usage total and
	// the turns it sent to other agents. Works for a deleted agent's turn.
	Trajectory(ctx context.Context, by domain.Principal, turn domain.TurnID) (TurnDetail, error)
	// Audit returns raw records the caller may see (domain.CanSeeRecord):
	// server, adapter and derived records together, filterable by type.
	Audit(ctx context.Context, by domain.Principal, q AuditQuery) ([]domain.Event, error)
	// Blob returns content referenced by a domain.BlobRef in a record of that agent.
	Blob(ctx context.Context, by domain.Principal, agent domain.AgentID, sha256 string) (io.ReadCloser, string, error)

	// Admin (human only)
	ListHarnesses(ctx context.Context, by domain.Principal) ([]Harness, error) // read-only; set in chart values
	AddLogin(ctx context.Context, by domain.Principal, harness domain.HarnessName, group string) (domain.Login, error)
	ListLogins(ctx context.Context, by domain.Principal) ([]LoginView, error)
	// DeleteLogin removes the login, its keeper pod and its login volume. Pods
	// of the group are moved to another login of the group, if there is one.
	DeleteLogin(ctx context.Context, by domain.Principal, id domain.LoginID) error
	// LoginShell returns the command the human runs to enter the login's keeper
	// pod and log in there (kubectl exec … -- <HarnessLogin.Command>).
	LoginShell(ctx context.Context, by domain.Principal, id domain.LoginID) (kubectlExec string, err error)
}

type ServerInfo struct {
	Name    string // shown on the client's connect screen
	Version string
	// API is 1. Not an error code: the client compares it with the number it
	// was built for. Server higher = "update the app"; server lower = "the
	// server is older than this app". Info itself never changes shape.
	API int
}

// Pairing is shown once to the human who asked for it.
type Pairing struct {
	Code      string    // at least 40 random bits, grouped for typing: "K7QD-2M9X"
	ExpiresAt time.Time // ten minutes
	Link      string    // PublicURL + code in one string, for a QR code
}

type RecordQuery struct {
	After int64
	Turn  domain.TurnID // "" = every agent's (Follow); set = that turn's (Stream)
	Types []string      // empty = all; a list screen leaves out step and tool records
}

// SpawnResult is closed: the agent exists, or the request waits for approval.
type SpawnResult interface{ isSpawnResult() }

type (
	Spawned         struct{ Agent domain.Agent }
	SpawnPending    struct{ Approval domain.Approval }
)

func (Spawned) isSpawnResult()      {}
func (SpawnPending) isSpawnResult() {}

// WaitResult is closed: the turn ended, or the caller must decide an approval first.
type WaitResult interface{ isWaitResult() }

type (
	TurnEnded      struct{ Turn domain.Turn }
	ApprovalNeeded struct{ Approval domain.Approval }
)

func (TurnEnded) isWaitResult()      {}
func (ApprovalNeeded) isWaitResult() {}

// AgentView is an Agent plus its derived state. The state is computed, not stored.
type AgentView struct {
	domain.Agent
	Status   domain.AgentStatus // domain.StatusOf
	Children int
	// Current is the turn the agent is running, or else the oldest one it has
	// queued (its State says why it waits); nil when it has none.
	Current *domain.Turn
}

// SpawnOptions: Harnesses, SecretRefs, LoginGroups and Spawn are the most a
// child of that parent may get. Models are not listed: a model is a string
// only the harness understands.
type SpawnOptions struct {
	Harnesses   []domain.HarnessName
	SecretRefs  []string // the parent's; for a root, every Secret with cfg.Cluster.SecretLabel
	LoginGroups []string // the parent's; for a root, every group that has a login
	Spawn       domain.SpawnPolicy
	Limits      domain.Limits
	RunningPods, AlwaysOnPods int // in use now
}

type TurnDetail struct {
	Turn     domain.Turn
	Items    []domain.TurnItem // domain.ProjectTurn
	Timeline domain.Timeline   // domain.ProjectTimeline
	Usage    domain.Usage      // sum over the steps
	Children []domain.Turn     // turns this turn sent (ParentTurn == Turn.ID), oldest first
}

// LoginView is a Login plus what is computed.
type LoginView struct {
	domain.Login
	KeeperUp bool // the keeper pod is connected
	// Waiting: agents whose current turn is queued with login_not_ready and
	// whose harness and login group are this login's. A group may hold several
	// logins; such an agent is then listed under each of them.
	Waiting []domain.AgentID
}

// AuditQuery: Agent nil = every record the caller may see, server-level ones
// included. Order: AfterID > 0 reads forward from it (oldest first);
// otherwise it reads backward from BeforeID (0 = the newest), newest first.
type AuditQuery struct {
	Agent    *domain.AgentID
	Subtree  bool // with Agent: its whole subtree
	Types    []string
	AfterID  int64
	BeforeID int64
	Limit    int
}

type AgentPatch struct {
	Model, Instructions *string // nil = leave as it is
}

// ---- Store (SQLite) ------------------------------------------------------------

// Store is the single source of truth for agents, sessions, turns, logins,
// approvals and records. Kubernetes objects are derived from it. Harnesses and
// limits are NOT stored here: they come from Config.
type Store interface {
	// Every state change writes its SourceServer records in the same
	// transaction as the change. Those records are never deduped. A turn's
	// state changes only in these steps (Shared 2026-11-25-control-loop):
	// a Queued turn is ended by the server, a Running turn only by its
	// runner's turn_end or by the end of its pod run.
	//
	// Schedule reads the snapshot, calls decide (domain.Schedule with the
	// connections and limits filled in) and applies the turn part of its
	// plan, in ONE write transaction.
	Schedule(ctx context.Context, now time.Time, decide func(domain.Snapshot) domain.Plan) (domain.Plan, error)
	// RunningTurns: what the runner of each live pod run must be told.
	RunningTurns(ctx context.Context) (map[domain.PodRunID]RunningTurn, error)
	// AppendAdapterEvents stores records from one pod run. It is idempotent on
	// (agent, pod run, seq), so a runner may replay after a reconnect: a
	// replay is skipped unchecked. A batch is stored, or not now (an error,
	// nothing stored, the runner sends it again), or never: a run that ended
	// stores nothing (ErrRunEnded), and a new record that is not of the
	// agent's Running turn ends the run in that transaction, the new records
	// before it stored (ErrRunEnded too). A refusal that leaves the run live
	// does not exist. A turn_end of the Running turn ends it in the same
	// transaction. It will also write the SourceDerived records that follow
	// from them (context_change).
	AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (ackedSeq int64, err error)
	// AbortTurn: a Queued turn ends Aborted at once; a Running one is marked,
	// and its runner is told to stop it.
	AbortTurn(ctx context.Context, turn domain.TurnID, now time.Time, payload json.RawMessage) (domain.Turn, error)
	// EndPodRun ends the run and its agent's Running turn with it.
	EndPodRun(ctx context.Context, run domain.PodRunID, now time.Time, payload json.RawMessage) error
	// AfterCommit sets the function called after every commit of a write
	// (Service.Wake): what wakes the streams.
	AfterCommit(f func())
	// … plain CRUD for agents, sessions, turns, logins, approvals omitted from the sketch.
}

// ---- Gateway (runner connections) ----------------------------------------------

// Gateway holds one outbound-from-pod WebSocket per running pod, agent pods
// and keeper pods alike. The pod dials the server; the server never dials or
// execs into pods.
//
// It decides nothing about turns: internal/control tells it what each runner
// should be doing (Shared 2026-11-25-control-loop).
type Gateway interface {
	// Connected lists the pod runs whose runner is connected now. One
	// connection per pod run; a new one replaces the old.
	Connected() map[domain.PodRunID]domain.AgentID
	// Tell makes want ("turn" or "stop") what that run's runner was last told.
	// It sends only when that changes, a new connection has been told nothing,
	// and it never waits for a slow runner.
	Tell(run domain.PodRunID, want runnerwire.ToRunner)
	// Deliver sends the login's current credential to an agent pod. Credentials
	// are held in memory only: never in SQLite, never in a record. After a
	// server restart the keepers publish again when their runners reconnect.
	Deliver(ctx context.Context, agent domain.AgentID, login domain.LoginID) error
	// Credential is the last blob a keeper published, with its expiry.
	Credential(login domain.LoginID) (blob json.RawMessage, validUntil time.Time, ok bool)
}

// ---- Compute (Kubernetes) ------------------------------------------------------

// BuildPod is pure. It is the one place that decides what an agent pod looks
// like, so plugin authors cannot get isolation wrong:
//   - runtimeClassName = cfg.RuntimeClass, restartPolicy = Never,
//     no service account token;
//   - init container copies the runner and CLI into an emptyDir;
//   - main container: image = harness image, command = runner -- <adapter…>;
//   - one volume: the agent's workspace (ReadWriteOncePod). No volume is shared
//     between agent pods, and the login volume is never mounted here;
//   - envFrom: granted Secrets; env: FACTORY_* (see adapter protocol).
func BuildPod(a domain.Agent, h Harness, run domain.PodRunID, podToken string, cfg ClusterConfig) corev1.Pod {
	panic("not implemented")
}

// BuildKeeperPod is pure: the login's keeper pod. Same image and isolation as
// an agent pod; command = runner --keeper -- <HarnessLogin.Keeper…>; one volume,
// the login volume (ReadWriteOncePod) at HarnessLogin.VolumePath; no Secrets,
// and a token that can only publish this login's credential.
func BuildKeeperPod(l domain.Login, h Harness, podToken string, cfg ClusterConfig) corev1.Pod {
	panic("not implemented")
}

// BuildEgressPolicy is pure: default-deny plus DNS, the server, cfg.BaseEgress
// and h.Egress, as one CiliumNetworkPolicy per harness. An entry "*" means the
// public internet only: cluster-internal addresses, nodes and the metadata
// service stay blocked. Returned as YAML-ready unstructured data to keep the
// Cilium types out of the core.
func BuildEgressPolicy(h Harness, cfg ClusterConfig) map[string]any { panic("not implemented") }

// Compute applies a Plan to the cluster and reports what is really running.
// Pod names are derived from the agent or login id, so every call is idempotent.
type Compute interface {
	Apply(ctx context.Context, p domain.Plan) error
	Pods(ctx context.Context) (agents map[domain.AgentID]domain.PodRunID, keepers map[domain.LoginID]bool, err error)
	// GrantableSecrets lists the names of Secrets carrying cfg.SecretLabel.
	// Names only (a metadata request); the server never reads a value.
	GrantableSecrets(ctx context.Context) ([]string, error)
	DeleteAgentResources(ctx context.Context, id domain.AgentID) error // pod + workspace volume
}

// ---- The loop ------------------------------------------------------------------

// The loop is internal/control (Shared 2026-11-25-control-loop): Loop.Tick
// runs Store.Schedule (domain.Schedule with the connections and limits filled
// in), tells every connected runner its Running turn ("turn", or "stop" once
// it is marked aborted), and ends the pod runs past a deadline. It runs on a
// timer and on every wake-up (new turn, runner connect, turn end, keeper
// publish, approval decided, config reload).
