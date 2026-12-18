package domain

import (
	"reflect"
	"testing"
)

func oneTask(parent AgentID) SpawnRequest {
	return SpawnRequest{Parent: idp(parent), Name: "tmp", Lifetime: OneTask{Task: "fix the test"}}
}

func standing(parent AgentID, m PodMode) SpawnRequest {
	return SpawnRequest{Parent: idp(parent), Name: "child", Lifetime: Standing{m}}
}

func mustAllow(t *testing.T, d SpawnDecision) Agent {
	t.Helper()
	a, ok := d.(SpawnAllowed)
	if !ok {
		t.Fatalf("got %#v, want SpawnAllowed", d)
	}
	return a.Resolved
}

func mustRefuse(t *testing.T, d SpawnDecision, why RefuseReason) {
	t.Helper()
	r, ok := d.(SpawnRefused)
	if !ok {
		t.Fatalf("got %#v, want SpawnRefused{%s}", d, why)
	}
	if r.Why != why || r.Detail == "" {
		t.Fatalf("refused with %s (%q), want %s with a detail", r.Why, r.Detail, why)
	}
}

func TestHumanCreatesRootsAndChildrenAnywhere(t *testing.T) {
	w := world()
	root := SpawnRequest{Name: "r", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}, Grants: &Grants{SecretRefs: []string{"anything"}}}
	a := mustAllow(t, DecideSpawn(human, root, w))
	if a.Parent != nil || a.Spawn != (SpawnPolicy{Never, Never}) {
		t.Fatalf("root: %+v; a root without Spawn gets no/no", a)
	}
	for _, parent := range []AgentID{"lead", "bot", "other", "oc"} {
		mustAllow(t, DecideSpawn(human, standing(parent, OnDemand), w))
	}
}

// §10 stage 5: an agent cannot touch others' subtrees; an agent creates only under itself.
func TestAgentCreatesOnlyUnderItself(t *testing.T) {
	w := world()
	for _, c := range []struct {
		by     AgentID
		parent *AgentID
	}{
		{"bot", idp("lead")}, {"bot", idp("other")}, {"lead", idp("other")}, {"lead", idp("bot")}, {"lead", nil},
	} {
		req := standing("x", OnDemand)
		req.Parent = c.parent
		mustRefuse(t, DecideSpawn(AgentPrincipal(c.by), req, w), RefuseNotYourSubtree)
	}
	mustRefuse(t, DecideSpawn(AgentPrincipal("ghost"), standing("ghost", OnDemand), w), RefuseParentGone)
	mustRefuse(t, DecideSpawn(SystemPrincipal(), standing("lead", OnDemand), w), RefuseNotPermitted)
	mustRefuse(t, DecideSpawn(SystemPrincipal(), oneTask("lead"), w), RefuseNotPermitted)
	sysEval := SpawnRequest{Name: "sealed-eval", Harness: "pi", Model: "sonnet", Lifetime: OneTask{Task: "eval"}}
	if got := mustAllow(t, DecideSpawn(SystemPrincipal(), sysEval, w)); got.Parent != nil || !isOneTask(got.Lifetime) {
		t.Fatalf("system root one_task: %+v", got)
	}
	mustRefuse(t, DecideSpawn(Principal{}, standing("lead", OnDemand), w), RefuseNotPermitted)
}

func TestGrantsWithinParent(t *testing.T) {
	w := world()
	by := AgentPrincipal("bot")
	req := standing("bot", OnDemand)
	req.Grants = &Grants{SecretRefs: []string{"npm"}} // the lead has it, bot does not
	mustRefuse(t, DecideSpawn(by, req, w), RefuseGrantsExceed)
	req.Grants = &Grants{LoginGroup: "other-group"}
	mustRefuse(t, DecideSpawn(by, req, w), RefuseGrantsExceed)

	hreq := standing("bot", OnDemand)
	hreq.Harness, hreq.Model = "claude-code", "sonnet"
	hreq.Grants = &Grants{SecretRefs: []string{"npm"}, LoginGroup: "other-group"}
	a := mustAllow(t, DecideSpawn(human, hreq, w))
	if a.Harness != "claude-code" || a.Model != "sonnet" || a.Grants.LoginGroup != "other-group" ||
		!reflect.DeepEqual(a.Grants.SecretRefs, []string{"npm"}) {
		t.Fatalf("human independent grants: %+v", a)
	}

	inh := standing("bot", OnDemand)
	b := mustAllow(t, DecideSpawn(human, inh, w))
	if b.Grants.LoginGroup != "team" || !reflect.DeepEqual(b.Grants.SecretRefs, []string{"gh"}) {
		t.Fatalf("human inherited grants: %+v", b.Grants)
	}

	one := oneTask("bot")
	one.Grants = &Grants{SecretRefs: []string{"gh"}}
	mustAllow(t, DecideSpawn(human, one, w))
}

