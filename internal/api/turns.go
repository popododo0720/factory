package api

import (
	"context"
	"encoding/json"
	"errors"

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
func (s *Service) Send(ctx context.Context, by domain.Principal, to domain.AgentID, session domain.SessionRef, input, key string) (domain.Turn, bool, error) {
	if err := humanOnly(by); err != nil {
		return domain.Turn{}, false, err
	}
	turn, err := s.randomText(10)
	if err != nil {
		return domain.Turn{}, false, err
	}
	sess, err := s.randomText(10)
	if err != nil {
		return domain.Turn{}, false, err
	}
	n := store.NewTurn{ID: domain.TurnID("tu_" + turn), NewSession: domain.SessionID("se_" + sess), Agent: to, From: by, Session: session, Input: input, Key: key}
	t, created, err := s.st.CreateTurn(ctx, s.now(), n, func(target domain.Agent, t domain.Turn) (json.RawMessage, error) {
		switch {
		case target.DeletedAt != nil:
			return nil, &Error{Code: wire.ErrRefused, Reason: "agent_deleted", Message: "the agent is deleted"}
		// The tree of the target alone: the human's right needs none, and an
		// agent's Send, which does, is refused above (humanOnly).
		case !domain.CanAct(by, target, domain.ActSend, domain.NewTree(map[domain.AgentID]domain.Agent{target.ID: target})):
			if _, ok := target.Lifetime.(domain.OneTask); ok {
				return nil, &Error{Code: wire.ErrRefused, Reason: "one_task_target", Message: "a one-task agent takes no other turn"}
			}
			return nil, refuse(wire.ErrForbidden, "this caller may not send to the agent")
		}
		return json.Marshal(towire.TurnInput(t))
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return domain.Turn{}, false, refuse(wire.ErrNotFound, "no such agent, or no such session of it")
	case err != nil:
		return domain.Turn{}, false, err
	case !created && (t.Agent != to || t.Input != input):
		return domain.Turn{}, false, &Error{Code: wire.ErrRefused, Reason: "key_reused", Message: "the key was used for another message"}
	}
	return t, created, nil
}

// Turn returns one turn. Human only.
func (s *Service) Turn(ctx context.Context, by domain.Principal, id domain.TurnID) (domain.Turn, error) {
	if err := humanOnly(by); err != nil {
		return domain.Turn{}, err
	}
	t, err := s.st.Turn(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Turn{}, refuse(wire.ErrNotFound, "no such turn")
	}
	return t, err
}

// Abort asks a turn to end, and returns it as it is now. Human only. A Queued
// turn ends Aborted at once. A Running one stays Running until its runner
// has stopped it (the control loop tells it; at worst its pod run ends after
// a grace period). Asked again, or of a Done turn: nothing changes.
func (s *Service) Abort(ctx context.Context, by domain.Principal, id domain.TurnID) (domain.Turn, error) {
	if err := humanOnly(by); err != nil {
		return domain.Turn{}, err
	}
	payload, err := json.Marshal(wire.TurnAbortPayload{By: towire.Principal(by), Reason: "requested"})
	if err != nil {
		return domain.Turn{}, err
	}
	t, err := s.st.AbortTurn(ctx, id, s.now(), payload)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Turn{}, refuse(wire.ErrNotFound, "no such turn")
	}
	return t, err
}

// sendRequestFrom reads the body of POST /api/v1/agents/{id}/turns
// (wire.SendRequest): input a non-empty string, taken as it is; session
// absent (current) or {"type": current|new|this}, this with an id; key
// absent or an id (adapter.ValidID). Anything else is ErrInvalid, naming the
// field, never its value. Unknown fields are ignored.
func sendRequestFrom(body []byte) (ref domain.SessionRef, input, key string, err error) {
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
	raw, there := f["session"]
	if !there {
		return domain.CurrentSession{}, input, key, nil
	}
	sf, err := jsonin.Object(raw)
	if err != nil {
		return nil, "", "", invalid("session: want an object")
	}
	typ, err := str(sf["type"], "session.type")
	if err != nil {
		return nil, "", "", err
	}
	id, hasID := sf["id"]
	switch typ {
	case "current":
		ref = domain.CurrentSession{}
	case "new":
		ref = domain.NewSession{}
	case "this":
		v, err := str(id, "session.id")
		if err != nil || v == "" {
			return nil, "", "", invalid("session.id: want the id of a session")
		}
		return domain.ThisSession{ID: domain.SessionID(v)}, input, key, nil
	default:
		return nil, "", "", invalid("session.type: want current, new or this")
	}
	if hasID {
		return nil, "", "", invalid("session.id: only with type this")
	}
	return ref, input, key, nil
}
