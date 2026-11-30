package domain

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// rec builds a record of agent "bot"; seconds are offsets from t0.
func rec(id int64, turn TurnID, src EventSource, typ string, sec float64, payload string) Event {
	if payload == "" {
		payload = "{}"
	}
	return Event{ID: id, Agent: "bot", Turn: turn, Source: src, Type: typ,
		At: t0.Add(time.Duration(sec * float64(time.Second))), Payload: json.RawMessage(payload)}
}

func at(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

func turnRecords() []Event {
	const tu = "tu_1"
	return []Event{
		rec(1, tu, SourceServer, ServerTurnInput, 0, `{"input":"fix it"}`),
		rec(2, tu, SourceServer, ServerTurnState, 0, `{"state":{"type":"queued","reason":"pod_starting"}}`),
		rec(3, "", SourceServer, ServerPodStarted, 1, `{"pod_run":"pr_1"}`),
		rec(4, "", SourceServer, ServerAgentChanged, 1.5, ""), // agent-level, not shown in the turn
		rec(5, tu, SourceServer, ServerTurnState, 2, `{"state":{"type":"running"}}`),
		rec(6, tu, SourceAdapter, "context", 2, `{"model":"m1","tools":[{"name":"bash"}]}`),
		rec(7, tu, SourceAdapter, "step_start", 3, `{"step":1}`),
		rec(8, tu, SourceAdapter, "delta", 3.5, `{"step":1,"channel":"text","text":"Look"}`),
		rec(9, tu, SourceAdapter, "tool_start", 4, `{"step":1,"call_id":"c1","name":"bash","args":{"cmd":"go test"}}`),
		rec(10, tu, SourceAdapter, "tool_start", 5, `{"step":1,"call_id":"c2","parent_call_id":"c1","name":"sub"}`),
		rec(11, "tu_other", SourceAdapter, "step_start", 5.5, `{"step":1}`), // another turn
		rec(12, tu, SourceAdapter, "tool_end", 6, `{"call_id":"c2","result":"ok"}`),
		rec(13, tu, SourceAdapter, "tool_end", 8, `{"call_id":"c1","result":{"exit":1},"is_error":true}`),
		rec(14, tu, SourceAdapter, "step_end", 9, `{"step":1,"text":"Looked","reasoning":"hm","model":"m1","usage":{"input":10,"output":5,"cost_usd":0.25}}`),
		rec(15, tu, SourceDerived, DerivedContextChange, 9, `{"system_prompt_changed":true}`),
		rec(16, tu, SourceAdapter, "note", 9.5, `{"kind":"retry"}`),
		rec(17, tu, SourceAdapter, "step_start", 10, `{"step":2}`),
		rec(18, tu, SourceAdapter, "step_end", 12, `{"step":2,"text":"Done"}`),
		rec(19, tu, SourceAdapter, "turn_end", 12, `{"outcome":"completed"}`),
		rec(20, tu, SourceServer, ServerTurnState, 12, `{"state":{"type":"done","outcome":"completed"}}`),
	}
}

// Rows of a turn: steps with their tool calls, the records in between, in order.
func TestProjectTurn(t *testing.T) {
	items := ProjectTurn("tu_1", turnRecords())
	var kinds []string
	for _, it := range items {
		switch it := it.(type) {
		case StepItem:
			kinds = append(kinds, "step")
		case RecordItem:
			kinds = append(kinds, it.Event.Type)
		}
	}
	want := []string{ServerTurnInput, ServerTurnState, ServerPodStarted, ServerTurnState,
		"step", DerivedContextChange, "note", "step", ServerTurnState}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("rows %v\nwant %v", kinds, want)
	}

	s1 := items[4].(StepItem).Step
	want1 := Step{Index: 1, StartedAt: at(3), EndedAt: at(9), Text: "Looked", Reasoning: "hm", Model: "m1",
		Usage: Usage{Input: 10, Output: 5, CostUSD: 0.25},
		ToolCalls: []ToolCall{
			{ID: "c1", Name: "bash", Args: json.RawMessage(`{"cmd":"go test"}`), Result: json.RawMessage(`{"exit":1}`), IsError: true, StartedAt: at(4), EndedAt: at(8)},
			{ID: "c2", ParentID: "c1", Name: "sub", Result: json.RawMessage(`"ok"`), StartedAt: at(5), EndedAt: at(6)},
		}}
	if !reflect.DeepEqual(s1, want1) {
		t.Fatalf("step 1\n got %+v\nwant %+v", s1, want1)
	}
	if s2 := items[7].(StepItem).Step; s2.Index != 2 || s2.Text != "Done" || !s2.EndedAt.Equal(at(12)) {
		t.Fatalf("step 2 = %+v", s2)
	}
}

