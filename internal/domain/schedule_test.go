package domain

import (
	"reflect"
	"testing"
	"time"
)

func lgp(id LoginID) *LoginID { return &id }

// snap: lead (always on, pod up), bot (on demand, group team), oc (on demand,
// no login). Two logins of group team. Room for 4 pods.
func snap() Snapshot {
	w := world()
	var agents []Agent
	for _, id := range []AgentID{"lead", "bot", "other", "oc"} {
		agents = append(agents, w.Agents[id])
	}
	return Snapshot{
		Now:    t0.Add(time.Hour),
		Agents: agents,
		Logins: []Login{
			{ID: "lg_a", Harness: "pi", Group: "team", State: LoginReady{ValidUntil: t0.Add(2 * time.Hour)}},
			{ID: "lg_b", Harness: "pi", Group: "team", State: LoginReady{ValidUntil: t0.Add(2 * time.Hour)}},
		},
		Pods:    map[AgentID]PodInfo{"lead": {Run: "pr_lead", Connected: true, LastBusy: t0}},
		Keepers: map[LoginID]bool{"lg_a": true, "lg_b": true},
		Limits:  w.Limits,
	}
}

func queued(id TurnID, agent AgentID, from Principal, sec int, r WaitReason) Turn {
	return Turn{ID: id, Agent: agent, From: from, State: Queued{Reason: r}, CreatedAt: t0.Add(time.Duration(sec) * time.Second)}
}

func emptyPlan() Plan {
	return Plan{Deliver: map[AgentID]LoginID{}, Requeue: map[TurnID]WaitReason{}, FailTurns: map[TurnID]string{}}
}

func TestScheduleQuietTick(t *testing.T) {
	if got := Schedule(snap()); !reflect.DeepEqual(got, emptyPlan()) {
		t.Fatalf("nothing to do, got %+v", got)
	}
}

// Rules 1 and 2.
func TestScheduleKeepersAndAlwaysOn(t *testing.T) {
	s := snap()
	s.Keepers = map[LoginID]bool{"lg_b": true}
	s.Pods = map[AgentID]PodInfo{}
	got := Schedule(s)
	if !reflect.DeepEqual(got.StartKeepers, []LoginID{"lg_a"}) || !reflect.DeepEqual(got.StartPods, []AgentID{"lead"}) {
		t.Fatalf("%+v", got)
	}
}

// Rule 3: start a pod when there is room; the turn waits for it, whoever sent it.
func TestScheduleStartsPodForQueuedTurn(t *testing.T) {
	s := snap()
	s.Turns = []Turn{queued("tu_1", "bot", AgentPrincipal("lead"), 1, WaitCapacity)}
	got := Schedule(s)
	if !reflect.DeepEqual(got.StartPods, []AgentID{"bot"}) || got.Requeue["tu_1"] != WaitPod || len(got.FailTurns) != 0 {
		t.Fatalf("%+v", got)
	}
	// The next tick, pod created but not connected: no new turn_state.
	s.Turns = []Turn{queued("tu_1", "bot", AgentPrincipal("lead"), 1, WaitPod)}
	s.Pods["bot"] = PodInfo{Run: "pr_bot"}
	if got := Schedule(s); !reflect.DeepEqual(got, emptyPlan()) {
		t.Fatalf("waiting for the runner: %+v", got)
	}
}

