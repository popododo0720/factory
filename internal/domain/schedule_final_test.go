package domain

import (
	"fmt"
	"testing"
	"time"
)

// schedule runs Schedule and checks what every plan must hold, so each test
// checks it:
//   - A turn fails only for what is still missing once the plan is applied.
//     The failed turn, sent again by a human into the applied snapshot, must
//     wait for the same thing; it must not get a pod or be dispatched.
//   - Starting pods never takes the pod count past MaxRunningPods.
//
// Review #8 r1 (repeat: encode): failures that ignored room freed by DeleteDone
// and logins coming back from EndCooling.
func schedule(t *testing.T, s Snapshot) Plan {
	t.Helper()
	p := Schedule(s)
	for _, cooled := range []LoginState{LoginReady{ValidUntil: s.Now.Add(2 * time.Hour)}, LoginNeedsHuman{Why: "x"}} {
		checkFinal(t, s, p, applied(s, p, cooled))
	}
	return p
}

// checkFinal checks p against next, the snapshot once p is applied.
func checkFinal(t *testing.T, s Snapshot, p Plan, next Snapshot) {
	t.Helper()
	if len(p.StartPods) > 0 && len(next.Pods) > s.Limits.MaxRunningPods {
		t.Errorf("plan leaves %d pods, limit %d: %+v", len(next.Pods), s.Limits.MaxRunningPods, p)
	}
	if len(p.StartPods) > 0 && s.Capacity.Known && !s.Capacity.PodCost.Zero() && !s.Capacity.PodCost.Mul(int64(len(next.Pods))).FitsWithin(s.Capacity.Allocatable) {
		t.Errorf("plan leaves %d pods costing %+v, over allocatable %+v: %+v", len(next.Pods), s.Capacity.PodCost.Mul(int64(len(next.Pods))), s.Capacity.Allocatable, p)
	}
	for _, orig := range s.Turns {
		why, failed := p.FailTurns[orig.ID]
		if !failed {
			continue
		}
		again := next
		again.Turns = append(append([]Turn(nil), next.Turns...), Turn{ID: orig.ID, Agent: orig.Agent, From: human, Async: orig.Async, CreatedAt: orig.CreatedAt, State: Queued{Reason: WaitReason(why)}})
		p2 := Schedule(again)
		for _, d := range p2.Dispatch {
			if d == orig.ID {
				t.Errorf("%s failed with %s, but runs once the plan is applied: %+v", orig.ID, why, p)
			}
		}
		if r, ok := p2.Requeue[orig.ID]; ok && string(r) != why {
			t.Errorf("%s failed with %s, but waits for %s once the plan is applied: %+v", orig.ID, why, r, p)
		}
	}
}

// applied is s after the server has applied p, with every login whose cooling
// ended set to cooled. schedule tries both outcomes, Ready and NeedsHuman.
func applied(s Snapshot, p Plan, cooled LoginState) Snapshot {
	gone := map[AgentID]bool{}
	for _, id := range p.DeleteDone {
		gone[id] = true
	}
	for changed := true; changed; {
		changed = false
		for _, a := range s.Agents {
			if !gone[a.ID] && a.Parent != nil && gone[*a.Parent] {
				gone[a.ID], changed = true, true
			}
		}
	}
	n := s
	n.Now = s.Now.Add(time.Second)
	n.Agents = nil
	for _, a := range s.Agents {
		if !gone[a.ID] {
			n.Agents = append(n.Agents, a)
		}
	}
	n.Pods = map[AgentID]PodInfo{}
	for id, pod := range s.Pods {
		n.Pods[id] = pod
	}
	for id := range p.StopPods {
		delete(n.Pods, id)
	}
	for id := range gone {
		delete(n.Pods, id)
	}
	for _, id := range p.StartPods {
		n.Pods[id] = PodInfo{Run: "pr_new"}
	}
	for id, l := range p.Deliver {
		pod := n.Pods[id]
		pod.Login = lgp(l)
		n.Pods[id] = pod
	}
	dispatched := map[TurnID]bool{}
	for _, id := range p.Dispatch {
		dispatched[id] = true
	}
	n.Turns = nil
	for _, t := range s.Turns {
		if _, failed := p.FailTurns[t.ID]; failed || gone[t.Agent] {
			continue
		}
		if dispatched[t.ID] {
			t.State = Running{}
		} else if r, ok := p.Requeue[t.ID]; ok {
			t.State = Queued{Reason: r}
		}
		n.Turns = append(n.Turns, t)
	}
	ended := map[LoginID]bool{}
	for _, id := range p.EndCooling {
		ended[id] = true
	}
	n.Logins = append([]Login(nil), s.Logins...)
	for i, l := range n.Logins {
		if ended[l.ID] {
			n.Logins[i].State = cooled
		}
	}
	n.Keepers = map[LoginID]bool{}
	for id, up := range s.Keepers {
		n.Keepers[id] = up
	}
	for _, id := range p.StartKeepers {
		n.Keepers[id] = true
	}
	return n
}

