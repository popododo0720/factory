package domain

import (
	"errors"
	"math"
	"sort"
	"time"
)

// Agent is the one unit of the server. There is no separate "task" type.
//
//	main / lead           Standing{AlwaysOn}   pod always running
//	sub-agent             Standing{OnDemand}   kept; pod only while working
//	minted by a builder   Standing{either}     a new permanent agent
//	disposable            OneTask{task}        deleted when its task is done
type Agent struct {
	ID AgentID
	// Parent is the agent's place in the tree, nil for a root. It is not "who
	// created it": a human may create an agent under any parent. The creator is
	// in the agent_created record.
	Parent       *AgentID
	Name         string
	Harness      HarnessName // any harness registered in the chart values
	Model        string      // opaque to the server; sent to the adapter with every turn
	Instructions string      // sent to the adapter with every turn
	Lifetime     Lifetime
	Grants       Grants
	Spawn        SpawnPolicy
	CreatedAt    time.Time
	DeletedAt    *time.Time // deleted agents stay as a row so their audit records keep a name
}

func (a Agent) deleted() bool { return a.DeletedAt != nil }

// Lifetime is closed. "Disposable and always on" or "disposable without a
// task" cannot be written.
type Lifetime interface{ isLifetime() }

type (
	// Standing lives until someone deletes it.
	Standing struct{ Pod PodMode }
	// OneTask is created together with its task. The server sends Task as its
	// one and only turn and deletes the agent (pod, volume, subtree) as soon as
	// that turn is Done, whatever the outcome. Nobody can send it another turn.
	OneTask struct{ Task string }
)

func (Standing) isLifetime() {}
func (OneTask) isLifetime()  {}

type PodMode string

const (
	AlwaysOn PodMode = "always"    // the pod runs for as long as the agent exists
	OnDemand PodMode = "on_demand" // the pod starts for a turn and is removed when idle
)

func isOneTask(l Lifetime) bool { _, ok := lifetimeValue(l).(OneTask); return ok }

func podMode(l Lifetime) (PodMode, bool) {
	s, ok := lifetimeValue(l).(Standing)
	return s.Pod, ok
}

// Grants is everything an agent's pod is allowed to hold.
// Invariant: for agent-created children, Grants are a subset of the PARENT's;
// human admins may assign independent Grants per tier.
type Grants struct {
	SecretRefs []string // names of labelled Kubernetes Secrets, injected as env
	LoginGroup string   // "" = no login; else it receives a credential from a Login of this group
}

// within reports whether g asks for nothing that parent lacks.
func (g Grants) within(parent Grants) bool {
	have := make(map[string]bool, len(parent.SecretRefs))
	for _, s := range parent.SecretRefs {
		have[s] = true
	}
	for _, s := range g.SecretRefs {
		if !have[s] {
			return false
		}
	}
	return g.LoginGroup == "" || g.LoginGroup == parent.LoginGroup
}

func (g Grants) clone() Grants {
	g.SecretRefs = append([]string(nil), g.SecretRefs...)
	return g
}

// SpawnPolicy is what this agent may create on its own authority.
// Invariants, all enforced by DecideSpawn:
//   - an agent-created child's SpawnPolicy never exceeds its PARENT's;
//   - Standing <= Disposable;
//   - a OneTask agent has Standing: Never.
type SpawnPolicy struct {
	Disposable Permission // one-task helpers
	Standing   Permission // new permanent agents (builder bots)
}

// Permission is ordered: Never < WithApproval < Freely.
type Permission string

const (
	Never        Permission = "no"
	WithApproval Permission = "approval" // each one needs an approver (see Approver)
	Freely       Permission = "yes"
)

// rank orders permissions; -1 for a value that is none of the three.
func (p Permission) rank() int {
	switch p {
	case Never:
		return 0
	case WithApproval:
		return 1
	case Freely:
		return 2
	}
	return -1
}

func minPermission(a, b Permission) Permission {
	if a.rank() <= b.rank() {
		return a
	}
	return b
}

// forKind is the permission that governs creating an agent of that lifetime.
func (s SpawnPolicy) forKind(l Lifetime) Permission {
	if isOneTask(l) {
		return s.Disposable
	}
	return s.Standing
}

