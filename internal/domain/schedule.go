package domain

import (
	"sort"
	"time"
)

func (l Login) readyAt(now time.Time) bool {
	r, ok := loginStateValue(l.State).(LoginReady)
	return ok && r.ValidUntil.After(now)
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
	Capacity  ClusterCapacity
	// Unstarted: for each agent, its pod runs that ended, in a row, without
	// their runner ever connecting, as the store counted them. Managed: the
	// server starts the pods itself (it has a cluster). Only then does an
	// agent wait for its next start (held); with pod runs made by hand
	// nothing starts one, and Unstarted is not looked at.
	Unstarted map[AgentID]Unstarted
	Managed   bool
}

// Unstarted is an agent's failed starts in a row: N pod runs ended without
// their runner ever connecting, the last of them at LastEnd. A run of the
// agent that connects makes it zero again. The store keeps it, in the
// transaction that ends a run; nothing else counts.
type Unstarted struct {
	N       int
	LastEnd time.Time
}

// The wait before the next start after n such ends in a row: 0, StartWaitFirst,
// doubling, up to StartWaitMost. So a healthy pod that someone deletes comes
// back at once, and an image that cannot start writes a pair of records
// every StartWaitMost, not every pass. TEMPORARY VALUES (임시값).
const (
	StartWaitFirst = 10 * time.Second
	StartWaitMost  = 5 * time.Minute
)

func StartWait(n int) time.Duration {
	if n <= 1 {
		return 0
	}
	if n-2 >= 16 {
		return StartWaitMost
	}
	return min(StartWaitFirst<<(n-2), StartWaitMost)
}

// HeldAt: the agent's next start still waits at now. The wait counts from
// the end of its last failed run.
func (u Unstarted) HeldAt(now time.Time) bool {
	return now.Before(u.LastEnd.Add(StartWait(u.N)))
}

// Plan is what should change. The server applies it; applying twice is harmless.
// Requeue holds only turns whose wait reason changes, so a quiet tick writes
// no turn_state record.
type Plan struct {
	StartPods       []AgentID
	StopPods        map[AgentID]StopReason // idle OnDemand pods (past SleepAfterIdle, or evicted to make room), and the pods of DeleteDone subtrees, each with why
	StartKeepers    []LoginID              // every Login has a keeper pod
	EndCooling      []LoginID              // cooling is over: the server sets Ready (with the credential it holds) or NeedsHuman, with a login_state record
	Deliver         map[AgentID]LoginID
	Dispatch        []TurnID
	Requeue         map[TurnID]WaitReason
	FailTurns       map[TurnID]string
	DeleteDone      []AgentID    // OneTask agents with no open turn: their one turn is Done
	CancelApprovals []ApprovalID // ByTurn is no longer Running
}

// StopReason says why the schedule takes a pod away. The loop writes it as
// the reason of the run's pod_stopped record, so the record says whether a
// pod slept or was pushed out.
type StopReason string

const (
	StopIdle      StopReason = "idle"       // rule 5: OnDemand, no open turn for SleepAfterIdle
	StopEvicted   StopReason = "evicted"    // room(): OnDemand, idle or waiting for a login, taken to make room
	StopAgentDone StopReason = "agent_done" // rule 6: the pod of a finished OneTask agent, or of an agent below it
)