// Review 4-5 #6 and rule 3: when the pods are full, the longest-idle OnDemand
// pod goes first; with none, a human turn waits and an agent turn fails.
func TestScheduleCapacity(t *testing.T) {
	s := snap()
	s.Limits.MaxRunningPods = 3
	s.Pods["other"] = PodInfo{Run: "pr_o", Connected: true, LastBusy: s.Now.Add(-2 * time.Minute)}
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true, LastBusy: s.Now.Add(-5 * time.Minute)}
	s.Turns = []Turn{queued("tu_1", "bot", human, 1, "")}
	got := Schedule(s)
	if !reflect.DeepEqual(got.StopPods, []AgentID{"oc"}) || !reflect.DeepEqual(got.StartPods, []AgentID{"bot"}) || got.Requeue["tu_1"] != WaitPod {
		t.Fatalf("evict: %+v", got)
	}

	// Every pod busy: nobody to evict.
	s.Turns = append(s.Turns,
		Turn{ID: "tu_o", Agent: "other", From: human, State: Running{}},
		Turn{ID: "tu_oc", Agent: "oc", From: human, State: Running{}})
	got = Schedule(s)
	if got.Requeue["tu_1"] != WaitCapacity || len(got.StartPods) != 0 || len(got.StopPods) != 0 {
		t.Fatalf("human waits: %+v", got)
	}
	s.Turns[0].From = AgentPrincipal("lead")
	got = Schedule(s)
	if got.FailTurns["tu_1"] != string(WaitCapacity) || len(got.Requeue) != 0 {
		t.Fatalf("agent turn fails: %+v", got)
	}
}

// Rule 5, before rule 3: an expired idle pod frees its room without an eviction.
func TestScheduleSleepsIdlePods(t *testing.T) {
	s := snap()
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true, LastBusy: s.Now.Add(-s.Limits.SleepAfterIdle)}
	s.Pods["other"] = PodInfo{Run: "pr_o", Connected: true, LastBusy: s.Now.Add(-time.Minute)}
	s.Pods["busy"] = PodInfo{Run: "pr_x", Connected: true} // agent unknown to the snapshot: left alone
	got := Schedule(s)
	if !reflect.DeepEqual(got.StopPods, []AgentID{"oc"}) {
		t.Fatalf("%+v", got)
	}
	// Always-on pods never sleep.
	s.Pods["lead"] = PodInfo{Run: "pr_lead", Connected: true, LastBusy: s.Now.Add(-24 * time.Hour)}
	if got := Schedule(s); !reflect.DeepEqual(got.StopPods, []AgentID{"oc"}) {
		t.Fatalf("always-on stopped: %+v", got)
	}
}

// Rule 4 and review 4-5 #5: a pod keeps a ready login, moves off a cooling one
// without a restart, and with none ready a human turn waits, an agent turn fails.
func TestScheduleLogins(t *testing.T) {
	s := snap()
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true, Login: lgp("lg_b")}
	s.Turns = []Turn{queued("tu_1", "bot", human, 1, WaitPod)}
	got := Schedule(s)
	if !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_1"}) || len(got.Deliver) != 0 {
		t.Fatalf("keep lg_b: %+v", got)
	}

	s.Logins[1].State = LoginCooling{Until: s.Now.Add(time.Minute)}
	got = Schedule(s)
	if got.Deliver["bot"] != "lg_a" || !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_1"}) || len(got.StopPods) != 0 {
		t.Fatalf("move to lg_a: %+v", got)
	}

	s.Logins[0].State = LoginNeedsHuman{Why: "logged out"}
	got = Schedule(s)
	if got.Requeue["tu_1"] != WaitLogin || len(got.Dispatch) != 0 {
		t.Fatalf("human waits: %+v", got)
	}
	s.Turns[0].From = AgentPrincipal("lead")
	got = Schedule(s)
	if got.FailTurns["tu_1"] != string(WaitLogin) {
		t.Fatalf("agent turn fails: %+v", got)
	}

	// An expired credential is not ready; another harness's login never fits.
	s = snap()
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true}
	s.Logins = []Login{
		{ID: "lg_old", Harness: "pi", Group: "team", State: LoginReady{ValidUntil: s.Now}},
		{ID: "lg_cc", Harness: "claude-code", Group: "team", State: LoginReady{ValidUntil: s.Now.Add(time.Hour)}},
	}
	s.Keepers = map[LoginID]bool{"lg_old": true, "lg_cc": true}
	s.Turns = []Turn{queued("tu_1", "bot", human, 1, WaitPod)}
	if got := Schedule(s); got.Requeue["tu_1"] != WaitLogin {
		t.Fatalf("no fitting login: %+v", got)
	}

	// No login group: dispatch straight away.
	s = snap()
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true}
	s.Turns = []Turn{queued("tu_1", "oc", AgentPrincipal("other"), 1, WaitPod)}
	if got := Schedule(s); !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_1"}) || len(got.Deliver) != 0 {
		t.Fatalf("no group: %+v", got)
	}
}

