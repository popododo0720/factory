package domain

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"
)

func traceResourcePods(s Snapshot, all []AgentID, busy map[AgentID]bool) map[string]string {
	out := make(map[string]string, len(all))
	for _, id := range all {
		if _, ok := s.Pods[id]; !ok {
			out[string(id)] = "none"
		} else if busy[id] {
			out[string(id)] = "busy"
		} else {
			out[string(id)] = "idle"
		}
	}
	return out
}

func toSortedStrings(ids []AgentID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	sort.Strings(out)
	return out
}

func emitResourceTrace(t *testing.T, f *os.File, action string, s Snapshot, all []AgentID, busy map[AgentID]bool, started []AgentID, evicted []AgentID) {
	t.Helper()
	if f == nil {
		return
	}
	state := map[string]any{
		"allocCPU":    s.Capacity.Allocatable.CPUMilli,
		"allocMem":    s.Capacity.Allocatable.MemoryBytes,
		"pod":         traceResourcePods(s, all, busy),
		"startedLast": toSortedStrings(started),
		"evictedLast": toSortedStrings(evicted),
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

func TestResourceSchedulingTraceConformance(t *testing.T) {
	var tf *os.File
	if p := os.Getenv("TLA_TRACE_OUT"); p != "" {
		var err error
		tf, err = os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer tf.Close()
	}

	al1 := Agent{ID: "al_1", Name: "al1", Harness: "pi", Model: "m", Lifetime: Standing{AlwaysOn}}
	al2 := Agent{ID: "al_2", Name: "al2", Harness: "pi", Model: "m", Lifetime: Standing{AlwaysOn}}
	od1 := Agent{ID: "od_1", Name: "od1", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}
	od2 := Agent{ID: "od_2", Name: "od2", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}
	od3 := Agent{ID: "od_3", Name: "od3", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}
	allIDs := []AgentID{"al_1", "al_2", "od_1", "od_2", "od_3"}

	s := Snapshot{
		Now:       t0.Add(time.Hour),
		Agents:    []Agent{al1, al2, od1, od2, od3},
		Managed:   true,
		Unstarted: map[AgentID]Unstarted{"al_1": {N: 2, LastEnd: t0.Add(time.Hour - time.Second)}, "al_2": {N: 2, LastEnd: t0.Add(time.Hour - time.Second)}},
		Pods:      map[AgentID]PodInfo{},
		Turns:     []Turn{},
		Limits:    Limits{MaxDepth: 4, MaxChildren: 4, MaxRunningPods: 4, MaxAlwaysOnPods: 2, SleepAfterIdle: 10 * time.Minute},
		Capacity: ClusterCapacity{
			Known:            true,
			Allocatable:      Resources{CPUMilli: 6, MemoryBytes: 6},
			PodCost:          Resources{CPUMilli: 2, MemoryBytes: 2},
			AlwaysOnHeadroom: Resources{CPUMilli: 2, MemoryBytes: 2},
		},
	}
	busy := map[AgentID]bool{}
	emitResourceTrace(t, tf, "", s, allIDs, busy, nil, nil)

	// 1. Request od_1 and start it.
	s.Turns = append(s.Turns, Turn{ID: "tu_1", Agent: "od_1", From: human, State: Queued{}, CreatedAt: s.Now})
	emitResourceTrace(t, tf, "RequestOnDemand", s, allIDs, busy, nil, nil)

	p := schedule(t, s)
	if len(p.StartPods) != 1 || p.StartPods[0] != "od_1" {
		t.Fatalf("start od_1: %+v", p)
	}
	s.Pods["od_1"] = PodInfo{Run: "pr_od1", Connected: true}
	busy["od_1"] = true
	s.Turns[0].State = Running{StartedAt: s.Now}
	emitResourceTrace(t, tf, "StartOnDemand", s, allIDs, busy, []AgentID{"od_1"}, nil)

	// 2. Request od_2 and start it (now 2/3 OnDemand slots used; remaining 1 slot reserved for AlwaysOnHeadroom).
	s.Now = s.Now.Add(time.Second)
	s.Turns = append(s.Turns, Turn{ID: "tu_2", Agent: "od_2", From: human, State: Queued{}, CreatedAt: s.Now})
	emitResourceTrace(t, tf, "RequestOnDemand", s, allIDs, busy, nil, nil)

	p = schedule(t, s)
	if len(p.StartPods) != 1 || p.StartPods[0] != "od_2" {
		t.Fatalf("start od_2: %+v", p)
	}
	s.Pods["od_2"] = PodInfo{Run: "pr_od2", Connected: true}
	busy["od_2"] = true
	s.Turns[1].State = Running{StartedAt: s.Now}
	emitResourceTrace(t, tf, "StartOnDemand", s, allIDs, busy, []AgentID{"od_2"}, nil)

	// 3. Request od_3 -> refused/queued for capacity because AlwaysOnHeadroom (2) must remain free!
	s.Now = s.Now.Add(time.Second)
	s.Turns = append(s.Turns, Turn{ID: "tu_3", Agent: "od_3", From: human, State: Queued{}, CreatedAt: s.Now})
	emitResourceTrace(t, tf, "RequestOnDemand", s, allIDs, busy, nil, nil)

	p = schedule(t, s)
	if len(p.StartPods) != 0 || p.Requeue["tu_3"] != WaitCapacity {
		t.Fatalf("od_3 should wait for capacity due to headroom: %+v", p)
	}
	s.Turns[2].State = Queued{Reason: WaitCapacity}

	// 4. al_1 becomes unheld -> starts into reserved headroom with 0 evictions.
	delete(s.Unstarted, "al_1")
	p = schedule(t, s)
	if len(p.StartPods) != 1 || p.StartPods[0] != "al_1" || len(p.StopPods) != 0 {
		t.Fatalf("al_1 should start into headroom with no eviction: %+v", p)
	}
	s.Pods["al_1"] = PodInfo{Run: "pr_al1", Connected: true}
	busy["al_1"] = true
	emitResourceTrace(t, tf, "StartAlways", s, allIDs, busy, []AgentID{"al_1"}, nil)

	// 5. od_1 finishes work -> becomes idle -> schedule evicts od_1 and starts od_3.
	s.Now = s.Now.Add(time.Second)
	s.Turns = []Turn{s.Turns[1], s.Turns[2]}
	busy["od_1"] = false
	s.Pods["od_1"] = PodInfo{Run: "pr_od1", Connected: true, LastBusy: s.Now.Add(-time.Millisecond)}
	emitResourceTrace(t, tf, "FinishWork", s, allIDs, busy, nil, nil)

	p = schedule(t, s)
	if p.StopPods["od_1"] != StopEvicted || len(p.StartPods) != 1 || p.StartPods[0] != "od_3" {
		t.Fatalf("evict od_1 start od_3: %+v", p)
	}
	delete(s.Pods, "od_1")
	s.Pods["od_3"] = PodInfo{Run: "pr_od3", Connected: true}
	busy["od_3"] = true
	s.Turns[1].State = Running{StartedAt: s.Now}
	emitResourceTrace(t, tf, "StartOnDemand", s, allIDs, busy, []AgentID{"od_3"}, []AgentID{"od_1"})

	// 6. od_2 finishes work (idle), then node shrinks to (4, 4).
	s.Now = s.Now.Add(time.Second)
	s.Turns = []Turn{s.Turns[1]}
	busy["od_2"] = false
	s.Pods["od_2"] = PodInfo{Run: "pr_od2", Connected: true, LastBusy: s.Now.Add(-time.Millisecond)}
	emitResourceTrace(t, tf, "FinishWork", s, allIDs, busy, nil, nil)

	s.Capacity.Allocatable = Resources{CPUMilli: 4, MemoryBytes: 4}
	emitResourceTrace(t, tf, "NodeResize", s, allIDs, busy, nil, nil)

	// 7. Request od_1: node is overbooked (al_1 + od_3 = 4 + idle od_2 = 6 > 4);
	// evicting only od_2 would still leave 4 + 2 = 6 > 4, so Schedule performs ZERO wasted eviction!
	s.Now = s.Now.Add(time.Second)
	s.Turns = append(s.Turns, Turn{ID: "tu_4", Agent: "od_1", From: human, State: Queued{}, CreatedAt: s.Now})
	emitResourceTrace(t, tf, "RequestOnDemand", s, allIDs, busy, nil, nil)

	p = schedule(t, s)
	if len(p.StopPods) != 0 || len(p.StartPods) != 0 || p.Requeue["tu_4"] != WaitCapacity {
		t.Fatalf("expected zero wasted eviction on shrunk node: %+v", p)
	}
	s.Turns[1].State = Queued{Reason: WaitCapacity}

	// 8. od_3 finishes work -> now both od_2 and od_3 are idle; schedule evicts BOTH od_2 and od_3 and starts od_1!
	s.Now = s.Now.Add(2 * time.Second)
	s.Turns = []Turn{s.Turns[1]}
	busy["od_3"] = false
	s.Pods["od_3"] = PodInfo{Run: "pr_od3", Connected: true, LastBusy: s.Now.Add(-time.Millisecond)}
	emitResourceTrace(t, tf, "FinishWork", s, allIDs, busy, nil, nil)

	p = schedule(t, s)
	if p.StopPods["od_2"] != StopEvicted || p.StopPods["od_3"] != StopEvicted || len(p.StartPods) != 1 || p.StartPods[0] != "od_1" {
		t.Fatalf("expected od_2 and od_3 evicted for od_1: %+v", p)
	}
	delete(s.Pods, "od_2")
	delete(s.Pods, "od_3")
	s.Pods["od_1"] = PodInfo{Run: "pr_od1", Connected: true}
	busy["od_1"] = true
	emitResourceTrace(t, tf, "StartOnDemand", s, allIDs, busy, []AgentID{"od_1"}, []AgentID{"od_2", "od_3"})
}
