package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestSearchRecordsAndAgentSubtreeIsolation(t *testing.T) {
	f := newFixture(t)
	_, devTok, _ := f.first(t, "laptop")
	c := f.serve(t)

	var rootAg, childAg, sibAg wire.Agent
	read(t, c.do("POST", "/api/v1/agents", `{"name":"root","harness":"pi","model":"m","lifetime":{"type":"standing","pod":"on_demand"},"spawn":{"disposable":"yes","standing":"yes"}}`, bearer(devTok)...), http.StatusCreated, &rootAg)
	read(t, c.do("POST", "/api/v1/agents", `{"name":"child","parent":"`+rootAg.ID+`","harness":"pi","model":"m","lifetime":{"type":"standing","pod":"on_demand"}}`, bearer(devTok)...), http.StatusCreated, &childAg)
	read(t, c.do("POST", "/api/v1/agents", `{"name":"sibling","harness":"pi","model":"m","lifetime":{"type":"standing","pod":"on_demand"}}`, bearer(devTok)...), http.StatusCreated, &sibAg)

	var tRoot, tChild, tSib wire.Turn
	read(t, c.do("POST", "/api/v1/agents/"+rootAg.ID+"/turns", `{"input":"needle root message"}`, bearer(devTok)...), http.StatusCreated, &tRoot)
	read(t, c.do("POST", "/api/v1/agents/"+childAg.ID+"/turns", `{"input":"needle child message"}`, bearer(devTok)...), http.StatusCreated, &tChild)
	read(t, c.do("POST", "/api/v1/agents/"+sibAg.ID+"/turns", `{"input":"needle sibling secret"}`, bearer(devTok)...), http.StatusCreated, &tSib)

	failure(t, c.do("GET", "/api/v1/records/search", "", bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("GET", "/api/v1/records/search?q=%20%20", "", bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("GET", "/api/v1/records/search?q=needle&subtree=true", "", bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)

	var humanAll wire.RecordSearchPage
	read(t, c.do("GET", "/api/v1/records/search?q=needle&types=turn_input", "", bearer(devTok)...), http.StatusOK, &humanAll)
	if len(humanAll.Hits) != 3 {
		t.Fatalf("human global hits = %d, want 3 (%+v)", len(humanAll.Hits), humanAll.Hits)
	}

	var rootSub wire.RecordSearchPage
	read(t, c.do("GET", "/api/v1/records/search?q=needle&agent="+rootAg.ID+"&subtree=true", "", bearer(devTok)...), http.StatusOK, &rootSub)
	if len(rootSub.Hits) != 2 {
		t.Fatalf("root subtree hits = %d, want 2", len(rootSub.Hits))
	}
	for _, h := range rootSub.Hits {
		if h.Record.Agent == sibAg.ID || strings.Contains(string(h.Record.Payload), "secret") {
			t.Fatalf("sibling leaked in root subtree: %+v", h)
		}
	}

	_, rootTok, err := f.svc.NewPodRun(ctx, domain.AgentID(rootAg.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	childRunID, childTok, err := f.svc.NewPodRun(ctx, domain.AgentID(childAg.ID), "")
	if err != nil {
		t.Fatal(err)
	}

	var podSub wire.RecordSearchPage
	read(t, c.do("GET", "/api/v1/records/search?q=needle", "", bearer(rootTok)...), http.StatusOK, &podSub)
	if len(podSub.Hits) != 2 {
		t.Fatalf("pod default subtree hits = %d, want 2", len(podSub.Hits))
	}
	failure(t, c.do("GET", "/api/v1/records/search?q=needle&agent="+sibAg.ID, "", bearer(childTok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("GET", "/api/v1/records/search?q=needle&agent="+rootAg.ID, "", bearer(childTok)...), http.StatusForbidden, wire.ErrForbidden)

	if _, err := f.st.Schedule(ctx, f.clk.now(), func(domain.Snapshot) domain.Plan {
		return domain.Plan{Dispatch: []domain.TurnID{domain.TurnID(tChild.ID)}}
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.st.AppendAdapterEvents(ctx, domain.AgentID(childAg.ID), childRunID, []domain.Event{
		{Turn: domain.TurnID(tChild.ID), Seq: 1, At: f.clk.now(), Type: "tool_start", Payload: json.RawMessage(`{"call_id":"c1","name":"grep"}`)},
		{Turn: domain.TurnID(tChild.ID), Seq: 2, At: f.clk.now(), Type: "turn_end", Payload: json.RawMessage(`{"outcome":"completed","final_text":"found leaf"}`)},
	}); err != nil {
		t.Fatal(err)
	}

	var handoff wire.SessionHandoff
	read(t, c.do("GET", "/api/v1/agents/"+childAg.ID+"/handoff", "", bearer(rootTok)...), http.StatusOK, &handoff)
	if handoff.Agent != childAg.ID || handoff.Turns != 1 || handoff.Completed != 1 || !strings.Contains(handoff.Summary, "found leaf") {
		t.Fatalf("handoff = %+v", handoff)
	}
	read(t, c.do("GET", "/api/v1/agents/"+childAg.ID+"/handoff", "", bearer(childTok)...), http.StatusOK, &handoff)
	failure(t, c.do("GET", "/api/v1/agents/"+sibAg.ID+"/handoff", "", bearer(childTok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("GET", "/api/v1/agents/ag_missing/handoff", "", bearer(devTok)...), http.StatusNotFound, wire.ErrNotFound)
}