// One turn at a time per agent, oldest first.
func TestScheduleOneTurnPerAgent(t *testing.T) {
	s := snap()
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true}
	s.Turns = []Turn{
		queued("tu_late", "oc", human, 9, WaitPod),
		queued("tu_early", "oc", human, 1, WaitPod),
	}
	got := Schedule(s)
	if !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_early"}) || len(got.Requeue) != 0 {
		t.Fatalf("%+v", got)
	}
	s.Turns = append(s.Turns, Turn{ID: "tu_run", Agent: "oc", From: human, State: Running{}})
	if got := Schedule(s); len(got.Dispatch) != 0 {
		t.Fatalf("dispatched beside a running turn: %+v", got)
	}
}

// Rule 6 and review 4-5 #8: a OneTask agent goes as soon as its turn is done.
func TestScheduleDeletesFinishedOneTask(t *testing.T) {
	s := snap()
	s.Agents = append(s.Agents,
		Agent{ID: "tmp_done", Parent: idp("bot"), Lifetime: OneTask{"t"}},
		Agent{ID: "tmp_busy", Parent: idp("bot"), Lifetime: OneTask{"t"}})
	s.Turns = []Turn{{ID: "tu_busy", Agent: "tmp_busy", From: AgentPrincipal("bot"), State: Running{}}}
	if got := Schedule(s); !reflect.DeepEqual(got.DeleteDone, []AgentID{"tmp_done"}) {
		t.Fatalf("%+v", got)
	}
}

// Rule 7, review 4-5 #9 and §10 stage 5: aborting the requester's turn cancels its approval.
func TestScheduleCancelsOrphanApprovals(t *testing.T) {
	s := snap()
	s.Turns = []Turn{
		{ID: "tu_live", Agent: "bot", From: human, State: Running{}},
		queued("tu_requeued", "oc", human, 1, WaitLogin),
	}
	s.Approvals = []Approval{
		{ID: "ap_live", By: "bot", ByTurn: "tu_live", State: ApprovalPending},
		{ID: "ap_requeued", By: "oc", ByTurn: "tu_requeued", State: ApprovalPending},
		{ID: "ap_gone", By: "bot", ByTurn: "tu_aborted", State: ApprovalPending},
		{ID: "ap_decided", By: "bot", ByTurn: "tu_aborted", State: ApprovalApproved},
	}
	if got := Schedule(s); !reflect.DeepEqual(got.CancelApprovals, []ApprovalID{"ap_requeued", "ap_gone"}) {
		t.Fatalf("%+v", got)
	}
}

func TestOnTurnEnd(t *testing.T) {
	end := t0.Add(time.Minute)
	turn := Turn{ID: "tu_1", Agent: "bot", State: Running{}}
	d := TurnEndDetail{FinalText: "ok", Error: "boom", RetryAfter: 30 * time.Second}

	for _, o := range []Outcome{Completed, Aborted, Failed} {
		st, lc := OnTurnEnd(turn, string(o), d, lgp("lg_a"), end)
		if st != (Done{Outcome: o, FinalText: "ok", Error: "boom", EndedAt: end}) || lc != nil {
			t.Errorf("%s: %#v %#v", o, st, lc)
		}
	}

	st, lc := OnTurnEnd(turn, "limited", d, lgp("lg_a"), end)
	if st != (Queued{Reason: WaitLogin}) || *lc != (LoginChange{Login: "lg_a", To: LoginCooling{Until: end.Add(30 * time.Second)}}) {
		t.Fatalf("limited: %#v %#v", st, lc)
	}
	_, lc = OnTurnEnd(turn, "limited", TurnEndDetail{}, lgp("lg_a"), end)
	if lc.To != (LoginCooling{Until: end.Add(DefaultCooling)}) {
		t.Fatalf("limited without retry_after: %#v", lc)
	}
	st, lc = OnTurnEnd(turn, "auth_required", TurnEndDetail{Error: "expired"}, lgp("lg_a"), end)
	if st != (Queued{Reason: WaitLogin}) || *lc != (LoginChange{Login: "lg_a", To: LoginNeedsHuman{Why: "expired"}}) {
		t.Fatalf("auth_required: %#v %#v", st, lc)
	}

	// Without a login there is nothing to move to.
	for _, o := range []string{"limited", "auth_required", "exploded"} {
		st, lc := OnTurnEnd(turn, o, TurnEndDetail{}, nil, end)
		if done, ok := st.(Done); !ok || done.Outcome != Failed || done.Error == "" || lc != nil {
			t.Errorf("%s without login: %#v %#v", o, st, lc)
		}
	}
}

