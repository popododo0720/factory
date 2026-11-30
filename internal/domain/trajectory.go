package domain

import (
	"encoding/json"
	"sort"
	"time"
)

type Step struct {
	Index     int64 // the adapter's step number, 1, 2, 3, … within the turn
	StartedAt time.Time
	EndedAt   time.Time // zero while the step is open
	Text      string
	Reasoning string
	Model     string
	Usage     Usage
	ToolCalls []ToolCall
}

type ToolCall struct {
	ID        string
	ParentID  string // nested sub-tool call, "" at top level
	Name      string
	Args      json.RawMessage
	Result    json.RawMessage
	IsError   bool
	StartedAt time.Time
	EndedAt   time.Time // zero while the call runs
}

type Usage struct {
	Input, Output, CacheRead, CacheWrite int64
	CostUSD                              float64
}

// TurnItem is one row of a turn's detail view, in record order. Closed.
type TurnItem interface{ isTurnItem() }

type (
	// StepItem sits where its step_start was.
	StepItem struct{ Step Step }
	// RecordItem is everything that is not part of a step: the turn's server
	// and derived records (turn_input, turn_state, turn_abort, context_change,
	// …), the adapter's note, the agent's own turn-less pod_started /
	// pod_stopped / credential_sent, and any adapter step or tool record that
	// does not fit a step (kept, so nothing is hidden).
	RecordItem struct{ Event Event }
)

func (StepItem) isTurnItem()   {}
func (RecordItem) isTurnItem() {}

// turnlessInTurn are the agent-level records shown inside an open turn.
var turnlessInTurn = map[string]bool{
	ServerPodStarted:     true,
	ServerPodStopped:     true,
	ServerCredentialSent: true,
}

// ProjectTurn folds records into the rows of one turn. `events` are the
// agent's records from the turn's first record to its last, the turn-less
// ones in between included, in ID order. A turn that went back to the queue
// and ran again shows both attempts, split by its turn_state records. Records of other turns are skipped,
// and so are the adapter's delta, context, ready and turn_end lines: deltas
// are repeated by step_end, the context is shown as context_change, and the
// end as turn_state.
func ProjectTurn(turn TurnID, events []Event) []TurnItem {
	type row struct {
		step *Step
		ev   Event
	}
	var rows []row
	steps := map[int64]*Step{}
	type callAt struct {
		step *Step
		i    int
	}
	calls := map[string]callAt{}
	keep := func(e Event) { rows = append(rows, row{ev: e}) }

	for _, e := range events {
		if e.Turn == "" {
			if turnlessInTurn[e.Type] {
				keep(e)
			}
			continue
		}
		if e.Turn != turn {
			continue
		}
		if e.Source != SourceAdapter {
			if e.Type == ServerTurnState {
				// A turn sent back to the queue (limited, auth_required) runs
				// again from step 1; its earlier attempt stays as it was.
				steps = map[int64]*Step{}
				calls = map[string]callAt{}
			}
			keep(e)
			continue
		}
		var l adapterLine
		switch e.Type {
		case adapterStepStart, adapterStepEnd, adapterToolStart, adapterToolEnd:
			if json.Unmarshal(e.Payload, &l) != nil {
				keep(e)
				continue
			}
		case adapterNote:
			keep(e)
			continue
		default:
			continue
		}
		switch e.Type {
		case adapterStepStart:
			if steps[l.Step] != nil {
				keep(e)
				continue
			}
			s := &Step{Index: l.Step, StartedAt: e.At}
			steps[l.Step] = s
			rows = append(rows, row{step: s})
		case adapterStepEnd:
			s := steps[l.Step]
			if s == nil || !s.EndedAt.IsZero() {
				keep(e)
				continue
			}
			s.EndedAt = e.At
			s.Text, s.Reasoning, s.Model = l.Text, l.Reasoning, l.Model
			if l.Usage != nil {
				s.Usage = Usage(*l.Usage)
			}
		case adapterToolStart:
			s := steps[l.Step]
			if _, dup := calls[l.CallID]; s == nil || dup {
				keep(e)
				continue
			}
			s.ToolCalls = append(s.ToolCalls, ToolCall{
				ID: l.CallID, ParentID: l.ParentCallID, Name: l.Name, Args: l.Args, StartedAt: e.At,
			})
			calls[l.CallID] = callAt{s, len(s.ToolCalls) - 1}
		case adapterToolEnd:
			c, ok := calls[l.CallID]
			if !ok || !c.step.ToolCalls[c.i].EndedAt.IsZero() {
				keep(e)
				continue
			}
			tc := &c.step.ToolCalls[c.i]
			tc.Result, tc.IsError, tc.EndedAt = l.Result, l.IsError, e.At
		}
	}

	items := make([]TurnItem, 0, len(rows))
	for _, r := range rows {
		if r.step != nil {
			items = append(items, StepItem{Step: *r.step})
		} else {
			items = append(items, RecordItem{Event: r.ev})
		}
	}
	return items
}

// ContextChange is the content of a context_change record.
type ContextChange struct {
	SystemPromptChanged bool
	ToolsAdded          []string // sorted; the names that fit (listed)
	ToolsRemoved        []string // sorted; the names that fit (listed)
	ModelFrom, ModelTo  string   // both "" when the model is unchanged, or ModelOmitted
	// What the record leaves out. The two "context" records have all of it.
	ToolsAddedOmitted   int  // added names not in ToolsAdded
	ToolsRemovedOmitted int  // removed names not in ToolsRemoved
	ModelOmitted        bool // the model changed and a name is over maxModelName
}

// A context_change is a line someone reads, made from two snapshots of up to
// 16 MiB each, so it carries names up to a size and counts the rest. Bytes
// of the names themselves, not of their JSON.
const (
	maxListedNames = 16 << 10 // per list, the sum of the names' lengths
	maxModelName   = 256      // per name
)

