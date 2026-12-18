package domain

import (
	"reflect"
	"testing"
)

// §10 stage 5: nobody touches another's subtree; asking a OneTask agent is refused.
func TestCanAct(t *testing.T) {
	tmp := Agent{ID: "tmp", Parent: idp("bot"), Name: "tmp", Lifetime: OneTask{"t"}}
	gone := Agent{ID: "gone", Parent: idp("bot"), Name: "gone", Lifetime: Standing{OnDemand}, DeletedAt: &t0}
	w := with(world(), tmp, gone)
	a := func(id AgentID) Agent { return w.Agents[id] }

	type c struct {
		by     Principal
		target AgentID
		act    Action
		want   bool
	}
	cases := []c{
		// the human: everything but a second turn to a OneTask agent
		{human, "lead", ActManage, true}, {human, "oc", ActSend, true},
		{human, "tmp", ActRead, true}, {human, "tmp", ActManage, true}, {human, "tmp", ActSend, false},
		// an agent: read itself and below, send/manage strictly below
		{AgentPrincipal("lead"), "lead", ActRead, true},
		{AgentPrincipal("lead"), "lead", ActSend, false},
		{AgentPrincipal("lead"), "lead", ActManage, false},
		{AgentPrincipal("lead"), "bot", ActSend, true},
		{AgentPrincipal("lead"), "bot", ActManage, true},
		{AgentPrincipal("lead"), "tmp", ActRead, true},
		{AgentPrincipal("lead"), "tmp", ActManage, true},
		{AgentPrincipal("lead"), "tmp", ActSend, false},
		{AgentPrincipal("bot"), "tmp", ActSend, false},
		{AgentPrincipal("bot"), "lead", ActRead, false},
		{AgentPrincipal("bot"), "lead", ActSend, false},
		{AgentPrincipal("lead"), "other", ActRead, false},
		{AgentPrincipal("lead"), "oc", ActSend, false},
		{AgentPrincipal("other"), "bot", ActManage, false},
		// a deleted agent can still be read, nothing else
		{AgentPrincipal("lead"), "gone", ActRead, true},
		{AgentPrincipal("lead"), "gone", ActSend, false},
		{human, "gone", ActManage, false},
		// nobody, and unknown actions
		{Principal{}, "lead", ActRead, false},
		{human, "lead", Action(99), false},
		{SystemPrincipal(), "lead", ActSend, true},
		{SystemPrincipal(), "tmp", ActSend, false},
		// ActReport: direct non-OneTask non-deleted parent only
		{AgentPrincipal("bot"), "lead", ActReport, true},
		{AgentPrincipal("lead"), "bot", ActReport, false},
		{AgentPrincipal("lead"), "lead", ActReport, false},
		{AgentPrincipal("bot"), "other", ActReport, false},
		{AgentPrincipal("oc"), "lead", ActReport, false},
		{AgentPrincipal("tmp"), "bot", ActReport, true},
		{AgentPrincipal("bot"), "tmp", ActReport, false},
		{AgentPrincipal("gone"), "bot", ActReport, true},
		{human, "lead", ActReport, false},
		{SystemPrincipal(), "lead", ActReport, false},
		{Principal{}, "lead", ActReport, false},
	}
	sub := Agent{ID: "sub", Parent: idp("tmp"), Name: "sub", Lifetime: OneTask{"t2"}}
	grand := Agent{ID: "grand", Parent: idp("bot"), Name: "grand", Lifetime: Standing{OnDemand}}
	goneParent := Agent{ID: "goneParent", Parent: idp("lead"), Name: "gp", Lifetime: Standing{OnDemand}, DeletedAt: &t0}
	childOfGone := Agent{ID: "cog", Parent: idp("goneParent"), Name: "cog", Lifetime: Standing{OnDemand}}
	w = with(w, sub, grand, goneParent, childOfGone)
	cases = append(cases,
		c{AgentPrincipal("sub"), "tmp", ActReport, false},
		c{AgentPrincipal("grand"), "lead", ActReport, false},
		c{AgentPrincipal("grand"), "bot", ActReport, true},
		c{AgentPrincipal("cog"), "goneParent", ActReport, false},
	)
	for _, c := range cases {
		if got := CanAct(c.by, a(c.target), c.act, w.Tree); got != c.want {
			t.Errorf("CanAct(%#v, %s, %d) = %v, want %v", c.by, c.target, c.act, got, c.want)
		}
	}
}