func TestStatusOf(t *testing.T) {
	bot := world().Agents["bot"]
	up := &PodInfo{Connected: true}
	q1 := queued("tu_q1", "bot", human, 5, WaitLogin)
	q0 := queued("tu_q0", "bot", human, 1, WaitPod)
	run := Turn{ID: "tu_r", Agent: "bot", State: Running{}}
	done := Turn{ID: "tu_d", Agent: "bot", State: Done{}}
	elsewhere := Turn{ID: "tu_x", Agent: "oc", State: Running{}}
	gone := bot
	gone.DeletedAt = &t0

	for _, c := range []struct {
		name    string
		a       Agent
		pod     *PodInfo
		turns   []Turn
		want    AgentStatus
		current TurnID
	}{
		{"no pod", bot, nil, []Turn{done, elsewhere}, Asleep, ""},
		{"pod not connected", bot, &PodInfo{}, nil, Starting, ""},
		{"pod up", bot, up, []Turn{done}, Idle, ""},
		{"running", bot, up, []Turn{q1, run, q0}, Working, "tu_r"},
		{"queued, oldest is current", bot, nil, []Turn{q1, q0}, Waiting, "tu_q0"},
		{"deleted", gone, up, []Turn{run}, Asleep, ""},
	} {
		st, cur := StatusOf(c.a, c.pod, c.turns)
		var id TurnID
		if cur != nil {
			id = cur.ID
		}
		if st != c.want || id != c.current {
			t.Errorf("%s: %s %q, want %s %q", c.name, st, id, c.want, c.current)
		}
	}
}

// Review r1: always-on pods respect MaxRunningPods too. With no room and
// nothing idle, the start waits for the next tick; an idle pod is evicted.
func TestScheduleAlwaysOnRespectsCapacity(t *testing.T) {
	s := snap()
	s.Limits.MaxRunningPods = 2
	s.Pods = map[AgentID]PodInfo{
		"bot": {Run: "pr_b", Connected: true},
		"oc":  {Run: "pr_oc", Connected: true},
	}
	s.Turns = []Turn{
		{ID: "tu_b", Agent: "bot", From: human, State: Running{}},
		{ID: "tu_oc", Agent: "oc", From: human, State: Running{}},
	}
	if got := Schedule(s); len(got.StartPods) != 0 || len(got.StopPods) != 0 {
		t.Fatalf("over the limit: %+v", got)
	}
	s.Turns = s.Turns[:1]
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true, LastBusy: s.Now.Add(-time.Minute)}
	got := Schedule(s)
	if !reflect.DeepEqual(got.StopPods, []AgentID{"oc"}) || !reflect.DeepEqual(got.StartPods, []AgentID{"lead"}) {
		t.Fatalf("evict for always-on: %+v", got)
	}
}

