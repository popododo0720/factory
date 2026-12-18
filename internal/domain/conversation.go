package domain

import (
	"strings"
	"time"
)

type Session struct {
	ID    SessionID
	Agent AgentID
	// Title is set once by the server when the session is created (SessionTitle).
	// There is no rename.
	Title     string
	CreatedAt time.Time
}

// SessionTitle is the first line of the first input, cut to 80 characters.
func SessionTitle(input string) string {
	line, _, _ := strings.Cut(input, "\n")
	line = strings.TrimRight(line, "\r")
	if r := []rune(line); len(r) > 80 {
		line = string(r[:80])
	}
	return line
}

// SessionRef says which conversation a turn belongs to. Closed.
type SessionRef interface{ isSessionRef() }

type (
	CurrentSession struct{} // the agent's most recent session; a new one if it has none
	NewSession     struct{} // start a fresh conversation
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
	Async      bool    // agent turns with Async=true wait in queue like human turns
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

// waits reports whether a turn may wait for capacity or a login.
func waits(t Turn) bool { return t.From.kind != principalAgent || t.Async }
