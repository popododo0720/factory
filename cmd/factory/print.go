package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
	"github.com/popododo0720/factory/proto/api"
)

// printer writes one line per record of ONE turn, as the records come
// (cli.md 2절, "턴 기록 줄"): ask to stderr, live, and log to stdout. A line
// is a record, in record order, with the time since the turn's first
// record; an end line adds how long its start-to-end took. A type it does
// not know, or a payload it cannot read, prints as the type alone. It keeps
// only what a later line needs: the first record's time, the start of each
// open step and tool call, and the sums.
type printer struct {
	w     io.Writer
	agent string // "name (ag_…)" for the head line; "" = the record's agent id
	err   error  // the first write that failed; nothing is written after it

	first, firstStep, doneAt time.Time
	steps                    map[int64]time.Time
	tools                    map[string]time.Time
	nSteps, nTools           int
	in, out                  int64
	cost                     float64
	costs                    bool // an adapter gave a cost
}

// record prints r. It returns the first write error, then and after.
func (p *printer) record(r api.Record) error {
	if p.first.IsZero() {
		p.first = r.At
		agent := p.agent
		if agent == "" {
			agent = r.Agent
		}
		session := ""
		if r.Type == api.RecordTurnInput {
			var in api.TurnInputPayload
			if json.Unmarshal(r.Payload, &in) == nil {
				session = "  " + cell(in.Session)
			}
		}
		p.printf("%s  %s%s\n", r.Turn, agent, session)
	}
	p.printf("+%.3f  %s\n", r.At.Sub(p.first).Seconds(), p.line(r))
	return p.err
}

func (p *printer) printf(format string, a ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, a...)
	}
}

// word is a line's first word, padded so the rest (its parts that are not
// empty) lines up.
func word(w string, rest ...string) string {
	rest = slices.DeleteFunc(rest, func(s string) bool { return s == "" })
	if len(rest) == 0 {
		return w
	}
	return fmt.Sprintf("%-8s  %s", w, strings.Join(rest, "  "))
}

func secs(d time.Duration) string { return fmt.Sprintf("%.3fs", d.Seconds()) }

func principal(p api.Principal) string {
	switch p.Type {
	case api.PrincipalUser:
		return "user " + cell(p.Device)
	case api.PrincipalAgent:
		return "agent " + cell(p.Agent)
	}
	return cell(p.Type)
}

// line is r's line, after the time.
func (p *printer) line(r api.Record) string {
	switch r.Type {
	case api.RecordTurnInput:
		var in api.TurnInputPayload
		if json.Unmarshal(r.Payload, &in) == nil {
			return word("input", principal(in.From))
		}
	case api.RecordTurnState:
		if st, ok := turnState(r); ok {
			switch st.Type {
			case api.TurnQueued:
				return word("queued", cell(*st.Reason))
			case api.TurnRunning:
				return "running"
			case api.TurnDone:
				p.doneAt = r.At
				if *st.Error != "" {
					return word("done", st.Outcome, cell(*st.Error))
				}
				return word("done", st.Outcome)
			}
		}
	case api.RecordTurnAbort:
		var a api.TurnAbortPayload
		if json.Unmarshal(r.Payload, &a) == nil {
			return word("abort", principal(a.By))
		}
	case api.RecordContextChange:
		var c api.ContextChangePayload
		if json.Unmarshal(r.Payload, &c) == nil {
			var what []string
			switch {
			case c.ModelOmitted:
				what = append(what, "model changed")
			case c.ModelFrom != "" || c.ModelTo != "":
				what = append(what, "model "+cell(c.ModelFrom)+" → "+cell(c.ModelTo))
			}
			if c.SystemPromptChanged {
				what = append(what, "system prompt changed")
			}
			if added, removed := len(c.ToolsAdded)+c.ToolsAddedOmitted, len(c.ToolsRemoved)+c.ToolsRemovedOmitted; added+removed > 0 {
				what = append(what, fmt.Sprintf("tools +%d −%d", added, removed))
			}
			return word("context_change", what...)
		}
	}
	if r.Source == "adapter" {
		var ev adapter.Event
		if json.Unmarshal(r.Payload, &ev) == nil { // the line without type and turn_id (the record has them)
			if l, ok := p.adapterLine(r, ev); ok {
				return l
			}
		}
	}
	return cell(r.Type)
}

func (p *printer) adapterLine(r api.Record, ev adapter.Event) (string, bool) {
	switch r.Type {
	case adapter.EvContext:
		var tools []json.RawMessage
		n := "?"
		if json.Unmarshal(ev.Tools, &tools) == nil {
			n = fmt.Sprint(len(tools))
		}
		return word("context", cell(ev.Model), "tools "+n), true
	case adapter.EvStepStart:
		if p.steps == nil {
			p.steps = map[int64]time.Time{}
		}
		p.steps[ev.Step] = r.At
		p.nSteps++
		if p.firstStep.IsZero() {
			p.firstStep = r.At
		}
		return fmt.Sprintf("step %d", ev.Step), true
	case adapter.EvStepEnd:
		rest := []string{}
		if at, ok := p.steps[ev.Step]; ok {
			rest = append(rest, secs(r.At.Sub(at)))
			delete(p.steps, ev.Step)
		}
		if u := ev.Usage; u != nil {
			rest = append(rest, fmt.Sprintf("in %d", u.Input), fmt.Sprintf("out %d", u.Output))
			p.in, p.out = p.in+u.Input, p.out+u.Output
			if u.CostUSD > 0 {
				rest = append(rest, fmt.Sprintf("$%.4f", u.CostUSD))
				p.cost, p.costs = p.cost+u.CostUSD, true
			}
		}
		return strings.Join(append([]string{fmt.Sprintf("step %d end", ev.Step)}, rest...), "  "), true
	case adapter.EvToolStart:
		if p.tools == nil {
			p.tools = map[string]time.Time{}
		}
		p.tools[ev.CallID] = r.At
		p.nTools++
		return "  tool " + cell(ev.CallID) + "  " + cell(ev.Name), true
	case adapter.EvToolEnd:
		rest := []string{"tool " + cell(ev.CallID), "end"}
		if at, ok := p.tools[ev.CallID]; ok {
			rest = append(rest, secs(r.At.Sub(at)))
			delete(p.tools, ev.CallID)
		}
		if ev.IsError {
			rest = append(rest, "error")
		}
		return "  " + strings.Join(rest, "  "), true
	case adapter.EvNote:
		return word("note", cell(ev.Kind), cell(ev.Detail)), true
	case adapter.EvTurnEnd:
		return word("turn_end", cell(ev.Outcome)), true
	}
	return "", false
}

// summary writes log's totals line: steps, tool calls, tokens in and out,
// the cost when an adapter gave one, the wait before the first step and
// the time in all.
func (p *printer) summary() error {
	parts := []string{fmt.Sprintf("steps %d", p.nSteps), fmt.Sprintf("tool calls %d", p.nTools), fmt.Sprintf("in %d", p.in), fmt.Sprintf("out %d", p.out)}
	if p.costs {
		parts = append(parts, fmt.Sprintf("$%.4f", p.cost))
	}
	if !p.firstStep.IsZero() {
		parts = append(parts, "waited "+secs(p.firstStep.Sub(p.first)))
	}
	if !p.doneAt.IsZero() {
		parts = append(parts, "total "+secs(p.doneAt.Sub(p.first)))
	}
	p.printf("%s\n", strings.Join(parts, "  "))
	return p.err
}
