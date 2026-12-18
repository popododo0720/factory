// Package domain holds the core types and the pure rules of the agent server.
// Nothing here touches the database, Kubernetes, or the network, and the
// package imports only the standard library.
//
// Built from the design sketch, 5th edition (sketch/domain.go). Every rule the
// adversarial review broke is a rule of one named function here, with a test.
package domain

import "time"

type (
	AgentID     string // "ag_…"
	SessionID   string // "se_…"
	TurnID      string // "tu_…"
	LoginID     string // "lg_…"
	ApprovalID  string // "ap_…"
	WatchID     string // "wa_…"
	DeviceID    string // "dv_…"; one paired client: a CLI install, a desktop app, a phone
	PodRunID    string // one start of one pod; new on every restart
	HarnessName string // "pi", "claude-code", …
)

// Principal is who acts. Closed: the human, an agent, or the server itself.
// Build it only with the three constructors. The zero Principal is nobody:
// it may do nothing, so a value that was never set cannot act as the human.
//
// The human always acts through a paired device, so records say which client
// sent a message or decided an approval.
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

// SystemPrincipal is the server acting on its own, for example an approval
// notice sent to a lead, or the cancellation of an approval.
func SystemPrincipal() Principal { return Principal{kind: principalSystem} }

// theHuman is the Approver when no agent may approve: the human, on whatever
// device they decide from.
var theHuman = UserPrincipal("")

func (p Principal) Agent() (AgentID, bool)   { return p.agent, p.kind == principalAgent }
func (p Principal) IsUser() bool             { return p.kind == principalUser }
func (p Principal) IsSystem() bool           { return p.kind == principalSystem }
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

// CanManageDevices: pairing codes, the device list and revoking are for the
// human only. An agent token is refused for all of them.
func CanManageDevices(by Principal) bool { return by.IsUser() }