// A turn that went back to the queue (limited) and ran again shows both attempts.
func TestProjectTurnRetriedAttempt(t *testing.T) {
	const tu = "tu_1"
	evs := []Event{
		rec(1, tu, SourceServer, ServerTurnState, 0, `{"state":{"type":"running"}}`),
		rec(2, tu, SourceAdapter, "step_start", 1, `{"step":1}`),
		rec(3, tu, SourceAdapter, "turn_end", 2, `{"outcome":"limited"}`),
		rec(4, tu, SourceServer, ServerTurnState, 2, `{"state":{"type":"queued","reason":"login_not_ready"}}`),
		rec(5, tu, SourceServer, ServerTurnState, 3, `{"state":{"type":"running"}}`),
		rec(6, tu, SourceAdapter, "step_start", 4, `{"step":1}`),
		rec(7, tu, SourceAdapter, "step_end", 5, `{"step":1,"text":"second"}`),
	}
	items := ProjectTurn(tu, evs)
	if len(items) != 5 {
		t.Fatalf("%d rows: %+v", len(items), items)
	}
	first, second := items[1].(StepItem).Step, items[4].(StepItem).Step
	if !first.EndedAt.IsZero() || second.Text != "second" || !second.StartedAt.Equal(at(4)) {
		t.Fatalf("attempts: %+v / %+v", first, second)
	}
}

// Records that do not fit a step are kept as rows, never dropped silently.
func TestProjectTurnKeepsMisfits(t *testing.T) {
	const tu = "tu_1"
	evs := []Event{
		rec(1, tu, SourceAdapter, "tool_start", 1, `{"step":9,"call_id":"c1","name":"x"}`), // no such step
		rec(2, tu, SourceAdapter, "tool_end", 2, `{"call_id":"nope"}`),
		rec(3, tu, SourceAdapter, "step_end", 3, `{"step":4}`),
		rec(4, tu, SourceAdapter, "step_start", 4, `not json`),
	}
	items := ProjectTurn(tu, evs)
	if len(items) != 4 {
		t.Fatalf("%d rows, want 4", len(items))
	}
	for _, it := range items {
		if _, ok := it.(RecordItem); !ok {
			t.Fatalf("misfit became %#v", it)
		}
	}
}