// Review r1 and 4-5 #5: an agent's turn queued behind a human turn that waits
// for a login or for capacity fails at once; it does not wait behind it.
func TestScheduleAgentTurnBehindWaitingTurnFails(t *testing.T) {
	s := snap()
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true}
	for i := range s.Logins {
		s.Logins[i].State = LoginNeedsHuman{Why: "logged out"}
	}
	s.Turns = []Turn{
		queued("tu_human", "bot", human, 1, WaitLogin),
		queued("tu_agent", "bot", AgentPrincipal("lead"), 2, WaitPod),
		queued("tu_human2", "bot", human, 3, WaitPod),
	}
	got := Schedule(s)
	if got.FailTurns["tu_agent"] != string(WaitLogin) || got.Requeue["tu_human2"] != WaitLogin || len(got.Requeue) != 1 {
		t.Fatalf("login: %+v", got)
	}

	s = snap()
	s.Limits.MaxRunningPods = 1 // lead's pod fills it
	s.Turns = []Turn{
		queued("tu_human", "oc", human, 1, WaitCapacity),
		queued("tu_agent", "oc", AgentPrincipal("other"), 2, WaitPod),
	}
	got = Schedule(s)
	if got.FailTurns["tu_agent"] != string(WaitCapacity) || len(got.Requeue) != 0 {
		t.Fatalf("capacity: %+v", got)
	}

	// Behind a running turn, or one waiting for its pod, nothing changes.
	s = snap()
	s.Turns = []Turn{
		{ID: "tu_run", Agent: "oc", From: human, State: Running{}},
		queued("tu_agent", "oc", AgentPrincipal("other"), 2, WaitPod),
	}
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true}
	if got := Schedule(s); len(got.FailTurns) != 0 || len(got.Requeue) != 0 || len(got.Dispatch) != 0 {
		t.Fatalf("behind a running turn: %+v", got)
	}
}

// Review r1 and rule 6: the subtree of a finished one-task agent gets no pod
// and no turn in the tick that deletes it.
func TestScheduleSkipsDoomedSubtree(t *testing.T) {
	s := snap()
	s.Agents = append(s.Agents,
		Agent{ID: "tmp_parent", Parent: idp("bot"), Lifetime: OneTask{"t"}},
		Agent{ID: "tmp_child", Parent: idp("tmp_parent"), Lifetime: OneTask{"c"}})
	s.Turns = []Turn{queued("tu_child", "tmp_child", AgentPrincipal("tmp_parent"), 1, WaitPod)}
	got := Schedule(s)
	if !reflect.DeepEqual(got.DeleteDone, []AgentID{"tmp_parent"}) || len(got.StartPods) != 0 || len(got.Requeue)+len(got.FailTurns)+len(got.Dispatch) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Review r1: a login whose cooling is over is handed back to the server to
// set its state again; it is not used before that.
func TestScheduleEndsCooling(t *testing.T) {
	s := snap()
	s.Logins[0].State = LoginCooling{Until: s.Now}
	s.Logins[1].State = LoginCooling{Until: s.Now.Add(time.Second)}
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true}
	s.Turns = []Turn{queued("tu_1", "bot", human, 1, WaitLogin)}
	got := Schedule(s)
	if !reflect.DeepEqual(got.EndCooling, []LoginID{"lg_a"}) || len(got.Dispatch) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Review r1: pointer forms of the closed types behave as the values.
func TestSchedulePointerStates(t *testing.T) {
	s := snap()
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true}
	s.Turns = []Turn{
		{ID: "tu_run", Agent: "oc", From: human, State: &Running{}},
		{ID: "tu_q", Agent: "oc", From: human, State: &Queued{Reason: WaitPod}, CreatedAt: t0},
	}
	if got := Schedule(s); len(got.Dispatch) != 0 || len(got.Requeue) != 0 {
		t.Fatalf("*Running ignored: %+v", got)
	}
	st, cur := StatusOf(s.Agents[3], &PodInfo{Connected: true}, s.Turns)
	if st != Working || cur.ID != "tu_run" {
		t.Fatalf("StatusOf with *Running: %s %+v", st, cur)
	}
	s.Logins[0].State = &LoginReady{ValidUntil: s.Now.Add(time.Hour)}
	s.Logins = s.Logins[:1]
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true}
	s.Turns = []Turn{queued("tu_b", "bot", human, 1, WaitPod)}
	if got := Schedule(s); got.Deliver["bot"] != "lg_a" {
		t.Fatalf("*LoginReady not ready: %+v", got)
	}
}

