package domain

import (
	"reflect"
	"testing"
	"time"
)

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

func emptyPlan() Plan {
	return Plan{StopPods: map[AgentID]StopReason{}, Deliver: map[AgentID]LoginID{}, Requeue: map[TurnID]WaitReason{}, FailTurns: map[TurnID]string{}}
}

func TestScheduleQuietTick(t *testing.T) {
	if got := schedule(t, snap()); !reflect.DeepEqual(got, emptyPlan()) {
		t.Fatalf("nothing to do, got %+v", got)
	}
}

// Rules 1 and 2.
func TestScheduleKeepersAndAlwaysOn(t *testing.T) {
	s := snap()
	s.Keepers = map[LoginID]bool{"lg_b": true}
	s.Pods = map[AgentID]PodInfo{}
	got := schedule(t, s)
	if !reflect.DeepEqual(got.StartKeepers, []LoginID{"lg_a"}) || !reflect.DeepEqual(got.StartPods, []AgentID{"lead"}) {
		t.Fatalf("%+v", got)
	}
}

// Rule 3: start a pod when there is room; the turn waits for it, whoever sent it.
func TestScheduleStartsPodForQueuedTurn(t *testing.T) {
	s := snap()
	s.Turns = []Turn{queued("tu_1", "bot", AgentPrincipal("lead"), 1, WaitCapacity)}
	got := schedule(t, s)
	if !reflect.DeepEqual(got.StartPods, []AgentID{"bot"}) || got.Requeue["tu_1"] != WaitPod || len(got.FailTurns) != 0 {
		t.Fatalf("%+v", got)
	}
	// The next tick, pod created but not connected: no new turn_state.
	s.Turns = []Turn{queued("tu_1", "bot", AgentPrincipal("lead"), 1, WaitPod)}
	s.Pods["bot"] = PodInfo{Run: "pr_bot"}
	if got := schedule(t, s); !reflect.DeepEqual(got, emptyPlan()) {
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
	got := schedule(t, s)
	if !reflect.DeepEqual(got.StopPods, map[AgentID]StopReason{"oc": StopEvicted}) || !reflect.DeepEqual(got.StartPods, []AgentID{"bot"}) || got.Requeue["tu_1"] != WaitPod {
		t.Fatalf("evict: %+v", got)
	}

	// Every pod busy: nobody to evict.
	s.Turns = append(s.Turns,
		Turn{ID: "tu_o", Agent: "other", From: human, State: Running{}},
		Turn{ID: "tu_oc", Agent: "oc", From: human, State: Running{}})
	got = schedule(t, s)
	if got.Requeue["tu_1"] != WaitCapacity || len(got.StartPods) != 0 || len(got.StopPods) != 0 {
		t.Fatalf("human waits: %+v", got)
	}
	s.Turns[0].From = AgentPrincipal("lead")
	got = schedule(t, s)
	if got.FailTurns["tu_1"] != string(WaitCapacity) || len(got.Requeue) != 0 {
		t.Fatalf("agent turn fails: %+v", got)
	}
	s.Turns[0].Async = true
	got = schedule(t, s)
	if got.Requeue["tu_1"] != WaitCapacity || len(got.FailTurns) != 0 {
		t.Fatalf("async agent turn waits: %+v", got)
	}
}

// Rule 5, before rule 3: an expired idle pod frees its room without an eviction.
func TestScheduleSleepsIdlePods(t *testing.T) {
	s := snap()
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true, LastBusy: s.Now.Add(-s.Limits.SleepAfterIdle)}
	s.Pods["other"] = PodInfo{Run: "pr_o", Connected: true, LastBusy: s.Now.Add(-time.Minute)}
	s.Pods["busy"] = PodInfo{Run: "pr_x", Connected: true} // agent unknown to the snapshot: left alone
	got := schedule(t, s)
	if !reflect.DeepEqual(got.StopPods, map[AgentID]StopReason{"oc": StopIdle}) {
		t.Fatalf("%+v", got)
	}
	// Always-on pods never sleep.
	s.Pods["lead"] = PodInfo{Run: "pr_lead", Connected: true, LastBusy: s.Now.Add(-24 * time.Hour)}
	if got := schedule(t, s); !reflect.DeepEqual(got.StopPods, map[AgentID]StopReason{"oc": StopIdle}) {
		t.Fatalf("always-on stopped: %+v", got)
	}
}

