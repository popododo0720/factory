package domain

import (
	"sort"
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

func (l Login) readyAt(now time.Time) bool {
	r, ok := l.State.(LoginReady)
	return ok && r.ValidUntil.After(now)
}

type PodInfo struct {
	Run       PodRunID
	Connected bool      // its runner is connected to the server
	LastBusy  time.Time // end of its last turn; zero while a turn runs
	Login     *LoginID  // whose credential it holds now
}

// Snapshot is everything the scheduler looks at. Loaded in one transaction.
type Snapshot struct {
	Now       time.Time
	Agents    []Agent // live agents
	Turns     []Turn  // Queued and Running only
	Approvals []Approval
	Logins    []Login
	Pods      map[AgentID]PodInfo
	Keepers   map[LoginID]bool // keeper pod is up
	Limits    Limits
}

// Plan is what should change. The server applies it; applying twice is harmless.
// Requeue holds only turns whose wait reason changes, so a quiet tick writes
// no turn_state record.
type Plan struct {
	StartPods       []AgentID
	StopPods        []AgentID // idle OnDemand pods: past SleepAfterIdle, or evicted to make room
	StartKeepers    []LoginID // every Login has a keeper pod
	Deliver         map[AgentID]LoginID
	Dispatch        []TurnID
	Requeue         map[TurnID]WaitReason
	FailTurns       map[TurnID]string
	DeleteDone      []AgentID    // OneTask agents with no open turn: their one turn is Done
	CancelApprovals []ApprovalID // ByTurn is no longer Running
}

// Schedule is the whole dispatch policy as one pure function. Its rules:
//
//  1. Every Login without a keeper pod -> StartKeepers.
//  2. Every Standing{AlwaysOn} agent without a pod -> StartPods. They always
//     fit: DecideSpawn keeps their number <= MaxAlwaysOnPods < MaxRunningPods.
//  3. A queued turn whose agent has no pod: start one if there is room; else
//     evict the longest-idle OnDemand pod and start; else the turn waits
//     (human, system) or fails (agent) with WaitCapacity.
//  4. A queued turn whose pod is connected: if the agent has a LoginGroup,
//     pick a LoginReady login of the group and harness (keep the current one
//     when it is ready, else Deliver another); none ready -> wait (human,
//     system) or fail (agent) with WaitLogin. Then Dispatch.
//  5. An OnDemand pod idle past SleepAfterIdle -> StopPods.
//  6. A OneTask agent with no open turn -> DeleteDone. (Snapshot.Turns holds
//     open turns only, and a OneTask agent is created together with its turn,
//     so no open turn means its turn is Done.)
//  7. A pending Approval whose ByTurn is not Running -> CancelApprovals.
//
// An agent runs one turn at a time: a queued turn behind a running or just
// dispatched one keeps waiting with its reason unchanged. Queued turns are
// taken oldest first. Rule 5 runs before rule 3, so expired pods free their
// room before anything is evicted.
func Schedule(s Snapshot) Plan {
	p := Plan{
		Deliver:   map[AgentID]LoginID{},
		Requeue:   map[TurnID]WaitReason{},
		FailTurns: map[TurnID]string{},
	}

	agents := map[AgentID]Agent{}
	var ids []AgentID
	for _, a := range s.Agents {
		if a.deleted() {
			continue
		}
		agents[a.ID] = a
		ids = append(ids, a.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	turns := map[TurnID]Turn{}
	open := map[AgentID]int{}
	busy := map[AgentID]bool{} // running, or dispatched by this plan
	var queued []Turn
	for _, t := range s.Turns {
		turns[t.ID] = t
		switch t.State.(type) {
		case Running:
			open[t.Agent]++
			busy[t.Agent] = true
		case Queued:
			open[t.Agent]++
			queued = append(queued, t)
		}
	}
	sort.Slice(queued, func(i, j int) bool {
		if !queued[i].CreatedAt.Equal(queued[j].CreatedAt) {
			return queued[i].CreatedAt.Before(queued[j].CreatedAt)
		}
		return queued[i].ID < queued[j].ID
	})

	// 1. Keepers.
	logins := append([]Login(nil), s.Logins...)
	sort.Slice(logins, func(i, j int) bool { return logins[i].ID < logins[j].ID })
	for _, l := range logins {
		if !s.Keepers[l.ID] {
			p.StartKeepers = append(p.StartKeepers, l.ID)
		}
	}

	hasPod := map[AgentID]bool{}
	for id := range s.Pods {
		hasPod[id] = true
	}
	stopped := map[AgentID]bool{}
	stop := func(id AgentID) {
		p.StopPods = append(p.StopPods, id)
		stopped[id] = true
		delete(hasPod, id)
	}
	starting := map[AgentID]bool{}
	start := func(id AgentID) {
		p.StartPods = append(p.StartPods, id)
		starting[id] = true
		hasPod[id] = true
	}
	idleOnDemand := func(id AgentID) bool {
		a, ok := agents[id]
		if !ok || stopped[id] || open[id] > 0 {
			return false
		}
		m, standing := podMode(a.Lifetime)
		pod := s.Pods[id]
		return standing && m == OnDemand && !pod.LastBusy.IsZero()
	}

	// 5. Sleep idle OnDemand pods.
	var podIDs []AgentID
	for id := range s.Pods {
		podIDs = append(podIDs, id)
	}
	sort.Slice(podIDs, func(i, j int) bool { return podIDs[i] < podIDs[j] })
	for _, id := range podIDs {
		if idleOnDemand(id) && s.Now.Sub(s.Pods[id].LastBusy) >= s.Limits.SleepAfterIdle {
			stop(id)
		}
	}

	// 2. Always-on pods.
	for _, id := range ids {
		if m, ok := podMode(agents[id].Lifetime); ok && m == AlwaysOn && !hasPod[id] {
			start(id)
		}
	}

	// wait applies the wait-or-fail rule. Every turn may wait for its pod to
	// start; only capacity and logins fail a turn sent by an agent.
	wait := func(t Turn, r WaitReason) {
		if r != WaitPod && !waits(t.From) {
			p.FailTurns[t.ID] = string(r)
			return
		}
		if q, ok := t.State.(Queued); !ok || q.Reason != r {
			p.Requeue[t.ID] = r
		}
	}

	// 3 and 4. Queued turns.
	for _, t := range queued {
		a, ok := agents[t.Agent]
		if !ok || busy[t.Agent] {
			continue
		}
		if !hasPod[t.Agent] {
			switch {
			case len(hasPod) < s.Limits.MaxRunningPods:
				start(t.Agent)
				wait(t, WaitPod)
			default:
				victim, found := AgentID(""), false
				for _, id := range podIDs {
					if !idleOnDemand(id) || starting[id] {
						continue
					}
					if !found || s.Pods[id].LastBusy.Before(s.Pods[victim].LastBusy) {
						victim, found = id, true
					}
				}
				if found {
					stop(victim)
					start(t.Agent)
					wait(t, WaitPod)
				} else {
					wait(t, WaitCapacity)
				}
			}
			busy[t.Agent] = true // its later turns wait behind this one
			continue
		}
		pod := s.Pods[t.Agent]
		if starting[t.Agent] || !pod.Connected {
			wait(t, WaitPod)
			busy[t.Agent] = true
			continue
		}
		if a.Grants.LoginGroup != "" {
			use, found := LoginID(""), false
			if pod.Login != nil {
				for _, l := range logins {
					if l.ID == *pod.Login && l.Group == a.Grants.LoginGroup && l.Harness == a.Harness && l.readyAt(s.Now) {
						use, found = l.ID, true
					}
				}
			}
			if !found {
				for _, l := range logins {
					if l.Group == a.Grants.LoginGroup && l.Harness == a.Harness && l.readyAt(s.Now) {
						use, found = l.ID, true
						p.Deliver[t.Agent] = use
						break
					}
				}
			}
			if !found {
				wait(t, WaitLogin)
				busy[t.Agent] = true
				continue
			}
		}
		p.Dispatch = append(p.Dispatch, t.ID)
		busy[t.Agent] = true
	}

	// 6. Finished one-task agents.
	for _, id := range ids {
		if isOneTask(agents[id].Lifetime) && open[id] == 0 {
			p.DeleteDone = append(p.DeleteDone, id)
		}
	}

	// 7. Approvals whose requesting turn ended.
	for _, ap := range s.Approvals {
		if ap.State != ApprovalPending {
			continue
		}
		if t, ok := turns[ap.ByTurn]; !ok || !isRunning(t.State) {
			p.CancelApprovals = append(p.CancelApprovals, ap.ID)
		}
	}
	return p
}

func isRunning(s TurnState) bool { _, ok := s.(Running); return ok }

// DefaultCooling is how long a login cools after "limited" when the adapter
// gave no retry_after_s.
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
