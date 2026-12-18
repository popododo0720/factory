package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/jsonin"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	"github.com/popododo0720/factory/proto/adapter"
	wire "github.com/popododo0720/factory/proto/api"
)

// Sending a turn and reading one (Shared 2026-11-26-send-stream, B1). The
// human only for now: an agent's Send needs its own Running turn, which
// comes with the control loop.

// Send makes a turn for agent to and returns at once; the turn waits Queued
// for the control loop. key "" is no key. created is false when key names an
// earlier turn of this caller: that turn is returned when it is to the same
// agent with the same input, else ErrRefused, reason key_reused (answering
// with the first turn would lose the second message without a word).
//
// Refusals are decided inside the store's transaction, with the agent it
// sees, so a repeat with a key gets the same answer whatever happened since:
//
//	no such agent, or `this` names no session of it   ErrNotFound
//	a deleted agent                                   ErrRefused, agent_deleted
//	a one-task agent                                  ErrRefused, one_task_target
func (s *Service) Send(ctx context.Context, by domain.Principal, to domain.AgentID, session domain.SessionRef, input, key string, async bool) (domain.Turn, bool, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Turn{}, false, err
	}
	if !isUser {
		tree, err := s.st.AgentAncestry(ctx, to, caller)
		if err != nil {
			return domain.Turn{}, false, err
		}
		if !tree.IsDescendant(to, caller) {
			return domain.Turn{}, false, refuse(wire.ErrForbidden, "this caller may not send to the agent")
		}
	}
	turn, err := s.randomText(10)
	if err != nil {
		return domain.Turn{}, false, err
	}
	sess, err := s.randomText(10)
	if err != nil {
		return domain.Turn{}, false, err
	}
	n := store.NewTurn{ID: domain.TurnID("tu_" + turn), NewSession: domain.SessionID("se_" + sess), Agent: to, From: by, Async: async, Session: session, Input: input, Key: key}
	t, created, err := s.st.CreateTurn(ctx, s.now(), n, func(target domain.Agent, t domain.Turn, tree domain.Tree) (json.RawMessage, error) {
		switch {
		case !isUser && !tree.IsDescendant(target.ID, caller):
			return nil, refuse(wire.ErrForbidden, "this caller may not send to the agent")
		case target.DeletedAt != nil:
			return nil, &Error{Code: wire.ErrRefused, Reason: "agent_deleted", Message: "the agent is deleted"}
		case !domain.CanAct(by, target, domain.ActSend, tree):
			if _, ok := target.Lifetime.(domain.OneTask); ok {
				return nil, &Error{Code: wire.ErrRefused, Reason: "one_task_target", Message: "a one-task agent takes no other turn"}
			}
			return nil, refuse(wire.ErrForbidden, "this caller may not send to the agent")
		}
		return towire.JSON(towire.TurnInput(t))
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return domain.Turn{}, false, refuse(wire.ErrNotFound, "no such agent, or no such session of it")
	case err != nil:
		return domain.Turn{}, false, err
	case !created && (t.Agent != to || t.Input != input || t.Async != async):
		return domain.Turn{}, false, &Error{Code: wire.ErrRefused, Reason: "key_reused", Message: "the key was used for another message"}
	}
	return t, created, nil
}

func (s *Service) Report(ctx context.Context, by domain.Principal, session domain.SessionRef, input, key string) (domain.Turn, bool, error) {
	caller, ok := by.Agent()
	if !ok || caller == "" {
		return domain.Turn{}, false, refuse(wire.ErrForbidden, "only an agent may report to its parent")
	}
	self, err := s.st.Agent(ctx, caller)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Turn{}, false, refuse(wire.ErrForbidden, "only an agent may report to its parent")
	}
	if err != nil {
		return domain.Turn{}, false, err
	}
	if self.Parent == nil {
		return domain.Turn{}, false, &Error{Code: wire.ErrRefused, Reason: "no_parent", Message: "this agent has no parent to report to"}
	}
	parentID := *self.Parent
	turn, err := s.randomText(10)
	if err != nil {
		return domain.Turn{}, false, err
	}
	sess, err := s.randomText(10)
	if err != nil {
		return domain.Turn{}, false, err
	}
	n := store.NewTurn{ID: domain.TurnID("tu_" + turn), NewSession: domain.SessionID("se_" + sess), Agent: parentID, From: by, Async: true, Session: session, Input: input, Key: key}
	t, created, err := s.st.CreateTurn(ctx, s.now(), n, func(target domain.Agent, t domain.Turn, tree domain.Tree) (json.RawMessage, error) {
		switch {
		case target.DeletedAt != nil:
			return nil, &Error{Code: wire.ErrRefused, Reason: "agent_deleted", Message: "the agent is deleted"}
		case !domain.CanAct(by, target, domain.ActReport, tree):
			if _, ok := target.Lifetime.(domain.OneTask); ok {
				return nil, &Error{Code: wire.ErrRefused, Reason: "one_task_target", Message: "a one-task agent takes no report"}
			}
			return nil, refuse(wire.ErrForbidden, "this caller may not report to that agent")
		}
		p := towire.TurnInput(t)
		p.Report = true
		return towire.JSON(p)
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return domain.Turn{}, false, refuse(wire.ErrNotFound, "no such parent agent, or no such session of it")
	case err != nil:
		return domain.Turn{}, false, err
	case !created && (t.Agent != parentID || t.Input != input || !t.Async):
		return domain.Turn{}, false, &Error{Code: wire.ErrRefused, Reason: "key_reused", Message: "the key was used for another message"}
	}
	return t, created, nil
}