// Tree answers ancestry questions. Built from the agents table.
type Tree interface {
	Parent(AgentID) (AgentID, bool)
	IsDescendant(child, ancestor AgentID) bool // strict: an agent is not its own descendant
	Depth(AgentID) int                         // a root is 0
	Children(AgentID) []AgentID
}

// NewTree builds a Tree from the agents table, deleted rows included, so a
// deleted agent keeps its place for reading.
func NewTree(agents map[AgentID]Agent) Tree {
	t := mapTree{parent: map[AgentID]AgentID{}, children: map[AgentID][]AgentID{}}
	for id, a := range agents {
		if a.Parent != nil {
			t.parent[id] = *a.Parent
			t.children[*a.Parent] = append(t.children[*a.Parent], id)
		}
	}
	for _, c := range t.children {
		sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	}
	return t
}

type mapTree struct {
	parent   map[AgentID]AgentID
	children map[AgentID][]AgentID
}

func (t mapTree) Parent(id AgentID) (AgentID, bool) { p, ok := t.parent[id]; return p, ok }

func (t mapTree) IsDescendant(child, ancestor AgentID) bool {
	for i, id := 0, child; i <= len(t.parent); i++ {
		p, ok := t.parent[id]
		if !ok {
			return false
		}
		if p == ancestor {
			return true
		}
		id = p
	}
	return false // a cycle; the store never writes one
}

func (t mapTree) Depth(id AgentID) int {
	d := 0
	for ; d <= len(t.parent); d++ {
		p, ok := t.parent[id]
		if !ok {
			break
		}
		id = p
	}
	return d
}

func (t mapTree) Children(id AgentID) []AgentID {
	return append([]AgentID(nil), t.children[id]...)
}

type Limits struct {
	MaxDepth        int // a root is depth 0
	MaxChildren     int // live children of one agent
	MaxRunningPods  int
	MaxAlwaysOnPods int           // must be < MaxRunningPods, so on-demand work always has room
	SleepAfterIdle  time.Duration // OnDemand pods are removed after this much idle time
}

type Resources struct {
	CPUMilli    int64
	MemoryBytes int64
}

func (r Resources) Zero() bool {
	return r.CPUMilli == 0 && r.MemoryBytes == 0
}

func addSat(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

func mulSat(v, n int64) int64 {
	if v == 0 || n == 0 {
		return 0
	}
	if v == -1 && n == math.MinInt64 || n == -1 && v == math.MinInt64 {
		return math.MaxInt64
	}
	p := v * n
	if p/n != v {
		if (v > 0) == (n > 0) {
			return math.MaxInt64
		}
		return math.MinInt64
	}
	return p
}

func (r Resources) Add(o Resources) Resources {
	return Resources{
		CPUMilli:    addSat(r.CPUMilli, o.CPUMilli),
		MemoryBytes: addSat(r.MemoryBytes, o.MemoryBytes),
	}
}

func (r Resources) Mul(n int64) Resources {
	if n <= 0 {
		return Resources{}
	}
	return Resources{
		CPUMilli:    mulSat(r.CPUMilli, n),
		MemoryBytes: mulSat(r.MemoryBytes, n),
	}
}

func (r Resources) Max(o Resources) Resources {
	return Resources{
		CPUMilli:    max(r.CPUMilli, o.CPUMilli),
		MemoryBytes: max(r.MemoryBytes, o.MemoryBytes),
	}
}

func (r Resources) FitsWithin(cap Resources) bool {
	return r.CPUMilli <= cap.CPUMilli && r.MemoryBytes <= cap.MemoryBytes
}

type ClusterCapacity struct {
	Known            bool
	Allocatable      Resources
	PodCost          Resources
	AlwaysOnHeadroom Resources
}

// Validate checks the limits read from the chart values. Schedule relies on
// MaxAlwaysOnPods < MaxRunningPods.
func (l Limits) Validate() error {
	switch {
	case l.MaxDepth < 0, l.MaxChildren < 0, l.MaxRunningPods < 1, l.MaxAlwaysOnPods < 0, l.SleepAfterIdle < 0:
		return errors.New("limits: values must not be negative and maxRunningPods must be at least 1")
	case l.MaxAlwaysOnPods >= l.MaxRunningPods:
		return errors.New("limits: maxAlwaysOnPods must be less than maxRunningPods")
	}
	return nil
}