func TestSpawnPolicyWithinParent(t *testing.T) {
	w := world()
	req := oneTask("bot")
	req.Spawn = &SpawnPolicy{Disposable: Freely, Standing: Never}
	mustRefuse(t, DecideSpawn(AgentPrincipal("bot"), req, w), RefuseSpawnExceeds)

	for _, parent := range []AgentID{"bot", "oc"} {
		hreq := standing(parent, OnDemand)
		hreq.Spawn = &SpawnPolicy{Disposable: Freely, Standing: Never}
		a := mustAllow(t, DecideSpawn(human, hreq, w))
		if a.Spawn != (SpawnPolicy{Disposable: Freely, Standing: Never}) {
			t.Fatalf("human spawn under %s: %+v", parent, a.Spawn)
		}
	}
}

func TestApproveSpawnStillEnforcesMonotonicGrantsAndSpawn(t *testing.T) {
	w := world()
	req := oneTask("bot")
	req.Grants = &Grants{SecretRefs: []string{"npm"}}
	ap := Approval{ID: "ap_g", By: "bot", ByTurn: "tu_b", Approver: AgentPrincipal("lead"), Request: req, State: ApprovalPending}
	mustRefuse(t, ApproveSpawn(human, ap, w), RefuseGrantsExceed)

	req.Grants = &Grants{SecretRefs: []string{"gh"}, LoginGroup: "other-group"}
	ap.Request = req
	mustRefuse(t, ApproveSpawn(human, ap, w), RefuseGrantsExceed)

	req = oneTask("bot")
	req.Spawn = &SpawnPolicy{Disposable: Freely, Standing: Never}
	ap.Request = req
	mustRefuse(t, ApproveSpawn(human, ap, w), RefuseSpawnExceeds)
}

// Review 4-5 #3: Standing <= Disposable, or "create, ask, delete" skips approval.
func TestStandingNotAboveDisposable(t *testing.T) {
	w := world()
	req := standing("lead", OnDemand)
	req.Spawn = &SpawnPolicy{Disposable: WithApproval, Standing: Freely}
	mustRefuse(t, DecideSpawn(human, req, w), RefuseSpawnExceeds)
	req.Spawn = &SpawnPolicy{Disposable: Freely, Standing: WithApproval}
	mustAllow(t, DecideSpawn(human, req, w))
}

func TestOneTaskMintsNoStandingAgents(t *testing.T) {
	w := world()
	req := oneTask("lead")
	req.Spawn = &SpawnPolicy{Disposable: Freely, Standing: Freely}
	mustRefuse(t, DecideSpawn(human, req, w), RefuseSpawnExceeds)

	a := mustAllow(t, DecideSpawn(human, oneTask("lead"), w)) // inherits yes/yes
	if a.Spawn != (SpawnPolicy{Disposable: Freely, Standing: Never}) {
		t.Fatalf("inherited spawn %+v, want yes/no", a.Spawn)
	}

	tmp := Agent{ID: "tmp", Parent: idp("lead"), Name: "tmp", Harness: "pi", Model: "m1",
		Lifetime: OneTask{"t"}, Spawn: SpawnPolicy{Disposable: Freely, Standing: Never}}
	w = with(w, tmp)
	mustRefuse(t, DecideSpawn(human, standing("tmp", OnDemand), w), RefuseParentIsOneTask)
	mustRefuse(t, DecideSpawn(AgentPrincipal("tmp"), standing("tmp", OnDemand), w), RefuseParentIsOneTask)
	mustAllow(t, DecideSpawn(AgentPrincipal("tmp"), oneTask("tmp"), w))
}