// Review #8 r1: the pod of a one-task agent deleted in this tick does not
// hold its slot, at limit 1 and with an always-on parent holding another.
func TestScheduleDeletedPodFreesRoom(t *testing.T) {
	for _, limit := range []int{1, 2} {
		s := snap()
		s.Limits.MaxRunningPods = limit
		s.Agents = append(s.Agents, Agent{ID: "tmp_done", Parent: idp("lead"), Lifetime: OneTask{"t"}})
		s.Pods = map[AgentID]PodInfo{"tmp_done": {Run: "pr_tmp", Connected: true}}
		if limit == 2 {
			s.Pods["lead"] = PodInfo{Run: "pr_lead", Connected: true, LastBusy: t0}
			s.Turns = []Turn{{ID: "tu_lead", Agent: "lead", From: human, State: Running{}}}
		} else {
			s.Agents = s.Agents[1:] // no always-on agent wanting the slot
			s.Agents[len(s.Agents)-1].Parent = idp("bot")
		}
		s.Turns = append(s.Turns, queued("tu_next", "oc", AgentPrincipal("other"), 1, ""))
		got := schedule(t, s)
		if len(got.FailTurns) != 0 || got.Requeue["tu_next"] != WaitPod || fmt.Sprint(got.StopPods) != "map[tmp_done:agent_done]" || fmt.Sprint(got.StartPods) != "[oc]" {
			t.Errorf("limit %d: %+v", limit, got)
		}
	}
}

// Review #8 r1: when the only login of the group ends cooling in this tick,
// an agent's turn that needs it keeps its state; the next tick decides.
func TestScheduleEndingCoolingDoesNotFail(t *testing.T) {
	s := snap()
	s.Logins = s.Logins[:1]
	s.Logins[0].State = LoginCooling{Until: s.Now}
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true}
	s.Turns = []Turn{queued("tu_1", "bot", AgentPrincipal("lead"), 1, WaitPod)}
	got := schedule(t, s)
	if fmt.Sprint(got.EndCooling) != "[lg_a]" || len(got.FailTurns)+len(got.Requeue)+len(got.Dispatch)+len(got.StopPods) != 0 {
		t.Fatalf("%+v", got)
	}
	// The server set it NeedsHuman: now the agent's turn fails.
	s.Logins[0].State = LoginNeedsHuman{Why: "logged out"}
	if got := schedule(t, s); got.FailTurns["tu_1"] != string(WaitLogin) {
		t.Fatalf("%+v", got)
	}
}

// Every plan over a grid of small snapshots holds the invariants in schedule:
// pod limits, a finished one-task agent with a pod, login states, pod states,
// and who sent the turns.
func TestScheduleFailuresAreFinal(t *testing.T) {
	loginStates := map[string]LoginState{
		"ready":    LoginReady{ValidUntil: t0.Add(2 * time.Hour)},
		"ending":   LoginCooling{Until: t0.Add(time.Hour)},
		"cooling":  LoginCooling{Until: t0.Add(2 * time.Hour)},
		"needs":    LoginNeedsHuman{Why: "x"},
		"expiring": LoginReady{ValidUntil: t0.Add(time.Hour)},
	}
	pods := map[string]*PodInfo{
		"none":      nil,
		"starting":  {Run: "pr"},
		"connected": {Run: "pr", Connected: true},
		"idle":      {Run: "pr", Connected: true, LastBusy: t0.Add(30 * time.Minute)},
	}
	senders := map[string]Principal{"human": human, "agent": AgentPrincipal("lead")}
	n := 0
	for _, limit := range []int{1, 2, 3} {
		for _, done := range []bool{false, true} {
			for ln, ls := range loginStates {
				for bn, bp := range pods {
					for on, op := range pods {
						for sn, from := range senders {
							s := snap()
							s.Limits.MaxRunningPods = limit
							if limit == 1 {
								s.Agents, s.Pods = s.Agents[1:], map[AgentID]PodInfo{} // bot and oc compete for the one slot
							}
							s.Logins = s.Logins[:1]
							s.Logins[0].State = ls
							if bp != nil {
								s.Pods["bot"] = *bp
							}
							if op != nil {
								s.Pods["oc"] = *op
							}
							if done {
								s.Agents = append(s.Agents, Agent{ID: "tmp", Parent: idp("bot"), Lifetime: OneTask{"t"}})
								s.Pods["tmp"] = PodInfo{Run: "pr_tmp", Connected: true}
							}
							s.Turns = []Turn{
								queued("tu_bot", "bot", from, 1, WaitPod),
								queued("tu_bot2", "bot", AgentPrincipal("lead"), 2, WaitPod),
								queued("tu_oc", "oc", from, 3, WaitPod),
							}
							t.Run(fmt.Sprintf("limit%d/done=%v/login=%s/bot=%s/oc=%s/%s", limit, done, ln, bn, on, sn), func(t *testing.T) {
								schedule(t, s)
							})
							n++
						}
					}
				}
			}
		}
	}
	if n != 3*2*5*4*4*2 {
		t.Fatalf("grid has %d cases", n)
	}
}

// Review #8 r2: a pod held only by a login that ends cooling may come free
// (NeedsHuman), so another agent's turn that needs its room waits a tick.
func TestScheduleSettlingPodHoldsCapacityFailure(t *testing.T) {
	s := snap()
	s.Limits.MaxRunningPods = 1
	s.Agents = s.Agents[1:] // no always-on agent
	s.Logins = s.Logins[:1]
	s.Logins[0].State = LoginCooling{Until: s.Now}
	s.Pods = map[AgentID]PodInfo{"bot": {Run: "pr_bot", Connected: true}}
	s.Turns = []Turn{
		queued("tu_bot", "bot", human, 1, WaitLogin),
		queued("tu_oc", "oc", AgentPrincipal("other"), 2, ""),
	}
	got := schedule(t, s)
	if len(got.FailTurns)+len(got.StopPods)+len(got.StartPods) != 0 {
		t.Fatalf("%+v", got)
	}
	s.Logins[0].State = LoginNeedsHuman{Why: "logged out"}
	if got := schedule(t, s); fmt.Sprint(got.StopPods) != "map[bot:evicted]" || fmt.Sprint(got.StartPods) != "[oc]" {
		t.Fatalf("after NeedsHuman: %+v", got)
	}
}
