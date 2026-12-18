package domain

import (
	"time"
)

// Login is one subscription login. Its files live on a volume that exactly one
// pod ever mounts: the login's keeper pod. Agent pods never see that volume;
// they receive a short-lived credential the server passes on. Any number of
// pods may use one login, and the server can move a running pod to another
// login of the group by sending it a different credential.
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

type PodInfo struct {
	Run       PodRunID
	Connected bool      // its runner is connected to the server
	LastBusy  time.Time // end of its last turn; zero while a turn runs
	Login     *LoginID  // whose credential it holds now
}

func isRunning(s TurnState) bool { _, ok := stateValue(s).(Running); return ok }
func isDone(s TurnState) bool    { _, ok := stateValue(s).(Done); return ok }

// DefaultCooling is how long a login cools after "limited" when the adapter
// gave no retry_after_s. A retry_after_s of 0 counts as not given
// (proto/adapter/SPEC.md says so): cooling for no time would send the next
// turn straight back to the same limit.
const DefaultCooling = 5 * time.Minute

type TurnEndDetail struct {
	FinalText  string
	Error      string
	RetryAfter time.Duration
}

type LoginChange struct {
	Login LoginID
	To    LoginState
}

// OnTurnEnd maps an adapter turn_end to the turn's next state and login
// effect. held is the login whose credential the pod held for the turn (nil
// for an agent without a login group), at is the turn_end record's time.
//
// "limited" cools the held login (RetryAfter, else DefaultCooling) and
// "auth_required" marks it as needing a human; in both cases the turn goes
// back to Queued{WaitLogin}, and rule 4 of Schedule either moves the pod to
// another login of the group or applies the wait-or-fail rule. They never
// reach the user as outcomes. Without a held login there is nothing to move
// to, so they fail the turn. An outcome outside the protocol fails it too.
func OnTurnEnd(t Turn, adapterOutcome string, detail TurnEndDetail, held *LoginID, at time.Time) (TurnState, *LoginChange) {
	done := func(o Outcome, errText string) TurnState {
		return Done{Outcome: o, FinalText: detail.FinalText, Error: errText, EndedAt: at}
	}
	switch adapterOutcome {
	case string(Completed):
		return done(Completed, detail.Error), nil
	case string(Aborted):
		return done(Aborted, detail.Error), nil
	case string(Failed):
		return done(Failed, detail.Error), nil
	case "limited", "auth_required":
		if held == nil {
			return done(Failed, adapterOutcome+": "+detail.Error), nil
		}
		var to LoginState
		if adapterOutcome == "limited" {
			wait := detail.RetryAfter
			if wait <= 0 {
				wait = DefaultCooling
			}
			to = LoginCooling{Until: at.Add(wait)}
		} else {
			why := detail.Error
			if why == "" {
				why = "the harness asked for a new login"
			}
			to = LoginNeedsHuman{Why: why}
		}
		return Queued{Reason: WaitLogin}, &LoginChange{Login: *held, To: to}
	}
	return done(Failed, "unknown adapter outcome "+adapterOutcome), nil
}

func CanManageLogins(by Principal) bool { return by.IsUser() }

func EndCoolingState(validUntil *time.Time, now time.Time) LoginState {
	if validUntil != nil && validUntil.After(now) {
		return LoginReady{ValidUntil: validUntil.UTC()}
	}
	return LoginNeedsHuman{Why: "credential expired while cooling"}
}

func ApplyKeeperCredential(cur LoginState, validUntil time.Time, now time.Time) (LoginState, bool) {
	if !validUntil.After(now) {
		return cur, false
	}
	if c, ok := loginStateValue(cur).(LoginCooling); ok && c.Until.After(now) {
		return LoginCooling{Until: c.Until}, true
	}
	return LoginReady{ValidUntil: validUntil.UTC()}, true
}

func ApplyKeeperNeedsLogin(why string) LoginState {
	if why == "" {
		why = "needs login"
	}
	return LoginNeedsHuman{Why: why}
}
