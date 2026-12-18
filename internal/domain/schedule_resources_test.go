package domain

import (
	"math"
	"reflect"
	"testing"
	"time"
)

func TestResourcesArithmetic(t *testing.T) {
	a := Resources{CPUMilli: 250, MemoryBytes: 256 << 20}
	b := Resources{CPUMilli: 100, MemoryBytes: 128 << 20}
	if a.Zero() {
		t.Fatal("non-zero reported Zero")
	}
	if !(Resources{}).Zero() {
		t.Fatal("zero not reported Zero")
	}
	sum := a.Add(b)
	if sum.CPUMilli != 350 || sum.MemoryBytes != (384<<20) {
		t.Fatalf("Add = %+v", sum)
	}
	if got := b.Mul(3); got.CPUMilli != 300 || got.MemoryBytes != (384<<20) {
		t.Fatalf("Mul(3) = %+v", got)
	}
	if got := b.Mul(0); !got.Zero() {
		t.Fatalf("Mul(0) = %+v", got)
	}
	if got := b.Mul(-5); !got.Zero() {
		t.Fatalf("Mul(-5) = %+v", got)
	}
	if got := a.Max(b); got != a {
		t.Fatalf("Max = %+v", got)
	}
	if !(Resources{CPUMilli: 250, MemoryBytes: 100}).FitsWithin(Resources{CPUMilli: 250, MemoryBytes: 100}) {
		t.Fatal("exact boundary failed FitsWithin")
	}
	if (Resources{CPUMilli: 251, MemoryBytes: 100}).FitsWithin(Resources{CPUMilli: 250, MemoryBytes: 100}) {
		t.Fatal("over CPU passed FitsWithin")
	}
	if (Resources{CPUMilli: 250, MemoryBytes: 101}).FitsWithin(Resources{CPUMilli: 250, MemoryBytes: 100}) {
		t.Fatal("over Memory passed FitsWithin")
	}
	big := Resources{CPUMilli: math.MaxInt64 - 10, MemoryBytes: math.MaxInt64 / 2}
	if got := big.Add(Resources{CPUMilli: 100, MemoryBytes: math.MaxInt64}); got.CPUMilli != math.MaxInt64 || got.MemoryBytes != math.MaxInt64 {
		t.Fatalf("Add overflow did not saturate: %+v", got)
	}
	if got := big.Mul(4); got.CPUMilli != math.MaxInt64 || got.MemoryBytes != math.MaxInt64 {
		t.Fatalf("Mul overflow did not saturate: %+v", got)
	}
}

func TestScheduleResourceBoundsCPUVsMemory(t *testing.T) {
	baseAgents := []Agent{
		{ID: "od_1", Name: "od1", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}},
		{ID: "od_2", Name: "od2", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}},
		{ID: "od_3", Name: "od3", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}},
	}
	cost := Resources{CPUMilli: 350, MemoryBytes: 384 << 20} // requests + overhead

	// CPU-bound: 1000m CPU allows 2 pods (700m), 3rd would be 1050m even with plenty of memory.
	s := Snapshot{
		Now:    t0.Add(time.Hour),
		Agents: baseAgents,
		Pods:   map[AgentID]PodInfo{"od_1": {Run: "pr_1", Connected: true}, "od_2": {Run: "pr_2", Connected: true}},
		Turns:  []Turn{{ID: "t1", Agent: "od_1", From: human, State: Running{}}, {ID: "t2", Agent: "od_2", From: human, State: Running{}}, queued("t3", "od_3", human, 1, "")},
		Limits: Limits{MaxDepth: 3, MaxChildren: 4, MaxRunningPods: 10, MaxAlwaysOnPods: 2, SleepAfterIdle: 10 * time.Minute},
		Capacity: ClusterCapacity{
			Known:       true,
			Allocatable: Resources{CPUMilli: 1000, MemoryBytes: 10 << 30},
			PodCost:     cost,
		},
	}
	p := schedule(t, s)
	if len(p.StartPods) != 0 || p.Requeue["t3"] != WaitCapacity {
		t.Fatalf("CPU-bound: %+v", p)
	}

	// Memory-bound: 1000Mi allows 2 pods (768Mi), 3rd would be 1152Mi even with 8 CPU.
	s.Capacity.Allocatable = Resources{CPUMilli: 8000, MemoryBytes: 1000 << 20}
	p = schedule(t, s)
	if len(p.StartPods) != 0 || p.Requeue["t3"] != WaitCapacity {
		t.Fatalf("Memory-bound: %+v", p)
	}

	// Raising both lets od_3 start immediately despite 2 already running.
	s.Capacity.Allocatable = Resources{CPUMilli: 1200, MemoryBytes: 1200 << 20}
	p = schedule(t, s)
	if !reflect.DeepEqual(p.StartPods, []AgentID{"od_3"}) || p.Requeue["t3"] != WaitPod {
		t.Fatalf("sufficient room: %+v", p)
	}
}