// §10 stage 5: an unregistered harness is refused, for the human too.
func TestHarnessMustBeRegistered(t *testing.T) {
	w := world()
	req := standing("lead", OnDemand)
	req.Harness, req.Model = "homebrew", "x"
	mustRefuse(t, DecideSpawn(human, req, w), RefuseUnknownHarness)
	req.Harness = "claude-code"
	mustAllow(t, DecideSpawn(human, req, w))
}

// Review 4-5 #13: what a request leaves out comes from the parent.
func TestDefaultsFromParent(t *testing.T) {
	w := world()
	req := standing("lead", OnDemand)
	req.Instructions = "be brief"
	a := mustAllow(t, DecideSpawn(AgentPrincipal("lead"), req, w))
	want := Agent{Parent: idp("lead"), Name: "child", Harness: "pi", Model: "m1", Instructions: "be brief",
		Lifetime: Standing{OnDemand}, Grants: Grants{SecretRefs: []string{"gh", "npm"}, LoginGroup: "team"},
		Spawn: SpawnPolicy{Disposable: Freely, Standing: Freely}}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("resolved\n %+v\nwant\n %+v", a, want)
	}
	a.Grants.SecretRefs[0] = "changed"
	if w.Agents["lead"].Grants.SecretRefs[0] != "gh" {
		t.Fatal("resolved grants share the parent's slice")
	}

	other := standing("lead", OnDemand)
	other.Harness, other.Model = "claude-code", "sonnet"
	if a := mustAllow(t, DecideSpawn(human, other, w)); a.Harness != "claude-code" || a.Model != "sonnet" {
		t.Fatalf("child naming harness and model: %+v", a)
	}
}

// The wire conversion checks a request's shape (internal/api); what is left
// for DecideSpawn is what needs the World.
func TestRootDefaults(t *testing.T) {
	w := world()
	a := mustAllow(t, DecideSpawn(human, SpawnRequest{Name: "r", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}}, w))
	if a.Grants.SecretRefs != nil || a.Grants.LoginGroup != "" || a.Spawn != (SpawnPolicy{Never, Never}) {
		t.Fatalf("root without grants and spawn: %+v", a)
	}
	mustRefuse(t, DecideSpawn(human, SpawnRequest{Name: "r", Model: "m", Lifetime: Standing{OnDemand}}, w), RefuseUnknownHarness)
}

// A pointer to a variant is the same lifetime as the value (review r1).
func TestPointerLifetimes(t *testing.T) {
	w := world()
	req := oneTask("lead")
	req.Lifetime = &OneTask{Task: "x"}
	a := mustAllow(t, DecideSpawn(human, req, w))
	if a.Lifetime != (OneTask{Task: "x"}) || a.Spawn.Standing != Never {
		t.Fatalf("resolved %+v; want the value form and Standing no", a)
	}
	tmp := Agent{ID: "tmp", Parent: idp("lead"), Harness: "pi", Model: "m1", Lifetime: &OneTask{"t"}}
	w = with(w, tmp)
	if CanAct(human, tmp, ActSend, w.Tree) {
		t.Fatal("a second turn to a *OneTask agent")
	}
	mustRefuse(t, DecideSpawn(human, standing("tmp", OnDemand), w), RefuseParentIsOneTask)
	ao := standing("lead", AlwaysOn)
	ao.Lifetime = &Standing{AlwaysOn}
	w.AlwaysOnPods = w.Limits.MaxAlwaysOnPods
	mustRefuse(t, DecideSpawn(human, ao, w), RefuseAlwaysOnLimit)
}

// Review 4-5 #6: always-on agents never outnumber MaxAlwaysOnPods.
func TestMaxAlwaysOnPods(t *testing.T) {
	w := world()
	mustAllow(t, DecideSpawn(human, standing("lead", AlwaysOn), w))
	w.AlwaysOnPods = w.Limits.MaxAlwaysOnPods
	mustRefuse(t, DecideSpawn(human, standing("lead", AlwaysOn), w), RefuseAlwaysOnLimit)
	mustAllow(t, DecideSpawn(human, standing("lead", OnDemand), w))
}

