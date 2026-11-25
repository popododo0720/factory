package domain

import (
	"strings"
	"testing"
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
