package domain

import "time"

// SpawnRequest is what a human or an agent sends to create an agent.
type SpawnRequest struct {
	Parent       *AgentID
	Name         string
	Harness      HarnessName // "" = the parent's (a root must name one)
	Model        string      // "" = the parent's (a root, or a child on another harness, must name one)
	Instructions string
	Lifetime     Lifetime
	Grants       *Grants      // nil = the parent's (a root must give them)
	Spawn        *SpawnPolicy // nil = the parent's, capped by the invariants; a root gets Never/Never
}

// World is what the creation rules look at.
type World struct {
	Tree         Tree
	Agents       map[AgentID]Agent
	Registered   map[HarnessName]bool
	AlwaysOnPods int // agents that are Standing{AlwaysOn} right now
	Limits       Limits
}

// SpawnDecision is closed: create now, wait for an approver, or refuse.
type SpawnDecision interface{ isSpawnDecision() }

type (
	SpawnAllowed struct{ Resolved Agent } // defaults filled in; ID and CreatedAt are the store's
	// SpawnNeedsApproval carries the agent that approval would create, so the
	// request can be shown to the approver as it will be performed.
	SpawnNeedsApproval struct {
		Approver Principal
		Resolved Agent
	}
	SpawnRefused struct {
		Why    RefuseReason
		Detail string // for a log line; clients show their own text per reason
	}
)

func (SpawnAllowed) isSpawnDecision()       {}
func (SpawnNeedsApproval) isSpawnDecision() {}
func (SpawnRefused) isSpawnDecision()       {}

// RefuseReason is closed, so a client can say why in its own words.
type RefuseReason string

const (
	RefuseNotYourSubtree  RefuseReason = "not_your_subtree"   // an agent may create only under itself
	RefuseParentGone      RefuseReason = "parent_gone"        // parent missing or deleted
	RefuseParentIsOneTask RefuseReason = "parent_is_one_task" // a disposable agent has no standing children
	RefuseUnknownHarness  RefuseReason = "unknown_harness"    // not registered in the chart values
	RefuseGrantsExceed    RefuseReason = "grants_exceed"      // a secret or login group the parent (or creator) lacks
	RefuseSpawnExceeds    RefuseReason = "spawn_exceeds"      // more creation rights than the parent, Standing above Disposable, or Standing on a one-task agent
	RefuseNotPermitted    RefuseReason = "not_permitted"      // the creator's permission for this kind is "no", or the decider may no longer approve
	RefuseAlwaysOnLimit   RefuseReason = "always_on_limit"
	RefuseDepthLimit      RefuseReason = "depth_limit"
	RefuseChildrenLimit   RefuseReason = "children_limit"
	RefuseNameTaken       RefuseReason = "name_taken" // among the same parent's live children (or among roots)
	// RefuseInvalid: the request itself is malformed (no name, no lifetime, a
	// root without harness, model or grants, …); Detail names the field. The
	// API answers it as ErrInvalid.
	RefuseInvalid RefuseReason = "invalid"
)

func refuse(why RefuseReason, detail string) SpawnDecision {
	return SpawnRefused{Why: why, Detail: detail}
}