func (s *Service) Turn(ctx context.Context, by domain.Principal, id domain.TurnID) (domain.Turn, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Turn{}, err
	}
	t, err := s.st.Turn(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		if !isUser {
			return domain.Turn{}, refuse(wire.ErrForbidden, "this caller may not read the turn")
		}
		return domain.Turn{}, refuse(wire.ErrNotFound, "no such turn")
	}
	if err != nil {
		return domain.Turn{}, err
	}
	if !isUser {
		a, err := s.st.Agent(ctx, t.Agent)
		if err != nil {
			return domain.Turn{}, err
		}
		tree, err := s.st.AgentAncestry(ctx, t.Agent, caller)
		if err != nil {
			return domain.Turn{}, err
		}
		if !domain.CanAct(by, a, domain.ActRead, tree) {
			return domain.Turn{}, refuse(wire.ErrForbidden, "this caller may not read the turn")
		}
	}
	return t, nil
}

func (s *Service) Abort(ctx context.Context, by domain.Principal, id domain.TurnID) (domain.Turn, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Turn{}, err
	}
	if !isUser {
		t, err := s.st.Turn(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return domain.Turn{}, refuse(wire.ErrForbidden, "this caller may not abort the turn")
		}
		if err != nil {
			return domain.Turn{}, err
		}
		tree, err := s.st.AgentAncestry(ctx, t.Agent, caller)
		if err != nil {
			return domain.Turn{}, err
		}
		if !tree.IsDescendant(t.Agent, caller) {
			return domain.Turn{}, refuse(wire.ErrForbidden, "this caller may not abort the turn")
		}
	}
	payload, err := towire.JSON(wire.TurnAbortPayload{By: towire.Principal(by), Reason: "requested"})
	if err != nil {
		return domain.Turn{}, err
	}
	t, err := s.st.AbortTurn(ctx, id, s.now(), payload)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Turn{}, refuse(wire.ErrNotFound, "no such turn")
	}
	return t, err
}

func sendRequestFrom(body []byte) (ref domain.SessionRef, input, key string, async bool, err error) {
	f, err := jsonin.Object(body)
	if err != nil {
		return nil, "", "", false, invalid("body: want one JSON object: " + err.Error())
	}
	if input, err = str(f["input"], "input"); err != nil {
		return nil, "", "", false, err
	}
	if input == "" {
		return nil, "", "", false, invalid("input: want a message, not empty")
	}
	if key, err = optStr(f, "key"); err != nil {
		return nil, "", "", false, err
	}
	if _, there := f["key"]; there && !adapter.ValidID(key) {
		return nil, "", "", false, invalid("key: want 1 to 128 of A-Z a-z 0-9 . _ -, starting with a letter or digit")
	}
	if rawAsync, there := f["async"]; there {
		s := strings.TrimSpace(string(rawAsync))
		switch s {
		case "true":
			async = true
		case "false":
			async = false
		default:
			return nil, "", "", false, invalid("async: want true or false")
		}
	}
	ref, err = sessionRefFrom(f)
	if err != nil {
		return nil, "", "", false, err
	}
	return ref, input, key, async, nil
}

func reportRequestFrom(body []byte) (ref domain.SessionRef, input, key string, err error) {
	f, err := jsonin.Object(body)
	if err != nil {
		return nil, "", "", invalid("body: want one JSON object: " + err.Error())
	}
	if input, err = str(f["input"], "input"); err != nil {
		return nil, "", "", err
	}
	if input == "" {
		return nil, "", "", invalid("input: want a message, not empty")
	}
	if key, err = optStr(f, "key"); err != nil {
		return nil, "", "", err
	}
	if _, there := f["key"]; there && !adapter.ValidID(key) {
		return nil, "", "", invalid("key: want 1 to 128 of A-Z a-z 0-9 . _ -, starting with a letter or digit")
	}
	ref, err = sessionRefFrom(f)
	if err != nil {
		return nil, "", "", err
	}
	return ref, input, key, nil
}

func sessionRefFrom(f map[string]json.RawMessage) (domain.SessionRef, error) {
	raw, there := f["session"]
	if !there {
		return domain.CurrentSession{}, nil
	}
	sf, err := jsonin.Object(raw)
	if err != nil {
		return nil, invalid("session: want an object")
	}
	typ, err := str(sf["type"], "session.type")
	if err != nil {
		return nil, err
	}
	id, hasID := sf["id"]
	switch typ {
	case "current":
		if hasID {
			return nil, invalid("session.id: only with type this")
		}
		return domain.CurrentSession{}, nil
	case "new":
		if hasID {
			return nil, invalid("session.id: only with type this")
		}
		return domain.NewSession{}, nil
	case "this":
		v, err := str(id, "session.id")
		if err != nil || v == "" {
			return nil, invalid("session.id: want the id of a session")
		}
		return domain.ThisSession{ID: domain.SessionID(v)}, nil
	default:
		return nil, invalid("session.type: want current, new or this")
	}
}
