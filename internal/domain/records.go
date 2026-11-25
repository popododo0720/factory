package domain

// Wire shapes of the audit records: what a client reads from Follow, Audit,
// Stream and TurnDetail.Items. Part of the public HTTP API (proto/api), so
// within /api/v1 fields are only ever added, and a client ignores fields and
// record types it does not know.
//
// Every closed type goes out as a JSON object with a "type" tag:
//
//	Principal    {"type": "user", "device": "dv_01"}   a human, through that device
//	             {"type": "user"}                      the human as an addressee: Approval.Approver
//	             {"type": "agent", "agent": "ag_12"}
//	             {"type": "system"}
//	Lifetime     {"type": "standing", "pod": "always" | "on_demand"}
//	             {"type": "one_task", "task": "…"}
//	TurnState    {"type": "queued", "reason": "pod_starting" | "login_not_ready" | "capacity"}
//	             {"type": "running", "started_at": "…"}
//	             {"type": "done", "outcome": "…", "final_text": "…", "error": "…", "ended_at": "…"}
//	LoginState   {"type": "ready", "valid_until": "…"}
//	             {"type": "needs_human", "why": "…"}
//	             {"type": "cooling", "until": "…"}
//
// Go cannot decode into an interface field, so each struct below that holds
// a Lifetime, TurnState or LoginState decodes it with the matching decode
// function.

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
)

// ---- Principal -------------------------------------------------------------------

type principalWire struct {
	Type   string   `json:"type"`
	Device DeviceID `json:"device,omitempty"`
	Agent  AgentID  `json:"agent,omitempty"`
}

func (p Principal) MarshalJSON() ([]byte, error) {
	switch p.kind {
	case principalUser:
		return json.Marshal(principalWire{Type: "user", Device: p.device})
	case principalAgent:
		return json.Marshal(principalWire{Type: "agent", Agent: p.agent})
	case principalSystem:
		return json.Marshal(principalWire{Type: "system"})
	}
	return nil, errors.New("domain: the zero Principal has no wire form")
}

func (p *Principal) UnmarshalJSON(b []byte) error {
	var w principalWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	switch w.Type {
	case "user":
		*p = UserPrincipal(w.Device)
	case "agent":
		if w.Agent == "" {
			return errors.New("domain: agent principal without agent id")
		}
		*p = AgentPrincipal(w.Agent)
	case "system":
		*p = SystemPrincipal()
	default:
		return fmt.Errorf("domain: unknown principal type %q", w.Type)
	}
	return nil
}

// ---- Lifetime, TurnState, LoginState -----------------------------------------------

func (s Standing) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type string  `json:"type"`
		Pod  PodMode `json:"pod"`
	}{"standing", s.Pod})
}

func (o OneTask) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type string `json:"type"`
		Task string `json:"task"`
	}{"one_task", o.Task})
}

func (q Queued) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type   string     `json:"type"`
		Reason WaitReason `json:"reason"`
	}{"queued", q.Reason})
}

func (r Running) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type      string    `json:"type"`
		StartedAt time.Time `json:"started_at"`
	}{"running", r.StartedAt})
}

type doneWire struct {
	Type      string    `json:"type"`
	Outcome   Outcome   `json:"outcome"`
	FinalText string    `json:"final_text"`
	Error     string    `json:"error"`
	EndedAt   time.Time `json:"ended_at"`
}

func (d Done) MarshalJSON() ([]byte, error) {
	return json.Marshal(doneWire{"done", d.Outcome, d.FinalText, d.Error, d.EndedAt})
}

func (r LoginReady) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type       string    `json:"type"`
		ValidUntil time.Time `json:"valid_until"`
	}{"ready", r.ValidUntil})
}

func (n LoginNeedsHuman) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type string `json:"type"`
		Why  string `json:"why"`
	}{"needs_human", n.Why})
}

func (c LoginCooling) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type  string    `json:"type"`
		Until time.Time `json:"until"`
	}{"cooling", c.Until})
}