func TestDepthAndChildLimits(t *testing.T) {
	w := world()
	w.Limits.MaxDepth = 1
	mustAllow(t, DecideSpawn(human, standing("lead", OnDemand), w))
	mustRefuse(t, DecideSpawn(human, standing("bot", OnDemand), w), RefuseDepthLimit)

	w = world()
	w.Limits.MaxChildren = 1
	mustRefuse(t, DecideSpawn(human, standing("lead", OnDemand), w), RefuseChildrenLimit)
	gone := w.Agents["bot"]
	gone.DeletedAt = &t0
	w = with(w, gone)
	mustAllow(t, DecideSpawn(human, standing("lead", OnDemand), w)) // deleted children do not count
	mustRefuse(t, DecideSpawn(human, standing("bot", OnDemand), w), RefuseParentGone)
}

func TestCreatorPermission(t *testing.T) {
	w := world()
	mustAllow(t, DecideSpawn(AgentPrincipal("lead"), oneTask("lead"), w))
	mustAllow(t, DecideSpawn(AgentPrincipal("lead"), standing("lead", OnDemand), w))

	d, ok := DecideSpawn(AgentPrincipal("bot"), oneTask("bot"), w).(SpawnNeedsApproval)
	if !ok || d.Approver != AgentPrincipal("lead") || d.Resolved.Name != "tmp" {
		t.Fatalf("bot one-task: %#v, want approval by lead", d)
	}
	mustRefuse(t, DecideSpawn(AgentPrincipal("bot"), standing("bot", OnDemand), w), RefuseNotPermitted)
	mustRefuse(t, DecideSpawn(AgentPrincipal("oc"), oneTask("oc"), w), RefuseNotPermitted)

	// A request that breaks a rule is refused at once, not sent for approval.
	bad := oneTask("bot")
	bad.Grants = &Grants{SecretRefs: []string{"npm"}}
	mustRefuse(t, DecideSpawn(AgentPrincipal("bot"), bad, w), RefuseGrantsExceed)
}

// Review 4-5 #2 and §10 stage 5: a bot that needs approval creates a child with
// the same permission; that child's requests are still approved by the lead.
func TestApproverIsNearestFreeStandingAncestor(t *testing.T) {
	w := world()
	twin := mustAllow(t, DecideSpawn(human, standing("bot", OnDemand), w)) // inherits approval/no
	twin.ID = "twin"
	w = with(w, twin)
	if got := Approver("twin", OneTask{}, w); got != AgentPrincipal("lead") {
		t.Fatalf("approver of twin = %#v, want lead (not bot)", got)
	}
	d, ok := DecideSpawn(AgentPrincipal("twin"), oneTask("twin"), w).(SpawnNeedsApproval)
	if !ok || d.Approver != AgentPrincipal("lead") {
		t.Fatalf("twin one-task: %#v", d)
	}

	// Nobody above holds Freely: the human approves.
	weak := w.Agents["lead"]
	weak.Spawn = SpawnPolicy{Disposable: Freely, Standing: WithApproval}
	if got := Approver("bot", Standing{}, with(w, weak)); !got.IsUser() {
		t.Fatalf("standing approver of bot = %#v, want the human", got)
	}
	if got := Approver("lead", OneTask{}, w); !got.IsUser() {
		t.Fatalf("approver of a root = %#v, want the human", got)
	}
	// A OneTask ancestor is never the approver, even with Disposable Freely.
	tmp := Agent{ID: "tmp", Parent: idp("other"), Name: "tmp", Harness: "pi", Model: "m1",
		Lifetime: OneTask{"t"}, Spawn: SpawnPolicy{Disposable: Freely, Standing: Never}}
	sub := Agent{ID: "sub", Parent: idp("tmp"), Name: "sub", Harness: "pi", Model: "m1",
		Lifetime: OneTask{"s"}, Spawn: SpawnPolicy{Disposable: WithApproval, Standing: Never}}
	w = with(w, tmp, sub)
	if got := Approver("sub", OneTask{}, w); got != AgentPrincipal("other") {
		t.Fatalf("approver of sub = %#v, want other", got)
	}
}

func TestCanDecide(t *testing.T) {
	a := Approval{By: "bot", Approver: AgentPrincipal("lead"), State: ApprovalPending}
	for _, c := range []struct {
		by   Principal
		want bool
	}{
		{AgentPrincipal("lead"), true},
		{UserPrincipal("dv_phone"), true},
		{AgentPrincipal("bot"), false},
		{AgentPrincipal("other"), false},
		{SystemPrincipal(), false},
		{Principal{}, false},
	} {
		if got := CanDecide(c.by, a); got != c.want {
			t.Errorf("CanDecide(%#v) = %v", c.by, got)
		}
	}
	toHuman := Approval{By: "bot", Approver: theHuman, State: ApprovalPending}
	if CanDecide(AgentPrincipal("lead"), toHuman) || !CanDecide(human, toHuman) {
		t.Error("an approval addressed to the human")
	}
}