// DecideSpawn is the one place that holds the creation rules:
//   - a human may create roots and children anywhere; an agent only under itself;
//   - the harness must be registered;
//   - Grants and SpawnPolicy obey the invariants, checked against the PARENT
//     (an agent creates only under itself, so that is also the creator);
//   - a OneTask parent may only have OneTask children (anything else would die with it);
//   - Lifetime OneTask -> the creator's Spawn.Disposable applies, Standing -> Spawn.Standing;
//   - Standing{AlwaysOn} is refused when AlwaysOnPods >= Limits.MaxAlwaysOnPods;
//   - depth and child-count limits;
//   - the name is unique among the parent's live children (or among roots).
//
// Every validity rule is checked before the permission, so a request that
// would be refused is refused at once and never sent for approval. It is
// called again at approval time, against the tree as it is then (ApproveSpawn).
func DecideSpawn(by Principal, req SpawnRequest, w World) SpawnDecision {
	var creator AgentID
	switch {
	case by.IsUser():
	case by.kind == principalAgent:
		creator = by.agent
		if a, ok := w.Agents[creator]; !ok || a.deleted() {
			return refuse(RefuseParentGone, "the creating agent does not exist")
		}
		if req.Parent == nil || *req.Parent != creator {
			return refuse(RefuseNotYourSubtree, "an agent may only create agents under itself")
		}
	default:
		return refuse(RefuseNotPermitted, "only the human or an agent may create agents")
	}

	if req.Name == "" {
		return refuse(RefuseInvalid, "name: required")
	}
	if req.Lifetime == nil {
		return refuse(RefuseInvalid, "lifetime: required")
	}
	switch l := req.Lifetime.(type) {
	case Standing:
		if l.Pod != AlwaysOn && l.Pod != OnDemand {
			return refuse(RefuseInvalid, "lifetime.pod: must be always or on_demand")
		}
	case OneTask:
		if l.Task == "" {
			return refuse(RefuseInvalid, "lifetime.task: required")
		}
	}

	res := Agent{
		Parent:       req.Parent,
		Name:         req.Name,
		Harness:      req.Harness,
		Model:        req.Model,
		Instructions: req.Instructions,
		Lifetime:     req.Lifetime,
	}
	var parent *Agent
	if req.Parent != nil {
		p, ok := w.Agents[*req.Parent]
		if !ok || p.deleted() {
			return refuse(RefuseParentGone, "the parent does not exist")
		}
		parent = &p
		pid := p.ID
		res.Parent = &pid
	}

	// Harness and model.
	if res.Harness == "" {
		if parent == nil {
			return refuse(RefuseInvalid, "harness: required for a root")
		}
		res.Harness = parent.Harness
	}
	if !w.Registered[res.Harness] {
		return refuse(RefuseUnknownHarness, "harness "+string(res.Harness)+" is not registered")
	}
	if res.Model == "" {
		if parent == nil || parent.Harness != res.Harness {
			return refuse(RefuseInvalid, "model: required for a root or for a harness other than the parent's")
		}
		res.Model = parent.Model
	}

	// Grants.
	switch {
	case req.Grants != nil:
		res.Grants = req.Grants.clone()
		if parent != nil && !res.Grants.within(parent.Grants) {
			return refuse(RefuseGrantsExceed, "grants exceed the parent's")
		}
	case parent == nil:
		return refuse(RefuseInvalid, "grants: required for a root")
	default:
		res.Grants = parent.Grants.clone()
	}

	// Spawn policy.
	if req.Spawn != nil {
		res.Spawn = *req.Spawn
		if res.Spawn.Disposable.rank() < 0 || res.Spawn.Standing.rank() < 0 {
			return refuse(RefuseInvalid, "spawn: permissions must be no, approval or yes")
		}
		if parent != nil && (res.Spawn.Disposable.rank() > parent.Spawn.Disposable.rank() ||
			res.Spawn.Standing.rank() > parent.Spawn.Standing.rank()) {
			return refuse(RefuseSpawnExceeds, "spawn permissions exceed the parent's")
		}
		if res.Spawn.Standing.rank() > res.Spawn.Disposable.rank() {
			return refuse(RefuseSpawnExceeds, "the standing permission may not exceed the disposable one")
		}
		if isOneTask(res.Lifetime) && res.Spawn.Standing != Never {
			return refuse(RefuseSpawnExceeds, "a one-task agent may not create standing agents")
		}
	} else {
		if parent != nil {
			res.Spawn = parent.Spawn
		} else {
			res.Spawn = SpawnPolicy{Disposable: Never, Standing: Never}
		}
		res.Spawn.Standing = minPermission(res.Spawn.Standing, res.Spawn.Disposable)
		if isOneTask(res.Lifetime) {
			res.Spawn.Standing = Never
		}
	}

	// Tree shape and limits.
	if parent != nil {
		if isOneTask(parent.Lifetime) && !isOneTask(res.Lifetime) {
			return refuse(RefuseParentIsOneTask, "a one-task agent may only have one-task children")
		}
		if w.Tree.Depth(parent.ID)+1 > w.Limits.MaxDepth {
			return refuse(RefuseDepthLimit, "the tree would be deeper than maxDepth")
		}
		live := 0
		for _, c := range w.Tree.Children(parent.ID) {
			if a, ok := w.Agents[c]; ok && !a.deleted() {
				live++
			}
		}
		if live >= w.Limits.MaxChildren {
			return refuse(RefuseChildrenLimit, "the parent already has maxChildren children")
		}
	}
	for _, a := range w.Agents {
		if !a.deleted() && a.Name == res.Name && sameParent(a.Parent, res.Parent) {
			return refuse(RefuseNameTaken, "name "+res.Name+" is taken")
		}
	}
	if m, ok := podMode(res.Lifetime); ok && m == AlwaysOn && w.AlwaysOnPods >= w.Limits.MaxAlwaysOnPods {
		return refuse(RefuseAlwaysOnLimit, "maxAlwaysOnPods always-on agents exist already")
	}

	// Permission. The human holds every permission.
	if by.IsUser() {
		return SpawnAllowed{Resolved: res}
	}
	switch w.Agents[creator].Spawn.forKind(res.Lifetime) {
	case Freely:
		return SpawnAllowed{Resolved: res}
	case WithApproval:
		return SpawnNeedsApproval{Approver: Approver(creator, res.Lifetime, w), Resolved: res}
	}
	return refuse(RefuseNotPermitted, "the creating agent may not create this kind of agent")
}