// §10 stage 2 and review 4-5 #12: an instruction, tool or model change
// produces one derived context_change.
func TestDiffContext(t *testing.T) {
	base := `{"system_prompt":"be brief","tools":[{"name":"bash"},{"name":"read"}],"model":"m1"}`
	if c := DiffContext(nil, json.RawMessage(base)); c != nil {
		t.Fatalf("first snapshot: %+v", c)
	}
	if c := DiffContext(json.RawMessage(base), json.RawMessage(base)); c != nil {
		t.Fatalf("same snapshot: %+v", c)
	}
	next := `{"system_prompt":"be very brief","tools":[{"name":"bash"},{"name":"web"},{"name":"edit"}],"model":"m2"}`
	got := DiffContext(json.RawMessage(base), json.RawMessage(next))
	want := &ContextChange{SystemPromptChanged: true, ToolsAdded: []string{"edit", "web"}, ToolsRemoved: []string{"read"}, ModelFrom: "m1", ModelTo: "m2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	onlyModel := strings.Replace(base, `"m1"`, `"m2"`, 1)
	if c := DiffContext(json.RawMessage(base), json.RawMessage(onlyModel)); c == nil || c.SystemPromptChanged || c.ModelTo != "m2" || c.ToolsAdded != nil {
		t.Fatalf("model change: %+v", c)
	}
	if c := DiffContext(json.RawMessage(base), json.RawMessage(`oops`)); c != nil {
		t.Fatalf("bad payload: %+v", c)
	}
}

// Rationale 4-6: a context_change is a line, so it lists names up to a
// size and counts the rest, per list; a model name over maxModelName is left
// out, never cut; and whether anything changed is asked of the whole
// difference, so a change of one long name still gives a record.
func TestDiffContextLeavesOutWhatIsTooLong(t *testing.T) {
	snap := func(model string, names ...string) json.RawMessage {
		tools := make([]map[string]string, len(names))
		for i, n := range names {
			tools[i] = map[string]string{"name": n}
		}
		b, _ := json.Marshal(map[string]any{"system_prompt": "p", "model": model, "tools": tools})
		return b
	}
	giant := "!" + strings.Repeat("x", maxListedNames)
	fits := strings.Repeat("f", maxListedNames-len("bash")-len("edit"))
	for _, c := range []struct {
		name       string
		prev, next json.RawMessage
		want       *ContextChange
	}{
		{"a giant name does not push out the ones after it", snap("m", "bash"), snap("m", "bash", giant, "edit", "web"),
			&ContextChange{ToolsAdded: []string{"edit", "web"}, ToolsAddedOmitted: 1}},
		{"only a giant name: a record that counts it", snap("m", "bash"), snap("m", "bash", giant),
			&ContextChange{ToolsAddedOmitted: 1}},
		{"exactly the limit is listed", snap("m"), snap("m", "bash", "edit", fits),
			&ContextChange{ToolsAdded: []string{"bash", "edit", fits}}},
		{"one byte over: the last that does not fit is counted", snap("m"), snap("m", "bash", "edit", fits+"g"),
			&ContextChange{ToolsAdded: []string{"bash", "edit"}, ToolsAddedOmitted: 1}},
		{"each list has its own limit", snap("m", giant, "old"), snap("m", "new", giant+"2"),
			&ContextChange{ToolsAdded: []string{"new"}, ToolsAddedOmitted: 1, ToolsRemoved: []string{"old"}, ToolsRemovedOmitted: 1}},
		{"a model name at the limit", snap(strings.Repeat("a", maxModelName)), snap(strings.Repeat("b", maxModelName)),
			&ContextChange{ModelFrom: strings.Repeat("a", maxModelName), ModelTo: strings.Repeat("b", maxModelName)}},
		{"a model name over it, either side", snap("m1"), snap(strings.Repeat("b", maxModelName+1)),
			&ContextChange{ModelOmitted: true}},
		{"a long model that did not change", snap(strings.Repeat("a", 1<<20), "x"), snap(strings.Repeat("a", 1<<20), "x"), nil},
	} {
		if got := DiffContext(c.prev, c.next); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, short(got), short(c.want))
		}
	}
}

// short is c with its long names cut, for a failure message.
func short(c *ContextChange) any {
	if c == nil {
		return nil
	}
	cut := func(ns []string) (out []string) {
		for _, n := range ns {
			if len(n) > 20 {
				n = n[:20] + "…"
			}
			out = append(out, n)
		}
		return out
	}
	d := *c
	d.ToolsAdded, d.ToolsRemoved = cut(c.ToolsAdded), cut(c.ToolsRemoved)
	d.ModelFrom, d.ModelTo = cut([]string{c.ModelFrom})[0], cut([]string{c.ModelTo})[0]
	return d
}

// Review 4-5 #10 and §10 stage 2: durations come from Event.At, the runner's
// stamp, not from when the server stored a record. The records here were
// stored long after they happened (a server down for 5 minutes); the split
// still shows the real times.
func TestProjectTimeline(t *testing.T) {
	evs := turnRecords()
	tl := ProjectTimeline("tu_1", evs)
	want := Timeline{
		Input: []Span{{at(0), at(3)}},
		Model: []Span{{at(3), at(4)}, {at(8), at(9)}, {at(10), at(12)}},
		Tools: []Span{{at(4), at(8)}}, // c2 runs inside c1
	}
	if !reflect.DeepEqual(tl, want) {
		t.Fatalf("timeline\n got %+v\nwant %+v", tl, want)
	}
	// Records reach the store in a burst after the outage; only At matters.
	for i := range evs {
		evs[i].ID += 1000
	}
	if !reflect.DeepEqual(ProjectTimeline("tu_1", evs), want) {
		t.Fatal("timeline depends on something other than Event.At")
	}
	if tl := ProjectTimeline("tu_1", nil); tl.Input != nil || tl.Model != nil || tl.Tools != nil {
		t.Fatalf("empty: %+v", tl)
	}
}
