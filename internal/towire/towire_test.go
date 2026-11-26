package towire

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

var t0 = time.Date(2026, 11, 25, 10, 0, 0, 123456789, time.FixedZone("KST", 9*3600))

func js(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTurnState(t *testing.T) {
	for _, c := range []struct {
		s    domain.TurnState
		want string
	}{
		{domain.Queued{}, `{"type":"queued","reason":""}`},
		{domain.Queued{Reason: domain.WaitCapacity}, `{"type":"queued","reason":"capacity"}`},
		{domain.Running{StartedAt: t0}, `{"type":"running","started_at":"2026-11-25T01:00:00.123456789Z"}`},
		{domain.Done{Outcome: domain.Completed, EndedAt: t0}, `{"type":"done","outcome":"completed","final_text":"","error":"","ended_at":"2026-11-25T01:00:00.123456789Z"}`},
		{domain.Done{Outcome: domain.Failed, FinalText: "half", Error: "pod stopped", EndedAt: t0}, `{"type":"done","outcome":"failed","final_text":"half","error":"pod stopped","ended_at":"2026-11-25T01:00:00.123456789Z"}`},
	} {
		w, err := TurnState(c.s)
		if got := js(t, w); err != nil || got != c.want {
			t.Errorf("%#v: %s, %v", c.s, got, err)
		}
	}
	for _, bad := range []domain.TurnState{nil, &domain.Queued{}, &domain.Done{}} {
		if _, err := TurnState(bad); err == nil {
			t.Errorf("%#v converted", bad)
		}
	}
}

func TestPrincipal(t *testing.T) {
	for _, c := range []struct {
		p    domain.Principal
		want string
	}{
		{domain.UserPrincipal("dv_1"), `{"type":"user","device":"dv_1"}`},
		{domain.AgentPrincipal("ag_1"), `{"type":"agent","agent":"ag_1"}`},
		{domain.SystemPrincipal(), `{"type":"system"}`},
		{domain.Principal{}, `{"type":""}`},
	} {
		if got := js(t, Principal(c.p)); got != c.want {
			t.Errorf("%+v: %s", c.p, got)
		}
	}
}

func TestTurnAndInput(t *testing.T) {
	parent := domain.TurnID("tu_0")
	tu := domain.Turn{ID: "tu_1", Session: "se_1", Agent: "ag_2", From: domain.AgentPrincipal("ag_1"), ParentTurn: &parent,
		Input: "go", State: domain.Queued{}, CreatedAt: t0}
	w, err := Turn(tu)
	if got := js(t, w); err != nil || got != `{"id":"tu_1","session":"se_1","agent":"ag_2","from":{"type":"agent","agent":"ag_1"},"parent_turn":"tu_0","input":"go",`+
		`"state":{"type":"queued","reason":""},"created_at":"2026-11-25T01:00:00.123456789Z"}` {
		t.Errorf("turn: %s, %v", got, err)
	}
	if got := js(t, TurnInput(tu)); got != `{"from":{"type":"agent","agent":"ag_1"},"parent_turn":"tu_0","session":"se_1","input":"go"}` {
		t.Errorf("input: %s", got)
	}
	tu.ParentTurn, tu.From = nil, domain.UserPrincipal("dv_1")
	if got := js(t, TurnInput(tu)); got != `{"from":{"type":"user","device":"dv_1"},"session":"se_1","input":"go"}` {
		t.Errorf("input of a user: %s", got)
	}
	tu.State = nil
	if _, err := Turn(tu); err == nil {
		t.Error("a turn of no state")
	}
}
