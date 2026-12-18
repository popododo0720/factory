// Package towire turns domain values into proto/api wire values. Pure, and
// a leaf: it imports only the standard library, internal/domain and
// proto/api (internal/archtest).
//
// It exists because the store writes records of its own (turn_input and
// turn_state, inside transactions no code of internal/api takes part in),
// and internal/api imports the store, so the conversion cannot live there.
// Outbound conversion (domain -> wire) is here, once; inbound conversion,
// with the request checks, stays in internal/api (Shared
// 2026-11-25-control-loop, question 1).
package towire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

// Principal: the zero Principal (nobody) becomes the zero wire Principal.
func Principal(p domain.Principal) wire.Principal {
	if dev, ok := p.Device(); ok {
		return wire.Principal{Type: wire.PrincipalUser, Device: string(dev)}
	}
	if ag, ok := p.Agent(); ok {
		return wire.Principal{Type: wire.PrincipalAgent, Agent: string(ag)}
	}
	if p.IsSystem() {
		return wire.Principal{Type: wire.PrincipalSystem}
	}
	return wire.Principal{}
}

// TurnState fails only for a state that is not one of the three (nil, or a
// pointer to one): a bug of the caller, never written.
func TurnState(s domain.TurnState) (wire.TurnState, error) {
	switch s := s.(type) {
	case domain.Queued:
		r := string(s.Reason)
		return wire.TurnState{Type: wire.TurnQueued, Reason: &r}, nil
	case domain.Running:
		at := s.StartedAt.UTC()
		return wire.TurnState{Type: wire.TurnRunning, StartedAt: &at}, nil
	case domain.Done:
		text, e, at := s.FinalText, s.Error, s.EndedAt.UTC()
		return wire.TurnState{Type: wire.TurnDone, Outcome: string(s.Outcome), FinalText: &text, Error: &e, EndedAt: &at}, nil
	}
	return wire.TurnState{}, fmt.Errorf("towire: %T is not a turn state", s)
}

// Turn: see TurnState for the error.
func Turn(t domain.Turn) (wire.Turn, error) {
	st, err := TurnState(t.State)
	if err != nil {
		return wire.Turn{}, err
	}
	return wire.Turn{
		ID: string(t.ID), Session: string(t.Session), Agent: string(t.Agent), From: Principal(t.From),
		ParentTurn: optTurn(t.ParentTurn), Async: t.Async, Input: t.Input, State: st, CreatedAt: t.CreatedAt.UTC(),
	}, nil
}

// TurnInput is the payload of the turn_input record of t.
func TurnInput(t domain.Turn) wire.TurnInputPayload {
	return wire.TurnInputPayload{From: Principal(t.From), ParentTurn: optTurn(t.ParentTurn), Async: t.Async, Session: string(t.Session), Input: t.Input}
}

func optTurn(id *domain.TurnID) *string {
	if id == nil {
		return nil
	}
	s := string(*id)
	return &s
}

func optAgent(id *domain.AgentID) *string {
	if id == nil {
		return nil
	}
	s := string(*id)
	return &s
}

func Lifetime(l domain.Lifetime) wire.Lifetime {
	switch l := l.(type) {
	case domain.Standing:
		return wire.Lifetime{Type: wire.LifetimeStanding, Pod: string(l.Pod)}
	case *domain.Standing:
		if l != nil {
			return wire.Lifetime{Type: wire.LifetimeStanding, Pod: string(l.Pod)}
		}
	case domain.OneTask:
		return wire.Lifetime{Type: wire.LifetimeOneTask, Task: l.Task}
	case *domain.OneTask:
		if l != nil {
			return wire.Lifetime{Type: wire.LifetimeOneTask, Task: l.Task}
		}
	}
	return wire.Lifetime{}
}

func Grants(g domain.Grants) wire.Grants {
	return wire.Grants{SecretRefs: append([]string{}, g.SecretRefs...), LoginGroup: g.LoginGroup}
}

func SpawnPolicy(p domain.SpawnPolicy) wire.SpawnPolicy {
	return wire.SpawnPolicy{Disposable: string(p.Disposable), Standing: string(p.Standing)}
}