// Approver finds who must approve a request of the given kind from `by`:
// the nearest strict ancestor that is Standing and itself holds Freely for
// that kind; the human when there is none.
//
// Not "the direct parent": a bot that needs approval can create a child with
// the same permission, and would then be approving its own requests.
func Approver(by AgentID, kind Lifetime, w World) Principal {
	id := by
	for i := 0; i <= len(w.Agents); i++ {
		p, ok := w.Tree.Parent(id)
		if !ok {
			break
		}
		a, ok := w.Agents[p]
		if ok && !a.deleted() && !isOneTask(a.Lifetime) && a.Spawn.forKind(kind) == Freely {
			return AgentPrincipal(p)
		}
		id = p
	}
	return theHuman
}

// Approval is a spawn waiting for an approver. On approve the server performs
// the original request as the requester; the approver never re-types it.
type Approval struct {
	ID        ApprovalID
	By        AgentID
	ByTurn    TurnID // the requester's running turn; the request lives only as long as it
	Approver  Principal
	Request   SpawnRequest
	State     ApprovalState
	CreatedAt time.Time
	Decision  *ApprovalDecision // nil while pending
}

// ApprovalDecision: who ended the request. By is the approver, the human who
// decided in its place, or SystemPrincipal for a cancellation.
type ApprovalDecision struct {
	By     Principal
	At     time.Time
	Reason string
}

type ApprovalState string

const (
	ApprovalPending   ApprovalState = "pending"
	ApprovalApproved  ApprovalState = "approved"
	ApprovalDenied    ApprovalState = "denied"
	ApprovalCancelled ApprovalState = "cancelled" // ByTurn ended, or By or an ancestor was deleted
)

// CanDecide: the named approver may decide, and so may the human, always.
// Nobody else.
func CanDecide(by Principal, a Approval) bool {
	if by.IsUser() {
		return true
	}
	return by.kind == principalAgent && a.Approver.kind == principalAgent && by.agent == a.Approver.agent
}

// Live reports whether a pending approval may still be decided: it lives only
// while the requester's turn runs. A dead one is cancelled (Schedule rule 7),
// not approved.
func (a Approval) Live(byTurn TurnState) bool {
	_, running := byTurn.(Running)
	return a.State == ApprovalPending && running
}

// ApproveSpawn is what approving `a` by `decider` does now. The server first
// checks CanDecide (else ErrForbidden) and Live (else it cancels). Then
// DecideSpawn runs again as the requester against the world as it is now, so a
// parent deleted or a limit reached in the meantime turns the approve into a
// refusal. If the request still needs approval, the decider must be the
// approver it names now, or the human: an approver that lost its "yes" may no
// longer approve. SpawnAllowed: create Resolved. SpawnRefused: nothing is
// created; the reason goes into spawn_decided.
func ApproveSpawn(decider Principal, a Approval, w World) SpawnDecision {
	if !CanDecide(decider, a) {
		return refuse(RefuseNotPermitted, "only the approver or the human may decide this request")
	}
	switch d := DecideSpawn(AgentPrincipal(a.By), a.Request, w).(type) {
	case SpawnNeedsApproval:
		if !CanDecide(decider, Approval{Approver: d.Approver}) {
			return refuse(RefuseNotPermitted, "the approver has changed")
		}
		return SpawnAllowed{Resolved: d.Resolved}
	default:
		return d
	}
}

func sameParent(a, b *AgentID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