// closedWire holds every field any variant carries; Type picks the variant.
type closedWire struct {
	Type string `json:"type"`
	// Lifetime
	Pod  PodMode `json:"pod"`
	Task string  `json:"task"`
	// TurnState
	Reason    WaitReason `json:"reason"`
	StartedAt time.Time  `json:"started_at"`
	Outcome   Outcome    `json:"outcome"`
	FinalText string     `json:"final_text"`
	Error     string     `json:"error"`
	EndedAt   time.Time  `json:"ended_at"`
	// LoginState
	ValidUntil time.Time `json:"valid_until"`
	Why        string    `json:"why"`
	Until      time.Time `json:"until"`
}

func decodeClosed(what string, b []byte) (closedWire, error) {
	var w closedWire
	if err := json.Unmarshal(b, &w); err != nil {
		return w, fmt.Errorf("domain: %s: %w", what, err)
	}
	if w.Type == "" {
		return w, fmt.Errorf("domain: %s without type", what)
	}
	return w, nil
}

func DecodeLifetime(b []byte) (Lifetime, error) {
	w, err := decodeClosed("lifetime", b)
	if err != nil {
		return nil, err
	}
	switch w.Type {
	case "standing":
		return Standing{Pod: w.Pod}, nil
	case "one_task":
		return OneTask{Task: w.Task}, nil
	}
	return nil, fmt.Errorf("domain: unknown lifetime type %q", w.Type)
}

func DecodeTurnState(b []byte) (TurnState, error) {
	w, err := decodeClosed("turn state", b)
	if err != nil {
		return nil, err
	}
	switch w.Type {
	case "queued":
		return Queued{Reason: w.Reason}, nil
	case "running":
		return Running{StartedAt: w.StartedAt}, nil
	case "done":
		return Done{Outcome: w.Outcome, FinalText: w.FinalText, Error: w.Error, EndedAt: w.EndedAt}, nil
	}
	return nil, fmt.Errorf("domain: unknown turn state type %q", w.Type)
}

func DecodeLoginState(b []byte) (LoginState, error) {
	w, err := decodeClosed("login state", b)
	if err != nil {
		return nil, err
	}
	switch w.Type {
	case "ready":
		return LoginReady{ValidUntil: w.ValidUntil}, nil
	case "needs_human":
		return LoginNeedsHuman{Why: w.Why}, nil
	case "cooling":
		return LoginCooling{Until: w.Until}, nil
	}
	return nil, fmt.Errorf("domain: unknown login state type %q", w.Type)
}

// ---- Config and request as written into records -------------------------------------

// AgentConfig is an Agent as it is written into records.
type AgentConfig struct {
	ID           AgentID     `json:"id"`
	Parent       *AgentID    `json:"parent,omitempty"`
	Name         string      `json:"name"`
	Harness      HarnessName `json:"harness"`
	Model        string      `json:"model"`
	Instructions string      `json:"instructions"`
	Lifetime     Lifetime    `json:"lifetime"`
	Grants       GrantsWire  `json:"grants"`
	Spawn        SpawnWire   `json:"spawn"`
}