func AgentConfig(a domain.Agent) wire.AgentConfig {
	return wire.AgentConfig{
		ID:           string(a.ID),
		Parent:       optAgent(a.Parent),
		Name:         a.Name,
		Harness:      string(a.Harness),
		Model:        a.Model,
		Instructions: a.Instructions,
		Lifetime:     Lifetime(a.Lifetime),
		Grants:       Grants(a.Grants),
		Spawn:        SpawnPolicy(a.Spawn),
	}
}

func optTimeUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func Watch(w domain.Watch) wire.Watch {
	return wire.Watch{
		ID:                string(w.ID),
		Agent:             string(w.Agent),
		CheckPrompt:       w.CheckPrompt,
		EvalCommand:       w.EvalCommand,
		EvalHarness:       string(w.EvalHarness),
		EvalModel:         w.EvalModel,
		IntervalS:         int64(w.Interval.Seconds()),
		MaxRepeatErrors:   w.MaxRepeatErrors,
		State:             string(w.State),
		ActiveTurn:        optTurn(w.ActiveTurn),
		EvalAgent:         optAgent(w.EvalAgent),
		EvalTurn:          optTurn(w.EvalTurn),
		LastErrorHash:     w.LastErrorHash,
		LastErrorSummary:  w.LastErrorSummary,
		ConsecutiveErrors: w.ConsecutiveErrors,
		TripCount:         w.TripCount,
		LastCheckAt:       optTimeUTC(w.LastCheckAt),
		NextCheckAt:       w.NextCheckAt.UTC(),
		TrippedAt:         optTimeUTC(w.TrippedAt),
		EscalationTurn:    optTurn(w.EscalationTurn),
		CreatedAt:         w.CreatedAt.UTC(),
		UpdatedAt:         w.UpdatedAt.UTC(),
	}
}

func LoginState(s domain.LoginState) (wire.LoginState, error) {
	switch st := s.(type) {
	case domain.LoginReady:
		t := st.ValidUntil.UTC()
		return wire.LoginState{Type: wire.LoginReady, ValidUntil: &t}, nil
	case *domain.LoginReady:
		if st != nil {
			t := st.ValidUntil.UTC()
			return wire.LoginState{Type: wire.LoginReady, ValidUntil: &t}, nil
		}
	case domain.LoginCooling:
		t := st.Until.UTC()
		return wire.LoginState{Type: wire.LoginCooling, Until: &t}, nil
	case *domain.LoginCooling:
		if st != nil {
			t := st.Until.UTC()
			return wire.LoginState{Type: wire.LoginCooling, Until: &t}, nil
		}
	case domain.LoginNeedsHuman:
		return wire.LoginState{Type: wire.LoginNeedsHuman, Why: st.Why}, nil
	case *domain.LoginNeedsHuman:
		if st != nil {
			return wire.LoginState{Type: wire.LoginNeedsHuman, Why: st.Why}, nil
		}
	}
	return wire.LoginState{}, fmt.Errorf("towire: %T is not a login state", s)
}

func Login(l domain.Login, createdAt time.Time) (wire.Login, error) {
	st, err := LoginState(l.State)
	if err != nil {
		return wire.Login{}, err
	}
	return wire.Login{
		ID:        string(l.ID),
		Harness:   string(l.Harness),
		Group:     l.Group,
		State:     st,
		CreatedAt: createdAt.UTC(),
	}, nil
}

// ContextChange is the payload of a derived context_change record.
func ContextChange(c domain.ContextChange) wire.ContextChangePayload {
	return wire.ContextChangePayload{SystemPromptChanged: c.SystemPromptChanged, ToolsAdded: c.ToolsAdded, ToolsRemoved: c.ToolsRemoved,
		ModelFrom: c.ModelFrom, ModelTo: c.ModelTo,
		ToolsAddedOmitted: c.ToolsAddedOmitted, ToolsRemovedOmitted: c.ToolsRemovedOmitted, ModelOmitted: c.ModelOmitted}
}

