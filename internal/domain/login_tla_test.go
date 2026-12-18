package domain

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func loginStateName(s LoginState) string {
	switch loginStateValue(s).(type) {
	case LoginReady:
		return "ready"
	case LoginCooling:
		return "cooling"
	default:
		return "needs_human"
	}
}

func turnStateName(s TurnState) string {
	switch stateValue(s).(type) {
	case Running:
		return "running"
	case Done:
		return "done"
	default:
		return "queued"
	}
}

func emitLoginTrace(t *testing.T, f *os.File, action string, l1, l2 LoginState, cred map[LoginID]bool, podLogin string, tu TurnState) {
	t.Helper()
	if f == nil {
		return
	}
	state := map[string]any{
		"logins": map[string]string{
			"l1": loginStateName(l1),
			"l2": loginStateName(l2),
		},
		"hasCred": map[string]bool{
			"l1": cred["l1"],
			"l2": cred["l2"],
		},
		"podLogin":          podLogin,
		"turnState":         turnStateName(tu),
		"lastDispatchValid": true,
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

func TestLoginKeeperTraceConformance(t *testing.T) {
	var tf *os.File
	if p := os.Getenv("TLA_LOGIN_TRACE_OUT"); p != "" {
		var err error
		tf, err = os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer tf.Close()
	}

	now := t0
	l1 := Login{ID: "l1", Harness: "pi", Group: "team", State: LoginNeedsHuman{}}
	l2 := Login{ID: "l2", Harness: "pi", Group: "team", State: LoginNeedsHuman{}}
	cred := map[LoginID]bool{"l1": false, "l2": false}
	validUntil := map[LoginID]time.Time{}
	podLogin := "none"
	tu := Turn{ID: "tu_1", Agent: "bot", From: human, State: Queued{}, CreatedAt: now}
	emitLoginTrace(t, tf, "", l1.State, l2.State, cred, podLogin, tu.State)

	validUntil["l1"] = now.Add(time.Hour)
	st, ok := ApplyKeeperCredential(l1.State, validUntil["l1"], now)
	if !ok {
		t.Fatal("l1 cred failed")
	}
	l1.State = st
	cred["l1"] = true
	emitLoginTrace(t, tf, "KeeperPublishCred", l1.State, l2.State, cred, podLogin, tu.State)

	validUntil["l2"] = now.Add(time.Hour)
	st, ok = ApplyKeeperCredential(l2.State, validUntil["l2"], now)
	if !ok {
		t.Fatal("l2 cred failed")
	}
	l2.State = st
	cred["l2"] = true
	emitLoginTrace(t, tf, "KeeperPublishCred", l1.State, l2.State, cred, podLogin, tu.State)

	bot := Agent{ID: "bot", Harness: "pi", Model: "m", Lifetime: Standing{AlwaysOn}, Grants: Grants{LoginGroup: "team"}}
	plan := Schedule(Snapshot{
		Now:     now,
		Agents:  []Agent{bot},
		Turns:   []Turn{tu},
		Logins:  []Login{l1, l2},
		Keepers: map[LoginID]bool{"l1": true, "l2": true},
		Pods:    map[AgentID]PodInfo{"bot": {Run: "pr_1", Connected: true}},
		Limits:  Limits{MaxDepth: 2, MaxChildren: 2, MaxRunningPods: 2, MaxAlwaysOnPods: 1, SleepAfterIdle: time.Minute},
	})
	if plan.Deliver["bot"] != "l1" || len(plan.Dispatch) != 1 {
		t.Fatalf("deliver l1: %+v", plan)
	}
	podLogin = "l1"
	tu.State = Running{StartedAt: now}
	emitLoginTrace(t, tf, "DeliverAndDispatch", l1.State, l2.State, cred, podLogin, tu.State)

	held := LoginID("l1")
	nextSt, ch := OnTurnEnd(tu, "limited", TurnEndDetail{RetryAfter: 5 * time.Minute}, &held, now.Add(time.Second))
	if ch == nil || ch.Login != "l1" {
		t.Fatalf("expected l1 cooling: %+v", ch)
	}
	l1.State = ch.To
	tu.State = nextSt
	emitLoginTrace(t, tf, "TurnLimited", l1.State, l2.State, cred, podLogin, tu.State)

	validUntil["l1"] = now.Add(2 * time.Hour)
	st, ok = ApplyKeeperCredential(l1.State, validUntil["l1"], now.Add(2*time.Second))
	if !ok {
		t.Fatal("refresh while cooling failed")
	}
	l1.State = st
	emitLoginTrace(t, tf, "KeeperPublishCred", l1.State, l2.State, cred, podLogin, tu.State)

	held2 := LoginID("l1")
	plan = Schedule(Snapshot{
		Now:     now.Add(2 * time.Second),
		Agents:  []Agent{bot},
		Turns:   []Turn{tu},
		Logins:  []Login{l1, l2},
		Keepers: map[LoginID]bool{"l1": true, "l2": true},
		Pods:    map[AgentID]PodInfo{"bot": {Run: "pr_1", Connected: true, Login: &held2}},
		Limits:  Limits{MaxDepth: 2, MaxChildren: 2, MaxRunningPods: 2, MaxAlwaysOnPods: 1, SleepAfterIdle: time.Minute},
	})
	if plan.Deliver["bot"] != "l2" || len(plan.Dispatch) != 1 {
		t.Fatalf("failover l2: %+v", plan)
	}
	podLogin = "l2"
	tu.State = Running{StartedAt: now.Add(2 * time.Second)}
	emitLoginTrace(t, tf, "DeliverAndDispatch", l1.State, l2.State, cred, podLogin, tu.State)

	held2 = LoginID("l2")
	nextSt, ch = OnTurnEnd(tu, "auth_required", TurnEndDetail{Error: "revoked"}, &held2, now.Add(3*time.Second))
	l2.State = ch.To
	cred["l2"] = false
	tu.State = nextSt
	emitLoginTrace(t, tf, "TurnAuthRequired", l1.State, l2.State, cred, podLogin, tu.State)

	coolEnd := now.Add(6 * time.Minute)
	vu1 := validUntil["l1"]
	l1.State = EndCoolingState(&vu1, coolEnd)
	emitLoginTrace(t, tf, "EndCooling", l1.State, l2.State, cred, podLogin, tu.State)

	heldPrev := LoginID("l2")
	plan = Schedule(Snapshot{
		Now:     coolEnd,
		Agents:  []Agent{bot},
		Turns:   []Turn{tu},
		Logins:  []Login{l1, l2},
		Keepers: map[LoginID]bool{"l1": true, "l2": true},
		Pods:    map[AgentID]PodInfo{"bot": {Run: "pr_1", Connected: true, Login: &heldPrev}},
		Limits:  Limits{MaxDepth: 2, MaxChildren: 2, MaxRunningPods: 2, MaxAlwaysOnPods: 1, SleepAfterIdle: time.Minute},
	})
	if plan.Deliver["bot"] != "l1" || len(plan.Dispatch) != 1 {
		t.Fatalf("failover back to l1: %+v", plan)
	}
	podLogin = "l1"
	tu.State = Running{StartedAt: coolEnd}
	emitLoginTrace(t, tf, "DeliverAndDispatch", l1.State, l2.State, cred, podLogin, tu.State)

	nextSt, _ = OnTurnEnd(tu, "completed", TurnEndDetail{FinalText: "ok"}, &held, coolEnd.Add(time.Second))
	tu.State = nextSt
	emitLoginTrace(t, tf, "TurnComplete", l1.State, l2.State, cred, podLogin, tu.State)
}