// Review 4-5 #9: an approval lives only with the requesting turn and is
// checked again, against the world as it is then, when it is approved.
func TestApproveSpawnRechecks(t *testing.T) {
	w := world()
	a := Approval{ID: "ap_1", By: "bot", ByTurn: "tu_b", Approver: AgentPrincipal("lead"),
		Request: oneTask("bot"), State: ApprovalPending}

	got := mustAllow(t, ApproveSpawn(AgentPrincipal("lead"), a, w))
	if got.Name != "tmp" || *got.Parent != "bot" {
		t.Fatalf("approved %+v", got)
	}
	mustAllow(t, ApproveSpawn(human, a, w))
	mustRefuse(t, ApproveSpawn(AgentPrincipal("bot"), a, w), RefuseNotPermitted)

	byTurn := Turn{ID: "tu_b", Agent: "bot", State: Running{StartedAt: t0}}
	if !a.Live(byTurn) {
		t.Fatal("pending approval with a running turn is not live")
	}
	ptr := byTurn
	ptr.State = &Running{StartedAt: t0}
	if !a.Live(ptr) {
		t.Fatal("*Running is not running")
	}
	for _, s := range []TurnState{Done{Outcome: Aborted}, Queued{}, &Done{}, nil} {
		dead := byTurn
		dead.State = s
		if a.Live(dead) {
			t.Fatalf("approval live while its turn is %#v", s)
		}
	}
	other := byTurn
	other.ID = "tu_other"
	notMine := byTurn
	notMine.Agent = "lead"
	decided := a
	decided.State = ApprovalDenied
	if a.Live(other) || a.Live(notMine) || decided.Live(byTurn) {
		t.Fatal("live with another turn, another agent's turn, or after a decision")
	}

	gone := w.Agents["bot"]
	gone.DeletedAt = &t0
	mustRefuse(t, ApproveSpawn(human, a, with(w, gone)), RefuseParentGone)

	ao := a
	ao.Request = standing("bot", AlwaysOn)
	ao.Request.Name = "ao"
	lifted := w.Agents["bot"]
	lifted.Spawn = SpawnPolicy{Disposable: WithApproval, Standing: WithApproval}
	w2 := with(w, lifted)
	w2.AlwaysOnPods = w2.Limits.MaxAlwaysOnPods
	mustRefuse(t, ApproveSpawn(human, ao, w2), RefuseAlwaysOnLimit)

	// The lead lost its "yes": the approver is now the human, not the lead.
	weaker := w.Agents["lead"]
	weaker.Spawn = SpawnPolicy{Disposable: WithApproval, Standing: WithApproval}
	w3 := with(w, weaker)
	mustRefuse(t, ApproveSpawn(AgentPrincipal("lead"), a, w3), RefuseNotPermitted)
	mustAllow(t, ApproveSpawn(human, a, w3))

	// The requester lost the permission altogether.
	never := w.Agents["bot"]
	never.Spawn = SpawnPolicy{Disposable: Never, Standing: Never}
	mustRefuse(t, ApproveSpawn(human, a, with(w, never)), RefuseNotPermitted)
}

func TestNameUniqueAmongSiblings(t *testing.T) {
	w := world()
	req := standing("lead", OnDemand)
	req.Name = "bot"
	mustRefuse(t, DecideSpawn(human, req, w), RefuseNameTaken)
	req.Parent = idp("other")
	mustAllow(t, DecideSpawn(human, req, w)) // another parent
	root := SpawnRequest{Name: "lead", Harness: "pi", Model: "m", Lifetime: Standing{OnDemand}, Grants: &Grants{}}
	mustRefuse(t, DecideSpawn(human, root, w), RefuseNameTaken)
	gone := w.Agents["bot"]
	gone.DeletedAt = &t0
	req.Parent = idp("lead")
	mustAllow(t, DecideSpawn(human, req, with(w, gone))) // a deleted agent frees its name
}
