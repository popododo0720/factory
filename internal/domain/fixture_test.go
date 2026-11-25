package domain

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)

func idp(id AgentID) *AgentID { return &id }

var human = UserPrincipal("dv_laptop")

// world is the tree most tests use:
//
//	lead   root, always on, may create both kinds freely, secrets gh+npm, login group team
//	└ bot  on demand, disposables need approval, no standing, secret gh, group team
//	other  root, on demand, may create both kinds freely
//	└ oc   on demand
func world() World {
	agents := map[AgentID]Agent{
		"lead": {ID: "lead", Name: "lead", Harness: "pi", Model: "m1", Lifetime: Standing{AlwaysOn},
			Grants: Grants{SecretRefs: []string{"gh", "npm"}, LoginGroup: "team"},
			Spawn:  SpawnPolicy{Disposable: Freely, Standing: Freely}},
		"bot": {ID: "bot", Parent: idp("lead"), Name: "bot", Harness: "pi", Model: "m1", Lifetime: Standing{OnDemand},
			Grants: Grants{SecretRefs: []string{"gh"}, LoginGroup: "team"},
			Spawn:  SpawnPolicy{Disposable: WithApproval, Standing: Never}},
		"other": {ID: "other", Name: "other", Harness: "pi", Model: "m1", Lifetime: Standing{OnDemand},
			Spawn: SpawnPolicy{Disposable: Freely, Standing: Freely}},
		"oc": {ID: "oc", Parent: idp("other"), Name: "oc", Harness: "pi", Model: "m1", Lifetime: Standing{OnDemand}},
	}
	return World{
		Tree:         NewTree(agents),
		Agents:       agents,
		Registered:   map[HarnessName]bool{"pi": true, "claude-code": true},
		AlwaysOnPods: 1,
		Limits:       Limits{MaxDepth: 4, MaxChildren: 4, MaxRunningPods: 4, MaxAlwaysOnPods: 2, SleepAfterIdle: 10 * time.Minute},
	}
}

// with returns w with a added (or replaced) and the tree rebuilt.
func with(w World, as ...Agent) World {
	agents := map[AgentID]Agent{}
	for k, v := range w.Agents {
		agents[k] = v
	}
	for _, a := range as {
		agents[a.ID] = a
	}
	w.Agents = agents
	w.Tree = NewTree(agents)
	return w
}

func TestLimitsValidate(t *testing.T) {
	ok := Limits{MaxDepth: 3, MaxChildren: 3, MaxRunningPods: 3, MaxAlwaysOnPods: 2}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.MaxAlwaysOnPods = 3
	if bad.Validate() == nil {
		t.Fatal("maxAlwaysOnPods == maxRunningPods accepted")
	}
	bad = ok
	bad.MaxRunningPods = 0
	bad.MaxAlwaysOnPods = 0
	if bad.Validate() == nil {
		t.Fatal("maxRunningPods 0 accepted")
	}
}