// Schedule is the whole dispatch policy as one pure function. Its rules:
//
//  1. Every Login without a keeper pod -> StartKeepers. Every LoginCooling
//     whose Until has passed -> EndCooling (it becomes a candidate next tick,
//     once the server has written its new state; until then a turn that needs
//     it keeps its state instead of waiting or failing for a login).
//  2. Every Standing{AlwaysOn} agent without a pod -> StartPods, when there is
//     room (evicting the longest-idle OnDemand pod if needed); else it waits
//     for the next tick. Always-on agents are started before queued turns.
//     A Held agent is neither started nor made room for, here or in 3: its
//     turns wait for its pod (WaitPod), and it takes no room from others.
//  3. A queued turn whose agent needs a login with none of its group ready
//     waits or fails with WaitLogin first, whatever its pod is doing, and no
//     pod is started for it; if one of the group ends cooling in this plan,
//     the turn keeps its state until the next tick decides. Else, if its agent has no pod: start one if
//     there is room; else evict OnDemand pods
//     (idle ones, or ones whose turns only wait for a login), longest idle
//     first, until there is room; else the turn waits (human, system) or
//     fails (agent) with WaitCapacity.
//  4. A queued turn whose pod is connected: if the agent has a LoginGroup,
//     pick a LoginReady login of the group and harness whose credential is
//     still valid (keep the current one when it is ready, else Deliver
//     another; rule 3 made sure there is one). Then Dispatch.
//  5. An OnDemand pod idle past SleepAfterIdle -> StopPods. Runs before 2 and
//     3, so expired pods free their room before anything is evicted.
//  6. A OneTask agent with no open turn -> DeleteDone. (Snapshot.Turns holds
//     open turns only, and a OneTask agent is created together with its turn,
//     so no open turn means its turn is Done.) Its subtree goes with it: their
//     pods are stopped, so their room counts as free in this tick, and no pod
//     is started and no turn dispatched for any agent in it.
//  7. A pending Approval that is no longer Live (its ByTurn is not the
//     requester's running turn) -> CancelApprovals.
//
// An agent runs one turn at a time, oldest first. A turn behind one that is
// running, dispatched or waiting for its pod keeps its state. A turn behind
// one that waits for capacity or a login needs the same thing, so the
// wait-or-fail rule applies to it too: an agent's turn fails at once instead
// of waiting behind a human's.
//
// A turn fails only for what is still missing once the plan is applied:
// room freed by StopPods (rule 5, rule 6, evictions) counts, and a login that
// ends cooling may come back Ready, or NeedsHuman and so free the pod that
// waits for it. A turn that depends on either keeps its state for a tick.
func Schedule(s Snapshot) Plan {
	p := Plan{
		StopPods:  map[AgentID]StopReason{},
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
	settling := map[LoginID]bool{} // in EndCooling: its next state is the server's to set
	for _, l := range logins {
		if !s.Keepers[l.ID] {
			p.StartKeepers = append(p.StartKeepers, l.ID)
		}
		if c, ok := loginStateValue(l.State).(LoginCooling); ok && !c.Until.After(s.Now) {
			p.EndCooling = append(p.EndCooling, l.ID)
			settling[l.ID] = true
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
	stop := func(id AgentID, why StopReason) {
		p.StopPods[id] = why
		stopped[id] = true
		delete(hasPod, id)
	}
	start := func(id AgentID) {
		p.StartPods = append(p.StartPods, id)
		starting[id] = true
		hasPod[id] = true
	}
	// Rule 6: the doomed subtrees' pods go now, so their room is free.
	for _, id := range podIDs {
		if doomed[id] {
			stop(id, StopAgentDone)
		}
	}
	fits := func(a Agent, l Login) bool { return l.Group == a.Grants.LoginGroup && l.Harness == a.Harness }
	// loginReady: the agent needs no login, or one of its group is ready.
	loginReady := func(a Agent) bool {
		if a.Grants.LoginGroup == "" {
			return true
		}
		for _, l := range logins {
			if fits(a, l) && l.readyAt(s.Now) {
				return true
			}
		}
		return false
	}
	// loginSettling: one of the agent's group ends cooling in this plan.
	loginSettling := func(a Agent) bool {
		for _, l := range logins {
			if a.Grants.LoginGroup != "" && fits(a, l) && settling[l.ID] {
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
		return idleOnDemand(id) || (onDemand(id) && !busy[id] && !loginReady(agents[id]) && !loginSettling(agents[id]))
	}
	isAlways := func(id AgentID) bool {
		m, ok := podMode(agents[id].Lifetime)
		return ok && m == AlwaysOn
	}
	fitsOneMore := func(alwaysOn bool, evict int) bool {
		totalAfter := len(hasPod) - evict + 1
		if s.Limits.MaxRunningPods > 0 && totalAfter > s.Limits.MaxRunningPods {
			return false
		}
		if !s.Capacity.Known || s.Capacity.PodCost.Zero() {
			return true
		}
		cost := s.Capacity.PodCost
		if !cost.Mul(int64(totalAfter)).FitsWithin(s.Capacity.Allocatable) {
			return false
		}
		if alwaysOn || s.Capacity.AlwaysOnHeadroom.Zero() {
			return true
		}
		runningAlways := 0
		for id := range hasPod {
			if isAlways(id) {
				runningAlways++
			}
		}
		otherAfter := (len(hasPod) - runningAlways) - evict + 1
		if otherAfter < 0 {
			otherAfter = 0
		}
		alwaysUse := cost.Mul(int64(runningAlways)).Max(s.Capacity.AlwaysOnHeadroom)
		return alwaysUse.Add(cost.Mul(int64(otherAfter))).FitsWithin(s.Capacity.Allocatable)
	}
	// heldBySettling: a pod that would be evictable, were it not waiting on
	// a login that ends cooling in this plan. Its fate is known next tick.
	heldBySettling := func() bool {
		settlingPods := 0
		evictablePods := 0
		for _, id := range podIDs {
			if evictable(id) {
				evictablePods++
			} else if onDemand(id) && !busy[id] && !loginReady(agents[id]) && loginSettling(agents[id]) {
				settlingPods++
			}
		}
		return settlingPods > 0 && fitsOneMore(false, evictablePods+settlingPods)
	}
	room := func(alwaysOn bool) bool {
		if fitsOneMore(alwaysOn, 0) {
			return true
		}
		var victims []AgentID
		picked := map[AgentID]bool{}
		for !fitsOneMore(alwaysOn, len(victims)) {
			victim, found := AgentID(""), false
			for _, id := range podIDs {
				if evictable(id) && !picked[id] && (!found || s.Pods[id].LastBusy.Before(s.Pods[victim].LastBusy)) {
					victim, found = id, true
				}
			}
			if !found {
				return false
			}
			picked[victim] = true
			victims = append(victims, victim)
		}
		for _, v := range victims {
			stop(v, StopEvicted)
		}
		return true
	}

	// 5. Sleep idle OnDemand pods.
	for _, id := range podIDs {
		if idleOnDemand(id) && s.Now.Sub(s.Pods[id].LastBusy) >= s.Limits.SleepAfterIdle {
			stop(id, StopIdle)
		}
	}

	// held: the agent's next pod start waits (Unstarted).
	held := func(id AgentID) bool { return s.Managed && s.Unstarted[id].HeldAt(s.Now) }

	// 2. Always-on pods.
	for _, id := range ids {
		if m, ok := podMode(agents[id].Lifetime); ok && m == AlwaysOn && !hasPod[id] && !doomed[id] && !held(id) && room(true) {
			start(id)
		}
	}

	// wait applies the wait-or-fail rule. Every turn may wait for its pod to
	// start; only capacity and logins fail a synchronous turn sent by an agent.
	wait := func(t Turn, r WaitReason) {
		if r != WaitPod && !waits(t) {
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
		// The login comes first, with or without a pod: an agent's turn fails
		// at once even while its pod starts, and no pod is started for a
		// turn that could not run on it.
		if !loginReady(a) {
			if loginSettling(a) {
				continue // decided next tick, once the server has set the login's state
			}
			wait(t, WaitLogin)
			ahead[t.Agent] = WaitLogin
			continue
		}
		if !hasPod[t.Agent] {
			if held(t.Agent) {
				wait(t, WaitPod)
			} else if room(isAlways(t.Agent)) {
				start(t.Agent)
				wait(t, WaitPod)
			} else if heldBySettling() {
				// The room may come free once the cooling ends: decide next tick.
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
			found := false
			for _, l := range logins {
				if pod.Login != nil && l.ID == *pod.Login && fits(a, l) && l.readyAt(s.Now) {
					found = true
				}
			}
			for _, l := range logins {
				if !found && fits(a, l) && l.readyAt(s.Now) {
					p.Deliver[t.Agent] = l.ID
					found = true
				}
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