func (c *AgentConfig) UnmarshalJSON(b []byte) error {
	type plain AgentConfig
	var w struct {
		plain
		Lifetime json.RawMessage `json:"lifetime"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	l, err := DecodeLifetime(w.Lifetime)
	if err != nil {
		return err
	}
	*c = AgentConfig(w.plain)
	c.Lifetime = l
	return nil
}

type GrantsWire struct {
	SecretRefs []string `json:"secret_refs"` // names only
	LoginGroup string   `json:"login_group,omitempty"`
}

type SpawnWire struct {
	Disposable Permission `json:"disposable"` // "no" | "approval" | "yes"
	Standing   Permission `json:"standing"`
}

// RequestWire is a SpawnRequest as asked, before defaults were filled in.
// Omitted fields were left to "the parent's".
type RequestWire struct {
	Parent       *AgentID    `json:"parent,omitempty"`
	Name         string      `json:"name"`
	Harness      HarnessName `json:"harness,omitempty"`
	Model        string      `json:"model,omitempty"`
	Instructions string      `json:"instructions"`
	Lifetime     Lifetime    `json:"lifetime"`
	Grants       *GrantsWire `json:"grants,omitempty"`
	Spawn        *SpawnWire  `json:"spawn,omitempty"`
}

func (r *RequestWire) UnmarshalJSON(b []byte) error {
	type plain RequestWire
	var w struct {
		plain
		Lifetime json.RawMessage `json:"lifetime"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	l, err := DecodeLifetime(w.Lifetime)
	if err != nil {
		return err
	}
	*r = RequestWire(w.plain)
	r.Lifetime = l
	return nil
}

// ---- Payloads of server records (source "server") ---------------------------------
// Event.Agent is given in each comment; "-" means a server-level record.

// spawn_requested: an approval was opened. agent = the requester.
type SpawnRequestedPayload struct {
	Approval ApprovalID  `json:"approval"`
	By       Principal   `json:"by"`      // always an agent
	ByTurn   TurnID      `json:"by_turn"` // the request dies with this turn
	Approver Principal   `json:"approver"`
	Request  RequestWire `json:"request"`
}

// spawn_decided: the approval ended. agent = the requester.
type SpawnDecidedPayload struct {
	Approval ApprovalID    `json:"approval"`
	State    ApprovalState `json:"state"`             // "approved" | "denied" | "cancelled"
	By       Principal     `json:"by"`                // the approver, the human in its place, or system (cancelled)
	Reason   string        `json:"reason,omitempty"`  // free text from the decider; for cancelled: "turn_ended" | "agent_deleted"
	Created  *AgentID      `json:"created,omitempty"` // with "approved": the new agent
	Refused  RefuseReason  `json:"refused,omitempty"` // approved, but the rules no longer allow it: nothing was created
}

// spawn_refused: a request the rules turned down at once. agent = the
// requester, or the parent when the human asked.
type SpawnRefusedPayload struct {
	By      Principal    `json:"by"`
	Request RequestWire  `json:"request"`
	Why     RefuseReason `json:"why"`
	Detail  string       `json:"detail,omitempty"`
}

// agent_created. agent = the new agent.
type AgentCreatedPayload struct {
	By       Principal   `json:"by"` // the creator: human, or the requesting agent
	Agent    AgentConfig `json:"agent"`
	Approval *ApprovalID `json:"approval,omitempty"` // when it went through an approval
}

// agent_changed. agent = the changed agent. Only the fields that changed are present.
type AgentChangedPayload struct {
	By           Principal `json:"by"`
	Name         *Change   `json:"name,omitempty"`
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
	Root   *AgentID  `json:"root,omitempty"` // with "parent_deleted": the agent the delete was asked for
}

// turn_input. agent = the receiver.
type TurnInputPayload struct {
	From         Principal `json:"from"`
	ParentTurn   *TurnID   `json:"parent_turn,omitempty"` // when From is an agent
	Session      SessionID `json:"session"`
	Input        string    `json:"input"`
	Model        string    `json:"model"`        // as sent with this turn
	Instructions string    `json:"instructions"` // as sent with this turn
}

// turn_state: written on every change. agent = the turn's agent.
type TurnStatePayload struct {
	State TurnState `json:"state"`
}

func (p *TurnStatePayload) UnmarshalJSON(b []byte) error {
	var w struct {
		State json.RawMessage `json:"state"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	s, err := DecodeTurnState(w.State)
	if err != nil {
		return err
	}
	p.State = s
	return nil
}

// turn_abort. agent = the turn's agent.
type TurnAbortPayload struct {
	By     Principal `json:"by"`
	Reason string    `json:"reason"` // "requested" | "agent_deleted"
}

// pod_started. agent = the pod's agent.
type PodStartedPayload struct {
	PodRun  PodRunID    `json:"pod_run"`
	Harness HarnessName `json:"harness"`
	Image   string      `json:"image"`
}

// pod_stopped. agent = the pod's agent.
type PodStoppedPayload struct {
	PodRun PodRunID   `json:"pod_run"`
	Reason string     `json:"reason"`       // "idle" | "evicted" | "restarted" | "deleted" | "crashed"
	By     *Principal `json:"by,omitempty"` // with "restarted" and "deleted"
}

// credential_sent. agent = the receiving agent. Never the credential.
type CredentialSentPayload struct {
	Login      LoginID   `json:"login"`
	PodRun     PodRunID  `json:"pod_run"`
	ValidUntil time.Time `json:"valid_until"`
}

// login_added. agent = "-".
type LoginAddedPayload struct {
	Login   LoginID     `json:"login"`
	Harness HarnessName `json:"harness"`
	Group   string      `json:"group"`
	By      Principal   `json:"by"`
}

// login_deleted. agent = "-".
type LoginDeletedPayload struct {
	Login LoginID   `json:"login"`
	By    Principal `json:"by"`
}

// login_state. agent = "-".
type LoginStatePayload struct {
	Login   LoginID     `json:"login"`
	Harness HarnessName `json:"harness"`
	Group   string      `json:"group"`
	State   LoginState  `json:"state"`
	// Cause: the turn whose "limited" or "auth_required" caused the change.
	// Absent when the keeper reported it.
	CauseAgent *AgentID `json:"cause_agent,omitempty"`
	CauseTurn  *TurnID  `json:"cause_turn,omitempty"`
}

func (p *LoginStatePayload) UnmarshalJSON(b []byte) error {
	type plain LoginStatePayload
	var w struct {
		plain
		State json.RawMessage `json:"state"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	s, err := DecodeLoginState(w.State)
	if err != nil {
		return err
	}
	*p = LoginStatePayload(w.plain)
	p.State = s
	return nil
}

// device_paired. agent = "-". Never the token or the code.
type DevicePairedPayload struct {
	Device DeviceID   `json:"device"`
	Name   string     `json:"name"`
	By     *Principal `json:"by,omitempty"` // who issued the code; absent for a `factoryd pair` code
}

// device_revoked. agent = "-".
type DeviceRevokedPayload struct {
	Device DeviceID  `json:"device"`
	By     Principal `json:"by"`
}

// context_change (source "derived"): the payload is ContextChange. agent and
// turn = where the snapshot changed.

// PayloadOf decodes a record's payload into the struct for its type, returned
// by value. One switch, so a new record type cannot be added without its
// payload type (TestEveryRecordTypeHasAPayload). Adapter records return the
// raw object as json.RawMessage.
func PayloadOf(e Event) (any, error) {
	if e.Source == SourceAdapter {
		return e.Payload, nil
	}
	var v any
	switch e.Source {
	case SourceDerived:
		switch e.Type {
		case DerivedContextChange:
			v = &ContextChange{}
		}
	case SourceServer:
		v = newServerPayload(e.Type)
	}
	if v == nil {
		return nil, fmt.Errorf("domain: no payload type for %s record %q", e.Source, e.Type)
	}
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return nil, fmt.Errorf("domain: %s payload: %w", e.Type, err)
	}
	return reflect.ValueOf(v).Elem().Interface(), nil
}

func newServerPayload(typ string) any {
	switch typ {
	case ServerSpawnRequested:
		return &SpawnRequestedPayload{}
	case ServerSpawnDecided:
		return &SpawnDecidedPayload{}
	case ServerSpawnRefused:
		return &SpawnRefusedPayload{}
	case ServerAgentCreated:
		return &AgentCreatedPayload{}
	case ServerAgentChanged:
		return &AgentChangedPayload{}
	case ServerAgentDeleted:
		return &AgentDeletedPayload{}
	case ServerTurnInput:
		return &TurnInputPayload{}
	case ServerTurnState:
		return &TurnStatePayload{}
	case ServerTurnAbort:
		return &TurnAbortPayload{}
	case ServerPodStarted:
		return &PodStartedPayload{}
	case ServerPodStopped:
		return &PodStoppedPayload{}
	case ServerCredentialSent:
		return &CredentialSentPayload{}
	case ServerLoginAdded:
		return &LoginAddedPayload{}
	case ServerLoginDeleted:
		return &LoginDeletedPayload{}
	case ServerLoginStateChange:
		return &LoginStatePayload{}
	case ServerDevicePaired:
		return &DevicePairedPayload{}
	case ServerDeviceRevoked:
		return &DeviceRevokedPayload{}
	}
	return nil
}