func Handoff(h domain.SessionHandoff) wire.SessionHandoff {
	items := make([]wire.HandoffTurn, 0, len(h.Items))
	for _, it := range h.Items {
		items = append(items, wire.HandoffTurn{
			TurnID:    string(it.TurnID),
			Input:     it.Input,
			Outcome:   it.Outcome,
			FinalText: it.FinalText,
			Error:     it.Error,
			Tools:     append([]string(nil), it.Tools...),
		})
	}
	return wire.SessionHandoff{
		Agent:     string(h.Agent),
		Session:   string(h.Session),
		Turns:     h.Turns,
		Completed: h.Completed,
		Failed:    h.Failed,
		Aborted:   h.Aborted,
		Items:     items,
		Summary:   h.Summary,
	}
}

// Record is a stored record as Stream, Follow and GET /records send it.
func Record(e domain.Event) wire.Record {
	p := e.Payload
	switch {
	case e.Source == domain.SourceDerived && e.Type == domain.DerivedContextChange:
		p = boundedContextChange(p)
	case e.Source != domain.SourceAdapter:
		p = unescapeHTML(p)
	}
	return wire.Record{ID: e.ID, Agent: string(e.Agent), Turn: string(e.Turn), Source: string(e.Source), PodRun: string(e.PodRun),
		Seq: e.Seq, At: e.At.UTC(), Type: e.Type, Payload: p}
}

// unescapeHTML is a stored payload of the server's own with the escapes
// for HTML an earlier factoryd wrote (json.Marshal: "<" as \u003c, six
// bytes) back to the characters: the same JSON text, at most its size. A
// final text of "<" stored as 44 MB in a turn_state goes out as 7 MB, within
// api.MaxRecordBytes (review #66 r2). Records are append-only, so this is
// done on the way out. An escaped backslash before "u003c" is left as it
// is. An adapter's payload is sent as the adapter wrote it.
func unescapeHTML(p json.RawMessage) json.RawMessage {
	if !bytes.Contains(p, []byte(`\u00`)) {
		return p
	}
	out := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		if p[i] != '\\' || i+1 == len(p) {
			out = append(out, p[i])
			continue
		}
		if i+5 < len(p) && p[i+1] == 'u' {
			switch strings.ToLower(string(p[i+2 : i+6])) {
			case "003c":
				out, i = append(out, '<'), i+5
				continue
			case "003e":
				out, i = append(out, '>'), i+5
				continue
			case "0026":
				out, i = append(out, '&'), i+5
				continue
			}
		}
		out, i = append(out, p[i], p[i+1]), i+1 // any other escape, kept
	}
	return out
}

// boundedContextChange is a stored context_change payload as it is sent:
// bounded (domain.Bound) and written by JSON. One stored before there was a
// bound (or with HTML escaping) may hold every tool name of two snapshots,
// over api.MaxRecordBytes; records are append-only, so it is bounded here,
// on the way out, and the two "context" records keep all of it. A bounded
// one comes out the same, context_from and context_to too (one stored
// without them is sent without them). A payload that does not decode is
// sent as stored.
func boundedContextChange(p json.RawMessage) json.RawMessage {
	var w wire.ContextChangePayload
	if json.Unmarshal(p, &w) != nil {
		return p
	}
	c := domain.Bound(domain.ContextChange{SystemPromptChanged: w.SystemPromptChanged, ToolsAdded: w.ToolsAdded, ToolsRemoved: w.ToolsRemoved,
		ModelFrom: w.ModelFrom, ModelTo: w.ModelTo, ToolsAddedOmitted: w.ToolsAddedOmitted, ToolsRemovedOmitted: w.ToolsRemovedOmitted, ModelOmitted: w.ModelOmitted})
	out := ContextChange(c)
	out.ContextFrom, out.ContextTo = w.ContextFrom, w.ContextTo
	b, err := JSON(out)
	if err != nil {
		return p
	}
	return b
}

// JSON is json.Marshal without the escaping for HTML: "<", ">" and "&" are
// written as they are, not as six bytes each (\u003c). The API's JSON never
// goes into HTML, and a record of them would otherwise take six times its
// size (Shared agent-update-cli rationale 4-6). Every JSON the server
// writes, stored or sent, is written with it.
func JSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