// Rule 4 and review 4-5 #5: a pod keeps a ready login, moves off a cooling one
// without a restart, and with none ready a human turn waits, an agent turn fails.
func TestScheduleLogins(t *testing.T) {
	s := snap()
	s.Pods["bot"] = PodInfo{Run: "pr_bot", Connected: true, Login: lgp("lg_b")}
	s.Turns = []Turn{queued("tu_1", "bot", human, 1, WaitPod)}
	got := schedule(t, s)
	if !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_1"}) || len(got.Deliver) != 0 {
		t.Fatalf("keep lg_b: %+v", got)
	}

	s.Logins[1].State = LoginCooling{Until: s.Now.Add(time.Minute)}
	got = schedule(t, s)
	if got.Deliver["bot"] != "lg_a" || !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_1"}) || len(got.StopPods) != 0 {
		t.Fatalf("move to lg_a: %+v", got)
	}

	s.Logins[0].State = LoginNeedsHuman{Why: "logged out"}
	got = schedule(t, s)
	if got.Requeue["tu_1"] != WaitLogin || len(got.Dispatch) != 0 {
		t.Fatalf("human waits: %+v", got)
	}
	s.Turns[0].From = AgentPrincipal("lead")
	got = schedule(t, s)
	if got.FailTurns["tu_1"] != string(WaitLogin) {
		t.Fatalf("agent turn fails: %+v", got)
	}
	s.Turns[0].Async = true
	got = schedule(t, s)
	if got.Requeue["tu_1"] != WaitLogin || len(got.FailTurns) != 0 {
		t.Fatalf("async agent turn waits: %+v", got)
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
	if got := schedule(t, s); got.Requeue["tu_1"] != WaitLogin {
		t.Fatalf("no fitting login: %+v", got)
	}

	// No login group: dispatch straight away.
	s = snap()
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true}
	s.Turns = []Turn{queued("tu_1", "oc", AgentPrincipal("other"), 1, WaitPod)}
	if got := schedule(t, s); !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_1"}) || len(got.Deliver) != 0 {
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
	got := schedule(t, s)
	if !reflect.DeepEqual(got.Dispatch, []TurnID{"tu_early"}) || len(got.Requeue) != 0 {
		t.Fatalf("%+v", got)
	}
	s.Turns = append(s.Turns, Turn{ID: "tu_run", Agent: "oc", From: human, State: Running{}})
	if got := schedule(t, s); len(got.Dispatch) != 0 {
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
	if got := schedule(t, s); !reflect.DeepEqual(got.DeleteDone, []AgentID{"tmp_done"}) {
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
	if got := schedule(t, s); !reflect.DeepEqual(got.CancelApprovals, []ApprovalID{"ap_requeued", "ap_gone"}) {
		t.Fatalf("%+v", got)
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
	if got := schedule(t, s); len(got.StartPods) != 0 || len(got.StopPods) != 0 {
		t.Fatalf("over the limit: %+v", got)
	}
	s.Turns = s.Turns[:1]
	s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true, LastBusy: s.Now.Add(-time.Minute)}
	got := schedule(t, s)
	if !reflect.DeepEqual(got.StopPods, map[AgentID]StopReason{"oc": StopEvicted}) || !reflect.DeepEqual(got.StartPods, []AgentID{"lead"}) {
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
	got := schedule(t, s)
	if got.FailTurns["tu_agent"] != string(WaitLogin) || got.Requeue["tu_human2"] != WaitLogin || len(got.Requeue) != 1 {
		t.Fatalf("login: %+v", got)
	}

	s = snap()
	s.Limits.MaxRunningPods = 1 // lead's pod fills it
	s.Turns = []Turn{
		queued("tu_human", "oc", human, 1, WaitCapacity),
		queued("tu_agent", "oc", AgentPrincipal("other"), 2, WaitPod),
	}
	got = schedule(t, s)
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
	if got := schedule(t, s); len(got.FailTurns) != 0 || len(got.Requeue) != 0 || len(got.Dispatch) != 0 {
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
	got := schedule(t, s)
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
	got := schedule(t, s)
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
	if got := schedule(t, s); len(got.Dispatch) != 0 || len(got.Requeue) != 0 {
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
	if got := schedule(t, s); got.Deliver["bot"] != "lg_a" {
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
	got := schedule(t, s)
	if len(got.StartPods) != 0 {
		t.Fatalf("started over the limit: %+v", got)
	}
	// With two idle pods, both go and the always-on pod starts.
	s.Turns = s.Turns[:1]
	s.Pods["other"] = PodInfo{Run: "pr_o", Connected: true, LastBusy: s.Now.Add(-2 * time.Minute)}
	got = schedule(t, s)
	if !reflect.DeepEqual(got.StopPods, map[AgentID]StopReason{"other": StopEvicted, "oc": StopEvicted}) || !reflect.DeepEqual(got.StartPods, []AgentID{"lead"}) {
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
	got := schedule(t, s)
	if !reflect.DeepEqual(got.StopPods, map[AgentID]StopReason{"bot": StopEvicted}) || !reflect.DeepEqual(got.StartPods, []AgentID{"oc"}) || len(got.FailTurns) != 0 {
		t.Fatalf("%+v", got)
	}
	// Next tick: bot has no pod, its login is still not ready: no pod for it.
	delete(s.Pods, "bot")
	s.Pods["oc"] = PodInfo{Run: "pr_oc"}
	s.Turns[1] = queued("tu_oc", "oc", AgentPrincipal("other"), 2, WaitPod)
	if got := schedule(t, s); len(got.StartPods) != 0 || len(got.Requeue) != 0 {
		t.Fatalf("restarted a pod that cannot run its turn: %+v", got)
	}
}

// Review r2: rule 7 uses Live, so a ByTurn of another agent does not keep an
// approval alive.
func TestScheduleCancelsApprovalOnForeignTurn(t *testing.T) {
	s := snap()
	s.Turns = []Turn{{ID: "tu_x", Agent: "lead", From: human, State: Running{}}}
	s.Approvals = []Approval{{ID: "ap_1", By: "bot", ByTurn: "tu_x", State: ApprovalPending}}
	if got := schedule(t, s); !reflect.DeepEqual(got.CancelApprovals, []ApprovalID{"ap_1"}) {
		t.Fatalf("%+v", got)
	}
}

// Review r3: the login is judged before the pod. An agent's turn fails at
// once while its pod is still starting, and a human's waits for the login.
func TestScheduleLoginBeforePod(t *testing.T) {
	s := snap()
	for i := range s.Logins {
		s.Logins[i].State = LoginCooling{Until: s.Now.Add(time.Hour)}
	}
	s.Pods["bot"] = PodInfo{Run: "pr_bot"} // created, runner not connected
	s.Turns = []Turn{queued("tu_child", "bot", AgentPrincipal("lead"), 1, WaitPod)}
	if got := schedule(t, s); got.FailTurns["tu_child"] != string(WaitLogin) {
		t.Fatalf("agent turn: %+v", got)
	}
	s.Turns[0].From = human
	if got := schedule(t, s); got.Requeue["tu_child"] != WaitLogin || len(got.FailTurns) != 0 {
		t.Fatalf("human turn: %+v", got)
	}
}

// Each pod StopPods takes away says why, and when two rules would take the
// same pod, the one that runs first names it: rule 6 before rule 5 before
// an eviction.
func TestScheduleStopReasons(t *testing.T) {
	idle := func(s Snapshot, id AgentID, ago time.Duration) {
		s.Pods[id] = PodInfo{Run: "pr_" + PodRunID(id), Connected: true, LastBusy: s.Now.Add(-ago)}
	}
	done := func(s *Snapshot) { // tmp_done: a OneTask agent under oc, its turn done, with a pod; kid below it, OnDemand
		s.Agents = append(s.Agents,
			Agent{ID: "tmp_done", Parent: idp("oc"), Lifetime: OneTask{"t"}},
			Agent{ID: "kid", Parent: idp("tmp_done"), Lifetime: Standing{OnDemand}})
		s.Pods["tmp_done"] = PodInfo{Run: "pr_tmp", Connected: true}
	}
	for _, c := range []struct {
		name string
		set  func(s *Snapshot)
		want map[AgentID]StopReason // spelled out, not the constants: the words are what pod_stopped carries (review #96 r1)
	}{
		{"idle", func(s *Snapshot) { idle(*s, "oc", s.Limits.SleepAfterIdle) }, map[AgentID]StopReason{"oc": "idle"}},
		{"evicted", func(s *Snapshot) {
			s.Limits.MaxRunningPods = 2
			idle(*s, "oc", time.Minute)
			s.Turns = []Turn{queued("tu_1", "bot", human, 1, "")}
		}, map[AgentID]StopReason{"oc": "evicted"}},
		{"agent_done, and the agent below", func(s *Snapshot) {
			done(s)
			idle(*s, "kid", time.Minute)
		}, map[AgentID]StopReason{"tmp_done": "agent_done", "kid": "agent_done"}},
		{"idle, not evicted, when room is needed", func(s *Snapshot) {
			s.Limits.MaxRunningPods = 2
			idle(*s, "oc", s.Limits.SleepAfterIdle)
			s.Turns = []Turn{queued("tu_1", "bot", human, 1, "")}
		}, map[AgentID]StopReason{"oc": "idle"}},
		{"agent_done, not idle", func(s *Snapshot) {
			done(s)
			idle(*s, "kid", s.Limits.SleepAfterIdle)
		}, map[AgentID]StopReason{"tmp_done": "agent_done", "kid": "agent_done"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := snap()
			c.set(&s)
			if got := schedule(t, s); !reflect.DeepEqual(got.StopPods, c.want) {
				t.Errorf("StopPods %v, want %v (plan %+v)", got.StopPods, c.want, got)
			}
		})
	}
}

// An agent whose next start waits (Unstarted, on a server that starts the
// pods itself) gets no pod and takes no room: the always agent waits, and
// the turn of another starts without an eviction (review #102 r1: it took a
// slot, and a healthy idle pod went). Without Managed, or once the wait is
// over, the same failed starts hold nothing (r2).
func TestHeldAgentsTakeNoRoom(t *testing.T) {
	for _, c := range []struct {
		name    string
		managed bool
		lastEnd time.Duration // before Now
		held    bool
	}{
		{"managed, inside the wait", true, StartWait(2) - 1, true},
		{"managed, the wait is over", true, StartWait(2), false},
		{"by hand, inside the wait", false, StartWait(2) - 1, false},
		{"managed, no failed start", true, -1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := snap()
			s.Limits.MaxRunningPods = 2
			delete(s.Pods, "lead") // always, no pod
			s.Pods["oc"] = PodInfo{Run: "pr_oc", Connected: true, LastBusy: s.Now.Add(-time.Minute)}
			s.Turns = []Turn{queued("tu_1", "bot", human, 1, ""), queued("tu_2", "lead", human, 2, "")}
			s.Managed = c.managed
			if c.lastEnd >= 0 {
				s.Unstarted = map[AgentID]Unstarted{"lead": {N: 2, LastEnd: s.Now.Add(-c.lastEnd)}}
			}
			got := schedule(t, s)
			wantStart, wantStop := []AgentID{"lead", "bot"}, map[AgentID]StopReason{"oc": "evicted"}
			if c.held {
				wantStart, wantStop = []AgentID{"bot"}, map[AgentID]StopReason{}
			}
			if !reflect.DeepEqual(got.StartPods, wantStart) || !reflect.DeepEqual(got.StopPods, wantStop) {
				t.Errorf("StartPods %v StopPods %v, want %v %v", got.StartPods, got.StopPods, wantStart, wantStop)
			}
			if r := got.Requeue["tu_2"]; r != WaitPod {
				t.Errorf("lead's turn: requeue %q, want %q", r, WaitPod)
			}
		})
	}
}

// The wait after n failed starts in a row: none after the first, then
// StartWaitFirst doubling up to StartWaitMost, for any n.
func TestStartWait(t *testing.T) {
	want := []time.Duration{0, 0, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute}
	for n, w := range want {
		if got := StartWait(n); got != w {
			t.Errorf("StartWait(%d) = %v, want %v", n, got, w)
		}
	}
	for _, n := range []int{-1, 60, 64, 1 << 20, int(^uint(0) >> 1)} {
		if got, w := StartWait(n), map[bool]time.Duration{true: 0, false: StartWaitMost}[n <= 1]; got != w {
			t.Errorf("StartWait(%d) = %v, want %v", n, got, w)
		}
	}
}

// Without Managed (pod runs made by hand) the failed starts are not looked
// at: whatever they say, the plan is the one without them (module-map rule
// 14). Every agent has failed starts inside their wait, over pods up or
// not, turns queued or not, and room for 1 to 4 pods.
func TestUnmanagedIgnoresUnstarted(t *testing.T) {
	ids := []AgentID{"lead", "bot", "other", "oc"}
	for mask := range 1 << len(ids) {
		for room := 1; room <= 4; room++ {
			s := snap()
			s.Limits.MaxRunningPods = room
			s.Pods = map[AgentID]PodInfo{}
			for i, id := range ids {
				if mask&(1<<i) != 0 {
					s.Pods[id] = PodInfo{Run: PodRunID("pr_" + id), Connected: true, LastBusy: s.Now.Add(-time.Minute)}
				} else {
					s.Turns = append(s.Turns, queued(TurnID("tu_"+id), id, human, i+1, ""))
				}
			}
			without := Schedule(s)
			s.Unstarted = map[AgentID]Unstarted{}
			for _, id := range ids {
				s.Unstarted[id] = Unstarted{N: 5, LastEnd: s.Now}
			}
			if with := Schedule(s); !reflect.DeepEqual(with, without) {
				t.Errorf("pods %04b, room %d: with failed starts %+v, without %+v", mask, room, with, without)
			}
		}
	}
}