// listed goes through sorted names once: a name is listed when it fits in
// what is left of maxListedNames, else it is counted. Names are distinct, so
// a list holds at most maxListedNames+1 of them.
func listed(sorted []string) (list []string, omitted int) {
	left := maxListedNames
	for _, n := range sorted {
		if len(n) > left {
			omitted++
			continue
		}
		left -= len(n)
		list = append(list, n)
	}
	return list, omitted
}

// DiffContext compares two consecutive adapter "context" snapshots of a session
// and returns the derived record to append, or nil when nothing changed. A nil
// prev (the session's first snapshot) or a payload that does not decode gives
// nil: there is nothing to compare. Tools are compared by the names of the
// items that are objects with a string "name"; an item of another shape
// (the schema allows any) names no tool and changes nothing here.
func DiffContext(prev, next json.RawMessage) *ContextChange {
	if prev == nil {
		return nil
	}
	var a, b adapterLine
	if json.Unmarshal(prev, &a) != nil || json.Unmarshal(next, &b) != nil {
		return nil
	}
	was, now := toolNames(a.Tools), toolNames(b.Tools)
	var added, removed []string
	for n := range now {
		if !was[n] {
			added = append(added, n)
		}
	}
	for n := range was {
		if !now[n] {
			removed = append(removed, n)
		}
	}
	// Whether anything changed is asked of the whole difference, before
	// anything is left out.
	if a.SystemPrompt == b.SystemPrompt && a.Model == b.Model && added == nil && removed == nil {
		return nil
	}
	sort.Strings(added)
	sort.Strings(removed)
	c := ContextChange{SystemPromptChanged: a.SystemPrompt != b.SystemPrompt, ToolsAdded: added, ToolsRemoved: removed}
	if a.Model != b.Model {
		c.ModelFrom, c.ModelTo = a.Model, b.Model
	}
	c = Bound(c)
	return &c
}

// Bound leaves out of c what a context_change does not carry: of each
// sorted list, the names past maxListedNames (counted), and model names over
// maxModelName (ModelOmitted). Bound of a bounded c is c. DiffContext gives
// bounded ones; a record stored before there was a bound is bounded with it
// on the way out (towire.Record).
func Bound(c ContextChange) ContextChange {
	var omitted int
	c.ToolsAdded, omitted = listed(c.ToolsAdded)
	c.ToolsAddedOmitted += omitted
	c.ToolsRemoved, omitted = listed(c.ToolsRemoved)
	c.ToolsRemovedOmitted += omitted
	if len(c.ModelFrom) > maxModelName || len(c.ModelTo) > maxModelName {
		c.ModelFrom, c.ModelTo, c.ModelOmitted = "", "", true
	}
	return c
}

// Timeline is the per-turn time split, computed from Event.At (the runner's
// stamp, so it survives a server restart):
//   - Input: from turn_input to the first step_start (queue, pod start, login);
//   - Tools: the union of tool calls, nested calls folded into their parents;
//   - Model: each step from step_start to step_end, minus the tool time.
//
// Open steps and calls (no end yet) are left out.
type Timeline struct {
	Input, Model, Tools []Span
}

type Span struct{ From, To time.Time }

// ProjectTimeline reads the same records as ProjectTurn; records of other
// turns are skipped.
func ProjectTimeline(turn TurnID, events []Event) Timeline {
	var (
		tl        Timeline
		inputAt   time.Time
		firstStep time.Time
		stepStart = map[int64]time.Time{}
		toolStart = map[string]time.Time{}
		steps     []Span
		tools     []Span
	)
	for _, e := range events {
		if e.Turn != turn {
			continue
		}
		if e.Source != SourceAdapter {
			if e.Type == ServerTurnInput && e.Source == SourceServer && inputAt.IsZero() {
				inputAt = e.At
			}
			continue
		}
		var l adapterLine
		if json.Unmarshal(e.Payload, &l) != nil {
			continue
		}
		switch e.Type {
		case adapterStepStart:
			stepStart[l.Step] = e.At
			if firstStep.IsZero() || e.At.Before(firstStep) {
				firstStep = e.At
			}
		case adapterStepEnd:
			if s, ok := stepStart[l.Step]; ok && !e.At.Before(s) {
				steps = append(steps, Span{s, e.At})
			}
		case adapterToolStart:
			toolStart[l.CallID] = e.At
		case adapterToolEnd:
			if s, ok := toolStart[l.CallID]; ok && !e.At.Before(s) {
				tools = append(tools, Span{s, e.At})
			}
		}
	}
	if !inputAt.IsZero() && !firstStep.IsZero() && firstStep.After(inputAt) {
		tl.Input = []Span{{inputAt, firstStep}}
	}
	tl.Tools = merge(tools)
	for _, s := range merge(steps) {
		tl.Model = append(tl.Model, subtract(s, tl.Tools)...)
	}
	return tl
}

// merge returns the union of spans, sorted, without overlaps.
func merge(spans []Span) []Span {
	if len(spans) == 0 {
		return nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].From.Before(spans[j].From) })
	out := []Span{spans[0]}
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if !s.From.After(last.To) {
			if s.To.After(last.To) {
				last.To = s.To
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

// subtract returns the parts of s not covered by cut (sorted, merged).
func subtract(s Span, cut []Span) []Span {
	var out []Span
	from := s.From
	for _, c := range cut {
		if !c.To.After(from) || !c.From.Before(s.To) {
			continue
		}
		if c.From.After(from) {
			out = append(out, Span{from, c.From})
		}
		from = c.To
	}
	if s.To.After(from) {
		out = append(out, Span{from, s.To})
	}
	return out
}
