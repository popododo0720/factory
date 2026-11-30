package domain

import (
	"strings"
	"testing"
	"time"
)

// Review 4-5 #11 and §10 stage 2: only adapter records are deduped, by
// (agent, pod run, seq); server and derived records never collide.
func TestReplayKey(t *testing.T) {
	a := Event{Agent: "a", PodRun: "pr_1", Seq: 7, Source: SourceAdapter}
	b := a
	b.Agent = "b"
	ka, _ := a.ReplayKey()
	kb, _ := b.ReplayKey()
	if ka == kb {
		t.Fatal("two agents' records share a replay key")
	}
	c := a
	c.PodRun = "pr_2"
	if kc, _ := c.ReplayKey(); kc == ka {
		t.Fatal("a restarted pod's records share a replay key with the old run")
	}
	for _, src := range []EventSource{SourceServer, SourceDerived} {
		e := a
		e.Source = src
		if _, ok := e.ReplayKey(); ok {
			t.Fatalf("%s record has a replay key", src)
		}
	}
}

func TestSessionTitle(t *testing.T) {
	long := strings.Repeat("가", 100)
	for in, want := range map[string]string{
		"fix the build\nthen push": "fix the build",
		"windows line\r\nnext":     "windows line",
		long:                       strings.Repeat("가", 80),
		"":                         "",
	} {
		if got := SessionTitle(in); got != want {
			t.Errorf("SessionTitle(%q) = %q", in, got)
		}
	}
}

func TestTurnEnd(t *testing.T) {
	end := func(src EventSource, typ, payload string) Event {
		return Event{Source: src, Type: typ, Payload: []byte(payload)}
	}
	for _, c := range []struct {
		e       Event
		outcome string
		d       TurnEndDetail
		ok      bool
	}{
		{end(SourceAdapter, "turn_end", `{"type":"turn_end","turn_id":"t","outcome":"completed","final_text":"done"}`), "completed", TurnEndDetail{FinalText: "done"}, true},
		{end(SourceAdapter, "turn_end", `{"outcome":"limited","error":"429","retry_after_s":60}`), "limited", TurnEndDetail{Error: "429", RetryAfter: time.Minute}, true},
		{end(SourceAdapter, "turn_end", `{"outcome":7}`), "", TurnEndDetail{}, true},
		{end(SourceAdapter, "step_end", `{"outcome":"completed"}`), "", TurnEndDetail{}, false},
		{end(SourceServer, "turn_end", `{"outcome":"completed"}`), "", TurnEndDetail{}, false},
	} {
		o, d, ok := TurnEnd(c.e)
		if o != c.outcome || d != c.d || ok != c.ok {
			t.Errorf("%s %s: %q %+v %v", c.e.Type, c.e.Payload, o, d, ok)
		}
	}
}

func TestIsContext(t *testing.T) {
	for _, c := range []struct {
		e    Event
		want bool
	}{
		{Event{Source: SourceAdapter, Type: "context"}, true},
		{Event{Source: SourceAdapter, Type: "step_start"}, false},
		{Event{Source: SourceServer, Type: "context"}, false},
		{Event{Source: SourceDerived, Type: "context"}, false},
	} {
		if e, want := c.e, c.want; IsContext(e) != want {
			t.Errorf("%s %s: want %v", e.Source, e.Type, want)
		}
	}
}
