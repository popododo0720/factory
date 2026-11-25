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
	r, ok := loginStateValue(l.State).(LoginReady)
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
	EndCooling      []LoginID // cooling is over: the server sets Ready (with the credential it holds) or NeedsHuman, with a login_state record
	Deliver         map[AgentID]LoginID
	Dispatch        []TurnID
	Requeue         map[TurnID]WaitReason
	FailTurns       map[TurnID]string
	DeleteDone      []AgentID    // OneTask agents with no open turn: their one turn is Done
	CancelApprovals []ApprovalID // ByTurn is no longer Running
}

// Schedule is the whole dispatch policy as one pure function. Its rules:
//
//  1. Every Login without a keeper pod -> StartKeepers. Every LoginCooling
//     whose Until has passed -> EndCooling (it becomes a candidate next tick,
//     once the server has written its new state).
//  2. Every Standing{AlwaysOn} agent without a pod -> StartPods, when there is
//     room (evicting the longest-idle OnDemand pod if needed); else it waits
//     for the next tick. Always-on agents are started before queued turns.
//  3. A queued turn whose agent has no pod: if it needs a login and none of
//     its group is ready, it waits or fails with WaitLogin and no pod is
//     started. Else start one if there is room; else evict OnDemand pods
//     (idle ones, or ones whose turns only wait for a login), longest idle
//     first, until there is room; else the turn waits (human, system) or
//     fails (agent) with WaitCapacity.
//  4. A queued turn whose pod is connected: if the agent has a LoginGroup,
//     pick a LoginReady login of the group and harness whose credential is
//     still valid (keep the current one when it is ready, else Deliver
//     another); none ready -> wait (human, system) or fail (agent) with
//     WaitLogin. Then Dispatch.
//  5. An OnDemand pod idle past SleepAfterIdle -> StopPods. Runs before 2 and
//     3, so expired pods free their room before anything is evicted.
//  6. A OneTask agent with no open turn -> DeleteDone. (Snapshot.Turns holds
//     open turns only, and a OneTask agent is created together with its turn,
//     so no open turn means its turn is Done.) Its subtree goes with it, so
//     no pod is started and no turn dispatched for any agent in it.
//  7. A pending Approval that is no longer Live (its ByTurn is not the
//     requester's running turn) -> CancelApprovals.
//
// An agent runs one turn at a time, oldest first. A turn behind one that is
// running, dispatched or waiting for its pod keeps its state. A turn behind
// one that waits for capacity or a login needs the same thing, so the
// wait-or-fail rule applies to it too: an agent's turn fails at once instead
// of waiting behind a human's.
func Schedule(s Snapshot) Plan {
	p := Plan{
		Deliver:   map[AgentID]LoginID{},
		Requeue:   map[TurnID]WaitReason{},
		FailTurns: map[TurnID]string{},
	}

	agents := map[AgentID]Agent{}
	children := map[AgentID][]AgentID{}
	var ids []AgentID
	for _, a := range s.Agents {
		if a.deleted() {
			continue
		}
		agents[a.ID] = a
		ids = append(ids, a.ID)
		if a.Parent != nil {
			children[*a.Parent] = append(children[*a.Parent], a.ID)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	turns := map[TurnID]Turn{}
	open := map[AgentID]int{}
	busy := map[AgentID]bool{} // a turn is running
	var queued []Turn
	for _, t := range s.Turns {
		turns[t.ID] = t
		switch stateValue(t.State).(type) {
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

	// 6. Finished one-task agents, and the subtrees that go with them.
	doomed := map[AgentID]bool{}
	var doom func(AgentID)
	doom = func(id AgentID) {
		if doomed[id] {
			return
		}
		doomed[id] = true
		for _, c := range children[id] {
			doom(c)
		}
	}
	for _, id := range ids {
		if isOneTask(agents[id].Lifetime) && open[id] == 0 {
			p.DeleteDone = append(p.DeleteDone, id)
			doom(id)
		}
	}

	// 1. Keepers, and logins whose cooling is over.
	logins := append([]Login(nil), s.Logins...)
	sort.Slice(logins, func(i, j int) bool { return logins[i].ID < logins[j].ID })
	for _, l := range logins {
		if !s.Keepers[l.ID] {
			p.StartKeepers = append(p.StartKeepers, l.ID)
		}
		if c, ok := loginStateValue(l.State).(LoginCooling); ok && !c.Until.After(s.Now) {
			p.EndCooling = append(p.EndCooling, l.ID)
		}
	}

	var podIDs []AgentID
	hasPod := map[AgentID]bool{}
	for id := range s.Pods {
		podIDs = append(podIDs, id)
		hasPod[id] = true
	}
	sort.Slice(podIDs, func(i, j int) bool { return podIDs[i] < podIDs[j] })
	stopped := map[AgentID]bool{}
	starting := map[AgentID]bool{}
	stop := func(id AgentID) {
		p.StopPods = append(p.StopPods, id)
		stopped[id] = true
		delete(hasPod, id)
	}
	start := func(id AgentID) {
		p.StartPods = append(p.StartPods, id)
		starting[id] = true
		hasPod[id] = true
	}
	// loginReady: the agent needs no login, or one of its group is ready.
	loginReady := func(a Agent) bool {
		if a.Grants.LoginGroup == "" {
			return true
		}
		for _, l := range logins {
			if l.Group == a.Grants.LoginGroup && l.Harness == a.Harness && l.readyAt(s.Now) {
				return true
			}
		}
		return false
	}
	onDemand := func(id AgentID) bool {
		a, ok := agents[id]
		if !ok || stopped[id] || starting[id] {
			return false
		}
		m, standing := podMode(a.Lifetime)
		return standing && m == OnDemand
	}
	// idleOnDemand: an OnDemand pod with no open turn since its last one.
	idleOnDemand := func(id AgentID) bool {
		return onDemand(id) && open[id] == 0 && !s.Pods[id].LastBusy.IsZero()
	}
	// evictable: idle, or holding a slot only for turns that wait for a login
	// (no turn running, none of its group's logins ready). Such a pod is not
	// started again while it waits (rule 3), so evicting it cannot thrash.
	evictable := func(id AgentID) bool {
		return idleOnDemand(id) || (onDemand(id) && !busy[id] && !loginReady(agents[id]))
	}
	// room makes room for one more pod, evicting the longest-idle evictable
	// pods while the limit is reached (several, if a lowered limit is already
	// exceeded). False when there is still no room.
	room := func() bool {
		for len(hasPod) >= s.Limits.MaxRunningPods {
			victim, found := AgentID(""), false
			for _, id := range podIDs {
				if evictable(id) && (!found || s.Pods[id].LastBusy.Before(s.Pods[victim].LastBusy)) {
					victim, found = id, true
				}
			}
			if !found {
				return false
			}
			stop(victim)
		}
		return true
	}

	// 5. Sleep idle OnDemand pods.
	for _, id := range podIDs {
		if idleOnDemand(id) && s.Now.Sub(s.Pods[id].LastBusy) >= s.Limits.SleepAfterIdle {
			stop(id)
		}
	}

	// 2. Always-on pods.
	for _, id := range ids {
		if m, ok := podMode(agents[id].Lifetime); ok && m == AlwaysOn && !hasPod[id] && !doomed[id] && room() {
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
		if q, ok := stateValue(t.State).(Queued); !ok || q.Reason != r {
			p.Requeue[t.ID] = r
		}
	}

	// 3 and 4. Queued turns.
	seen := map[AgentID]bool{}        // the agent's first queued turn was handled
	ahead := map[AgentID]WaitReason{} // what that turn waits for: capacity, a login, or nothing that blocks the next
	for _, t := range queued {
		a, ok := agents[t.Agent]
		if !ok || doomed[t.Agent] {
			continue
		}
		if busy[t.Agent] || seen[t.Agent] {
			if r := ahead[t.Agent]; r != "" {
				wait(t, r)
			}
			continue
		}
		seen[t.Agent] = true
		if !hasPod[t.Agent] {
			if !loginReady(a) {
				// No pod is started for a turn that could not run on it.
				wait(t, WaitLogin)
				ahead[t.Agent] = WaitLogin
				continue
			}
			if room() {
				start(t.Agent)
				wait(t, WaitPod)
			} else {
				wait(t, WaitCapacity)
				ahead[t.Agent] = WaitCapacity
			}
			continue
		}
		pod := s.Pods[t.Agent]
		if starting[t.Agent] || !pod.Connected {
			wait(t, WaitPod)
			continue
		}
		if a.Grants.LoginGroup != "" {
			fits := func(l Login) bool {
				return l.Group == a.Grants.LoginGroup && l.Harness == a.Harness && l.readyAt(s.Now)
			}
			found := false
			for _, l := range logins {
				if pod.Login != nil && l.ID == *pod.Login && fits(l) {
					found = true
				}
			}
			for _, l := range logins {
				if !found && fits(l) {
					p.Deliver[t.Agent] = l.ID
					found = true
				}
			}
			if !found {
				wait(t, WaitLogin)
				ahead[t.Agent] = WaitLogin
				continue
			}
		}
		p.Dispatch = append(p.Dispatch, t.ID)
	}

	// 7. Approvals whose requesting turn ended.
	for _, ap := range s.Approvals {
		if ap.State != ApprovalPending {
			continue
		}
		if !ap.Live(turns[ap.ByTurn]) {
			p.CancelApprovals = append(p.CancelApprovals, ap.ID)
		}
	}
	return p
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
