package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSummarizeSessionOrdersTurnsAndCapsUTF8(t *testing.T) {
	empty := SummarizeSession("ag_1", "", nil, 0)
	if empty.Turns != 0 || !strings.Contains(empty.Summary, "## Session Handoff (none)") {
		t.Fatalf("empty handoff = %+v", empty)
	}

	evs := []Event{
		{ID: 1, Agent: "ag_1", Turn: "tu_1", Source: SourceServer, Type: ServerTurnInput, Payload: json.RawMessage(`{"input":"  fix   build  "}`)},
		{ID: 2, Agent: "ag_1", Turn: "tu_1", Source: SourceAdapter, Type: adapterToolStart, Payload: json.RawMessage(`{"call_id":"c1","name":"bash"}`)},
		{ID: 3, Agent: "ag_1", Turn: "tu_1", Source: SourceAdapter, Type: adapterToolStart, Payload: json.RawMessage(`{"call_id":"c2","name":"bash"}`)},
		{ID: 4, Agent: "ag_1", Turn: "tu_1", Source: SourceAdapter, Type: adapterToolStart, Payload: json.RawMessage(`{"call_id":"c3","name":"read"}`)},
		{ID: 5, Agent: "ag_1", Turn: "tu_1", Source: SourceAdapter, Type: adapterStepEnd, Payload: json.RawMessage(`{"step":1,"text":"step fallback answer"}`)},
		{ID: 6, Agent: "ag_1", Turn: "tu_1", Source: SourceAdapter, Type: adapterTurnEnd, Payload: json.RawMessage(`{"outcome":"completed"}`)},
		{ID: 7, Agent: "ag_1", Turn: "tu_2", Source: SourceServer, Type: ServerTurnInput, Payload: json.RawMessage(`{"input":"deploy 한글 테스트 "}`)},
		{ID: 8, Agent: "ag_1", Turn: "tu_2", Source: SourceAdapter, Type: adapterTurnEnd, Payload: json.RawMessage(`{"outcome":"failed","error":"connection refused"}`)},
		{ID: 9, Agent: "ag_1", Turn: "tu_3", Source: SourceServer, Type: ServerTurnInput, Payload: json.RawMessage(`{"input":"cancel me"}`)},
		{ID: 10, Agent: "ag_1", Turn: "tu_3", Source: SourceAdapter, Type: adapterTurnEnd, Payload: json.RawMessage(`{"outcome":"aborted"}`)},
	}

	h := SummarizeSession("ag_1", "se_1", evs, 0)
	if h.Turns != 3 || h.Completed != 1 || h.Failed != 1 || h.Aborted != 1 {
		t.Fatalf("counts = %+v", h)
	}
	if h.Items[0].Input != "fix build" || strings.Join(h.Items[0].Tools, ",") != "bash,read" || h.Items[0].FinalText != "step fallback answer" {
		t.Fatalf("item[0] = %+v", h.Items[0])
	}
	if h.Items[1].Error != "connection refused" {
		t.Fatalf("item[1] = %+v", h.Items[1])
	}
	if !strings.Contains(h.Summary, "tools=bash,read") || !strings.Contains(h.Summary, "err=connection refused") {
		t.Fatalf("summary = %s", h.Summary)
	}

	capped := SummarizeSession("ag_1", "se_1", evs, MinHandoffMaxBytes)
	if len(capped.Summary) > MinHandoffMaxBytes {
		t.Fatalf("capped len = %d > %d", len(capped.Summary), MinHandoffMaxBytes)
	}
}