func TestCanSeeRecord(t *testing.T) {
	gone := Agent{ID: "gone", Parent: idp("bot"), Name: "gone", Lifetime: Standing{OnDemand}, DeletedAt: &t0}
	w := with(world(), gone)
	server := Event{Type: ServerDevicePaired, Source: SourceServer}
	ofGone := Event{Agent: "gone", Type: ServerAgentDeleted, Source: SourceServer}
	ofOC := Event{Agent: "oc", Type: "step_end", Source: SourceAdapter}
	for _, c := range []struct {
		by   Principal
		e    Event
		want bool
	}{
		{human, server, true},
		{AgentPrincipal("lead"), server, false},
		{SystemPrincipal(), server, false},
		{Principal{}, server, false},
		{AgentPrincipal("lead"), ofGone, true}, // deleted stays readable by whoever could read it
		{AgentPrincipal("bot"), ofGone, true},
		{AgentPrincipal("other"), ofGone, false},
		{AgentPrincipal("oc"), ofOC, true},
		{AgentPrincipal("other"), ofOC, true},
		{AgentPrincipal("lead"), ofOC, false},
		{human, ofOC, true},
		{AgentPrincipal("lead"), Event{Agent: "nobody"}, false},
	} {
		if got := CanSeeRecord(c.by, c.e, w); got != c.want {
			t.Errorf("CanSeeRecord(%#v, %s of %q) = %v, want %v", c.by, c.e.Type, c.e.Agent, got, c.want)
		}
	}
}

// §10 stage 2: an agent token is refused for pairing codes, the device list and revoking.
func TestCanManageDevices(t *testing.T) {
	if !CanManageDevices(human) {
		t.Fatal("the human is refused")
	}
	for _, p := range []Principal{AgentPrincipal("lead"), SystemPrincipal(), {}} {
		if CanManageDevices(p) {
			t.Fatalf("%#v may manage devices", p)
		}
	}
	if _, ok := AgentPrincipal("lead").Device(); ok {
		t.Fatal("an agent principal has a device")
	}
	if d, ok := human.Device(); !ok || d != "dv_laptop" {
		t.Fatalf("human device = %q, %v", d, ok)
	}
}

// Review 4-5 #8, #9 and §10 stage 5: deleting an agent takes its subtree,
// its open turns and its pending approvals with it, and nothing else.
func TestOnDelete(t *testing.T) {
	sub := Agent{ID: "sub", Parent: idp("bot"), Name: "sub", Lifetime: OneTask{"t"}}
	old := Agent{ID: "old", Parent: idp("bot"), Name: "old", Lifetime: Standing{OnDemand}, DeletedAt: &t0}
	w := with(world(), sub, old)
	turns := []Turn{
		{ID: "tu_bot_run", Agent: "bot", State: Running{}},
		{ID: "tu_sub_q", Agent: "sub", State: Queued{Reason: WaitPod}},
		{ID: "tu_bot_done", Agent: "bot", State: Done{Outcome: Completed}},
		{ID: "tu_lead", Agent: "lead", State: Running{}},
		{ID: "tu_oc", Agent: "oc", State: Queued{}},
	}
	approvals := []Approval{
		{ID: "ap_by_bot", By: "bot", Approver: AgentPrincipal("lead"), State: ApprovalPending},
		{ID: "ap_by_sub", By: "sub", Approver: theHuman, State: ApprovalPending},
		{ID: "ap_done", By: "bot", Approver: AgentPrincipal("lead"), State: ApprovalDenied},
		{ID: "ap_oc", By: "oc", Approver: AgentPrincipal("other"), State: ApprovalPending},
	}
	got := OnDelete("bot", w, turns, approvals)
	want := DeleteEffects{
		Agents:          []AgentID{"bot", "sub"},
		EndTurns:        []TurnID{"tu_bot_run", "tu_sub_q"},
		CancelApprovals: []ApprovalID{"ap_by_bot", "ap_by_sub"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OnDelete(bot)\n got %+v\nwant %+v", got, want)
	}

	// Deleting the approver cancels what waits on it.
	got = OnDelete("other", w, turns, approvals)
	if !reflect.DeepEqual(got.CancelApprovals, []ApprovalID{"ap_oc"}) || !reflect.DeepEqual(got.Agents, []AgentID{"other", "oc"}) {
		t.Fatalf("OnDelete(other) = %+v", got)
	}
	if fx := OnDelete("old", w, turns, approvals); fx.Agents != nil {
		t.Fatalf("deleting a deleted agent: %+v", fx)
	}
}