func TestScheduleAlwaysOnHeadroomProtected(t *testing.T) {
	al := Agent{ID: "lead", Name: "lead", Harness: "pi", Model: "m", Lifetime: Standing{AlwaysOn}}
	od1 := Agent{ID: "od_1", Name: "od1", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}
	od2 := Agent{ID: "od_2", Name: "od2", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}
	od3 := Agent{ID: "od_3", Name: "od3", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}

	// Total 3 pods worth of resources, 1 pod reserved for AlwaysOn headroom.
	// Lead is temporarily Held (so not started yet). OnDemand can occupy at most 2 pods.
	s := Snapshot{
		Now:       t0.Add(time.Hour),
		Agents:    []Agent{al, od1, od2, od3},
		Managed:   true,
		Unstarted: map[AgentID]Unstarted{"lead": {N: 2, LastEnd: t0.Add(time.Hour - time.Second)}},
		Pods:      map[AgentID]PodInfo{"od_1": {Run: "pr_1", Connected: true}, "od_2": {Run: "pr_2", Connected: true}},
		Turns:     []Turn{{ID: "t1", Agent: "od_1", From: human, State: Running{}}, {ID: "t2", Agent: "od_2", From: human, State: Running{}}, queued("t3", "od_3", human, 1, "")},
		Limits:    Limits{MaxDepth: 3, MaxChildren: 4, MaxRunningPods: 6, MaxAlwaysOnPods: 2, SleepAfterIdle: 10 * time.Minute},
		Capacity: ClusterCapacity{
			Known:            true,
			Allocatable:      Resources{CPUMilli: 1050, MemoryBytes: 1152 << 20},
			PodCost:          Resources{CPUMilli: 350, MemoryBytes: 384 << 20},
			AlwaysOnHeadroom: Resources{CPUMilli: 350, MemoryBytes: 384 << 20},
		},
	}
	p := schedule(t, s)
	if len(p.StartPods) != 0 || p.Requeue["t3"] != WaitCapacity {
		t.Fatalf("OnDemand breached AlwaysOnHeadroom: %+v", p)
	}

	// Once lead is no longer held, AlwaysOn starts immediately using reserved headroom with 0 evictions.
	s.Unstarted = nil
	s.Turns[2].State = Queued{Reason: WaitCapacity}
	p = schedule(t, s)
	if !reflect.DeepEqual(p.StartPods, []AgentID{"lead"}) || len(p.StopPods) != 0 {
		t.Fatalf("AlwaysOn should claim reserved headroom without evicting busy pods: %+v", p)
	}
}

func TestScheduleLongestIdleEvictionAndNoWastedEviction(t *testing.T) {
	al := Agent{ID: "lead", Name: "lead", Harness: "pi", Model: "m", Lifetime: Standing{AlwaysOn}}
	od1 := Agent{ID: "od_1", Name: "od1", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}
	od2 := Agent{ID: "od_2", Name: "od2", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}
	od3 := Agent{ID: "od_3", Name: "od3", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}

	// Allocatable 700m (2 pods). Running: lead (busy), od_1 (busy), od_2 (idle). Wait: cluster shrank!
	// Total currently = 3 pods (1050m > 700m). Incoming od_3 needs od_2 AND another idle pod evicted (impossible since lead & od_1 are busy).
	// Must NOT wastefully evict od_2 cleanly when od_3 still cannot fit!
	s := Snapshot{
		Now:    t0.Add(time.Hour),
		Agents: []Agent{al, od1, od2, od3},
		Pods: map[AgentID]PodInfo{
			"lead": {Run: "pr_lead", Connected: true, LastBusy: t0},
			"od_1": {Run: "pr_1", Connected: true, LastBusy: t0.Add(5 * time.Minute)},
			"od_2": {Run: "pr_2", Connected: true, LastBusy: t0.Add(55 * time.Minute)},
		},
		Turns: []Turn{
			{ID: "t0", Agent: "lead", From: human, State: Running{}},
			{ID: "t1", Agent: "od_1", From: human, State: Running{}},
			queued("t3", "od_3", AgentPrincipal("lead"), 1, ""),
		},
		Limits: Limits{MaxDepth: 3, MaxChildren: 4, MaxRunningPods: 6, MaxAlwaysOnPods: 2, SleepAfterIdle: 10 * time.Minute},
		Capacity: ClusterCapacity{
			Known:            true,
			Allocatable:      Resources{CPUMilli: 700, MemoryBytes: 768 << 20},
			PodCost:          Resources{CPUMilli: 350, MemoryBytes: 384 << 20},
			AlwaysOnHeadroom: Resources{CPUMilli: 350, MemoryBytes: 384 << 20},
		},
	}
	p := schedule(t, s)
	if len(p.StopPods) != 0 || len(p.StartPods) != 0 || p.FailTurns["t3"] != string(WaitCapacity) {
		t.Fatalf("expected zero wasted eviction and WaitCapacity fail: %+v", p)
	}

	// Now od_1 also becomes idle (older than od_2). Both od_1 and od_2 must be evicted so od_3 fits under 700m!
	s.Turns = []Turn{
		{ID: "t0", Agent: "lead", From: human, State: Running{}},
		queued("t3", "od_3", human, 1, ""),
	}
	s.Pods["od_1"] = PodInfo{Run: "pr_1", Connected: true, LastBusy: t0.Add(54 * time.Minute)}
	p = schedule(t, s)
	wantStop := map[AgentID]StopReason{"od_1": StopEvicted, "od_2": StopEvicted}
	if !reflect.DeepEqual(p.StopPods, wantStop) || !reflect.DeepEqual(p.StartPods, []AgentID{"od_3"}) {
		t.Fatalf("expected both idle OnDemand pods evicted for od_3 (never lead): %+v", p)
	}
}

func TestScheduleFallbackWhenCapacityUnknown(t *testing.T) {
	s := snap()
	s.Limits.MaxRunningPods = 2
	s.Capacity = ClusterCapacity{Known: false}
	s.Pods = map[AgentID]PodInfo{"lead": {Run: "pr_l", Connected: true}, "bot": {Run: "pr_b", Connected: true}}
	s.Turns = []Turn{{ID: "t0", Agent: "lead", From: human, State: Running{}}, {ID: "t1", Agent: "bot", From: human, State: Running{}}, queued("t2", "oc", human, 1, "")}
	p := schedule(t, s)
	if len(p.StartPods) != 0 || p.Requeue["t2"] != WaitCapacity {
		t.Fatalf("unknown capacity should still enforce MaxRunningPods: %+v", p)
	}
}
