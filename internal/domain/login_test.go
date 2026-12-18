package domain

import (
	"testing"
	"time"
)

func lgp(id LoginID) *LoginID { return &id }

func queued(id TurnID, agent AgentID, from Principal, sec int, r WaitReason) Turn {
	return Turn{ID: id, Agent: agent, From: from, State: Queued{Reason: r}, CreatedAt: t0.Add(time.Duration(sec) * time.Second)}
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

func TestLoginStateTransitionsAndAuthz(t *testing.T) {
	if !CanManageLogins(human) {
		t.Fatal("human must be allowed to manage logins")
	}
	if CanManageLogins(AgentPrincipal("lead")) || CanManageLogins(SystemPrincipal()) || CanManageLogins(Principal{}) {
		t.Fatal("non-human managed logins")
	}

	now := t0
	future := now.Add(time.Hour)
	past := now.Add(-time.Second)
	if _, ok := ApplyKeeperCredential(LoginNeedsHuman{}, past, now); ok {
		t.Fatal("expired credential accepted")
	}
	st, ok := ApplyKeeperCredential(LoginNeedsHuman{Why: "none"}, future, now)
	if !ok || st != (LoginReady{ValidUntil: future.UTC()}) {
		t.Fatalf("ready transition = %#v %v", st, ok)
	}
	cooling := LoginCooling{Until: now.Add(5 * time.Minute)}
	st, ok = ApplyKeeperCredential(cooling, future, now)
	if !ok || st != cooling {
		t.Fatalf("cooling must be preserved on refresh: %#v %v", st, ok)
	}
	if got := EndCoolingState(&future, now); got != (LoginReady{ValidUntil: future.UTC()}) {
		t.Fatalf("EndCoolingState ready = %#v", got)
	}
	if got := EndCoolingState(&past, now); got != (LoginNeedsHuman{Why: "credential expired while cooling"}) {
		t.Fatalf("EndCoolingState expired = %#v", got)
	}
	if got := ApplyKeeperNeedsLogin(""); got != (LoginNeedsHuman{Why: "needs login"}) {
		t.Fatalf("ApplyKeeperNeedsLogin = %#v", got)
	}
}