// Review r2: a limit lowered below the pods already running is not exceeded
// further: eviction goes on until there is room, or nothing starts.
func TestScheduleOverLimit(t *testing.T) {
	s := snap()
	s.Limits.MaxRunningPods = 2
	s.Pods = map[AgentID]PodInfo{
		"bot":   {Run: "pr_b", Connected: true},
		"other": {Run: "pr_o", Connected: true},
		"oc":    {Run: "pr_oc", Connected: true, LastBusy: s.Now.Add(-time.Minute)},
	}
	s.Turns = []Turn{
		{ID: "tu_b", Agent: "bot", From: human, State: Running{}},
		{ID: "tu_o", Agent: "other", From: human, State: Running{}},
	}
	got := Schedule(s)
	if len(got.StartPods) != 0 {
		t.Fatalf("started over the limit: %+v", got)
	}
	// With two idle pods, both go and the always-on pod starts.
	s.Turns = s.Turns[:1]
	s.Pods["other"] = PodInfo{Run: "pr_o", Connected: true, LastBusy: s.Now.Add(-2 * time.Minute)}
	got = Schedule(s)
	if !reflect.DeepEqual(got.StopPods, []AgentID{"other", "oc"}) || !reflect.DeepEqual(got.StartPods, []AgentID{"lead"}) {
		t.Fatalf("evict down to the limit: %+v", got)
	}
}

// Review r2: a pod whose turns only wait for a login gives up its slot, and
// no pod is started for such a turn, so the two do not chase each other.
func TestScheduleLoginWaitingPodGivesWay(t *testing.T) {
	s := snap()
	s.Limits.MaxRunningPods = 2
	for i := range s.Logins {
		s.Logins[i].State = LoginNeedsHuman{Why: "logged out"}
	}
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true}
	s.Turns = []Turn{
		queued("tu_bot", "bot", human, 1, WaitLogin),
		queued("tu_oc", "oc", AgentPrincipal("other"), 2, WaitPod),
	}
	got := Schedule(s)
	if !reflect.DeepEqual(got.StopPods, []AgentID{"bot"}) || !reflect.DeepEqual(got.StartPods, []AgentID{"oc"}) || len(got.FailTurns) != 0 {
		t.Fatalf("%+v", got)
	}
	// Next tick: bot has no pod, its login is still not ready: no pod for it.
	delete(s.Pods, "bot")
	s.Pods["oc"] = PodInfo{Run: "pr_oc"}
	s.Turns[1] = queued("tu_oc", "oc", AgentPrincipal("other"), 2, WaitPod)
	if got := Schedule(s); len(got.StartPods) != 0 || len(got.Requeue) != 0 {
		t.Fatalf("restarted a pod that cannot run its turn: %+v", got)
	}
}

// Review r2: rule 7 uses Live, so a ByTurn of another agent does not keep an
// approval alive.
func TestScheduleCancelsApprovalOnForeignTurn(t *testing.T) {
	s := snap()
	s.Turns = []Turn{{ID: "tu_x", Agent: "lead", From: human, State: Running{}}}
	s.Approvals = []Approval{{ID: "ap_1", By: "bot", ByTurn: "tu_x", State: ApprovalPending}}
	if got := Schedule(s); !reflect.DeepEqual(got.CancelApprovals, []ApprovalID{"ap_1"}) {
		t.Fatalf("%+v", got)
	}
}

// Kiln 6th ed.: an always-on agent waiting for room is "starting", never "asleep".
func TestStatusAlwaysOnWithoutPod(t *testing.T) {
	if st, _ := StatusOf(world().Agents["lead"], nil, nil); st != Starting {
		t.Fatalf("always-on without pod: %s", st)
	}
	tmp := Agent{ID: "tmp", Lifetime: OneTask{"t"}}
	if st, _ := StatusOf(tmp, nil, nil); st != Asleep {
		t.Fatalf("one-task without pod: %s", st)
	}
}
