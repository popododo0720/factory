package domain

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"
)

func tracePods(s Snapshot) []string {
	pods := []string{}
	for id := range s.Pods {
		pods = append(pods, string(id))
	}
	sort.Strings(pods)
	return pods
}

func traceLogin(s Snapshot) string {
	switch s.Logins[0].State.(type) {
	case LoginReady:
		return "ready"
	case LoginCooling:
		return "cooling"
	case LoginNeedsHuman:
		return "needs_human"
	}
	return "ready"
}

func appendTrace(t *testing.T, f *os.File, action string, s Snapshot) {
	t.Helper()
	if f == nil {
		return
	}
	state := map[string]any{
		"pods":  tracePods(s),
		"login": traceLogin(s),
	}
	row := map[string]any{"state": state}
	if action != "" {
		row["action"] = action
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleAsyncUpwardEscalationUnderTightCapacityAndCooling(t *testing.T) {
	var tf *os.File
	if p := os.Getenv("TLA_TRACE_OUT"); p != "" {
		var err error
		tf, err = os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer tf.Close()
	}

	l2 := Agent{ID: "L2", Name: "L2", Harness: "pi", Model: "m1", Lifetime: Standing{OnDemand}}
	l3 := Agent{ID: "L3", Parent: idp("L2"), Name: "L3", Harness: "pi", Model: "m1", Lifetime: Standing{OnDemand}, Grants: Grants{LoginGroup: "team"}}
	l4 := Agent{ID: "L4", Parent: idp("L3"), Name: "L4", Harness: "pi", Model: "m1", Lifetime: Standing{OnDemand}, Grants: Grants{LoginGroup: "team"}}

	s := Snapshot{
		Now:     t0.Add(time.Hour),
		Agents:  []Agent{l2, l3, l4},
		Logins:  []Login{{ID: "lg_1", Harness: "pi", Group: "team", State: LoginReady{ValidUntil: t0.Add(4 * time.Hour)}}},
		Keepers: map[LoginID]bool{"lg_1": true},
		Pods:    map[AgentID]PodInfo{},
		Turns:   []Turn{},
		Limits:  Limits{MaxDepth: 4, MaxChildren: 4, MaxRunningPods: 1, MaxAlwaysOnPods: 0, SleepAfterIdle: 10 * time.Minute},
	}
	appendTrace(t, tf, "", s)

	// Step 1: human asks L4 -> start L4 pod -> dispatch L4 turn
	s.Turns = append(s.Turns, Turn{ID: "tu_1", Agent: "L4", From: human, State: Queued{}, CreatedAt: t0})
	appendTrace(t, tf, "SubmitHuman", s)
	p := schedule(t, s)
	if len(p.StartPods) != 1 || p.StartPods[0] != "L4" || p.Requeue["tu_1"] != WaitPod {
		t.Fatalf("start L4: %+v", p)
	}
	s.Pods["L4"] = PodInfo{Run: "pr_l4", Connected: true}
	s.Turns[0].State = Queued{Reason: WaitPod}
	appendTrace(t, tf, "Next", s)

	p = schedule(t, s)
	if len(p.Dispatch) != 1 || p.Dispatch[0] != "tu_1" {
		t.Fatalf("dispatch L4: %+v", p)
	}
	s.Turns[0].State = Running{StartedAt: s.Now}
	appendTrace(t, tf, "Next", s)

	// Step 2: L4 escalates async report to L3 while holding pod -> waits for capacity
	s.Now = s.Now.Add(time.Second)
	s.Turns = append(s.Turns, Turn{ID: "tu_2", Agent: "L3", From: AgentPrincipal("L4"), Async: true, State: Queued{}, CreatedAt: s.Now})
	appendTrace(t, tf, "SubmitAsyncReport", s)
	p = schedule(t, s)
	if p.Requeue["tu_2"] != WaitCapacity || len(p.FailTurns) != 0 {
		t.Fatalf("L3 report waits capacity: %+v", p)
	}
	s.Turns[1].State = Queued{Reason: WaitCapacity}
	appendTrace(t, tf, "Next", s)

	// Step 3: L4 finishes; idle L4 pod evicted for L3
	s.Now = s.Now.Add(time.Second)
	s.Turns = []Turn{s.Turns[1]}
	s.Pods["L4"] = PodInfo{Run: "pr_l4", Connected: true, LastBusy: s.Now.Add(-time.Millisecond)}
	appendTrace(t, tf, "Next", s)

	p = schedule(t, s)
	if p.StopPods["L4"] != StopEvicted || len(p.StartPods) != 1 || p.StartPods[0] != "L3" || p.Requeue["tu_2"] != WaitPod {
		t.Fatalf("evict L4 start L3: %+v", p)
	}
	delete(s.Pods, "L4")
	s.Pods["L3"] = PodInfo{Run: "pr_l3", Connected: true}
	s.Turns[0].State = Queued{Reason: WaitPod}
	appendTrace(t, tf, "Next", s)

	// Step 4: login cools -> L3 async report waits on WaitLogin (never dropped)
	s.Now = s.Now.Add(time.Second)
	s.Logins[0].State = LoginCooling{Until: s.Now.Add(time.Minute)}
	appendTrace(t, tf, "LoginCool", s)
	p = schedule(t, s)
	if p.Requeue["tu_2"] != WaitLogin || len(p.FailTurns) != 0 {
		t.Fatalf("L3 waits login: %+v", p)
	}
	s.Turns[0].State = Queued{Reason: WaitLogin}
	appendTrace(t, tf, "Next", s)

	// Step 5: login recovers -> L3 dispatches -> escalates async report to L2
	s.Now = s.Now.Add(2 * time.Minute)
	s.Logins[0].State = LoginReady{ValidUntil: s.Now.Add(2 * time.Hour)}
	appendTrace(t, tf, "LoginRecover", s)
	p = schedule(t, s)
	if len(p.Dispatch) != 1 || p.Dispatch[0] != "tu_2" || p.Deliver["L3"] != "lg_1" {
		t.Fatalf("dispatch L3: %+v", p)
	}
	s.Turns[0].State = Running{StartedAt: s.Now}
	appendTrace(t, tf, "Next", s)

	s.Now = s.Now.Add(time.Second)
	s.Turns = append(s.Turns, Turn{ID: "tu_3", Agent: "L2", From: AgentPrincipal("L3"), Async: true, State: Queued{}, CreatedAt: s.Now})
	appendTrace(t, tf, "SubmitAsyncReport", s)
	p = schedule(t, s)
	if p.Requeue["tu_3"] != WaitCapacity || len(p.FailTurns) != 0 {
		t.Fatalf("L2 report waits capacity: %+v", p)
	}
	s.Turns[1].State = Queued{Reason: WaitCapacity}
	appendTrace(t, tf, "Next", s)

	// Step 6: L3 finishes -> L3 evicted for L2 -> L2 dispatches and finishes
	s.Now = s.Now.Add(time.Second)
	s.Turns = []Turn{s.Turns[1]}
	s.Pods["L3"] = PodInfo{Run: "pr_l3", Connected: true, LastBusy: s.Now.Add(-time.Millisecond)}
	appendTrace(t, tf, "Next", s)
	p = schedule(t, s)
	if p.StopPods["L3"] != StopEvicted || len(p.StartPods) != 1 || p.StartPods[0] != "L2" {
		t.Fatalf("evict L3 start L2: %+v", p)
	}
	delete(s.Pods, "L3")
	s.Pods["L2"] = PodInfo{Run: "pr_l2", Connected: true}
	s.Turns[0].State = Queued{Reason: WaitPod}
	appendTrace(t, tf, "Next", s)

	p = schedule(t, s)
	if len(p.Dispatch) != 1 || p.Dispatch[0] != "tu_3" {
		t.Fatalf("dispatch L2: %+v", p)
	}
	s.Turns[0].State = Running{StartedAt: s.Now}
	appendTrace(t, tf, "Next", s)

	s.Turns = nil
	s.Pods["L2"] = PodInfo{Run: "pr_l2", Connected: true, LastBusy: s.Now}
	appendTrace(t, tf, "Next", s)
}
