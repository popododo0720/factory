package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestSearchAndHandoffCLI(t *testing.T) {
	s := newServer(t)
	a := testEnv(t)
	if code, _, errs := cli(t, a, "connect", s.url, "--code", s.code(t)); code != exitOK {
		t.Fatal(errs)
	}
	if code, _, errs := cli(t, a, "agent", "create", "lead", "--harness", "pi", "--model", "m", "--spawn-disposable", "yes", "--spawn-standing", "yes"); code != exitOK {
		t.Fatal(errs)
	}
	if code, _, errs := cli(t, a, "agent", "create", "leaf", "--parent", "lead"); code != exitOK {
		t.Fatal(errs)
	}
	if code, _, errs := cli(t, a, "agent", "create", "other", "--harness", "pi", "--model", "m"); code != exitOK {
		t.Fatal(errs)
	}

	for _, bad := range [][]string{
		{"search"},
		{"search", "   "},
		{"search", "x", "--subtree"},
		{"search", "x", "--limit", "500"},
		{"handoff"},
		{"handoff", "leaf", "--max-bytes", "10"},
	} {
		if code, _, _ := cli(t, a, bad...); code != exitUsage {
			t.Errorf("%v: exit %d, want %d", bad, code, exitUsage)
		}
	}

	code, out, errs := cli(t, a, "handoff", "leaf")
	if code != exitOK || strings.TrimSpace(out) != "no prior session" {
		t.Fatalf("empty handoff: code=%d out=%q errs=%q", code, out, errs)
	}

	code, out, errs = cli(t, a, "ask", "leaf", "check fts5 search needle", "--no-wait", "--json")
	if code != exitOK {
		t.Fatalf("ask leaf: %s", errs)
	}
	var turnLeaf wire.Turn
	if err := json.Unmarshal([]byte(out), &turnLeaf); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := cli(t, a, "ask", "other", "unrelated needle secret", "--no-wait"); code != exitOK {
		t.Fatal(errs)
	}

	code, out, errs = cli(t, a, "search", "needle", "--agent", "lead", "--subtree", "--json")
	if code != exitOK {
		t.Fatalf("search subtree: %s", errs)
	}
	var page wire.RecordSearchPage
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Hits) != 1 || page.Hits[0].Record.Turn != turnLeaf.ID {
		t.Fatalf("search hits = %+v", page.Hits)
	}

	code, out, errs = cli(t, a, "search", "needle", "--agent", "leaf")
	if code != exitOK || !strings.Contains(out, "turn_input") {
		t.Fatalf("search text: code=%d out=%q errs=%q", code, out, errs)
	}

	leafID := domain.AgentID(agents(t, a)["leaf"].ID)
	runID, _, err := s.svc.NewPodRun(context.Background(), leafID, "")
	if err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(context.Background(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.Schedule(context.Background(), time.Now().UTC(), func(domain.Snapshot) domain.Plan {
		return domain.Plan{Dispatch: []domain.TurnID{domain.TurnID(turnLeaf.ID)}}
	}); err != nil {
		st2.Close()
		t.Fatal(err)
	}
	if _, err := st2.AppendAdapterEvents(context.Background(), leafID, runID, []domain.Event{
		{Turn: domain.TurnID(turnLeaf.ID), Seq: 1, At: time.Now().UTC(), Type: "turn_end", Payload: json.RawMessage(`{"outcome":"completed","final_text":"leaf ok"}`)},
	}); err != nil {
		st2.Close()
		t.Fatal(err)
	}
	st2.Close()

	code, out, errs = cli(t, a, "handoff", "leaf")
	if code != exitOK || !strings.Contains(out, "leaf ok") {
		t.Fatalf("handoff text: code=%d out=%q errs=%q", code, out, errs)
	}
	code, out, errs = cli(t, a, "handoff", "leaf", "--json")
	if code != exitOK {
		t.Fatalf("handoff json: %s", errs)
	}
	var h wire.SessionHandoff
	if err := json.Unmarshal([]byte(out), &h); err != nil {
		t.Fatal(err)
	}
	if h.Turns != 1 || h.Completed != 1 || !strings.Contains(h.Summary, "leaf ok") {
		t.Fatalf("handoff decoded = %+v", h)
	}
}
