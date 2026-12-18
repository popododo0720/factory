package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/jsonin"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

func (s *Service) newWatchMint() (store.WatchMint, error) {
	parts := make([]string, 7)
	for i := range parts {
		rnd, err := s.randomText(10)
		if err != nil {
			return store.WatchMint{}, err
		}
		parts[i] = rnd
	}
	return store.WatchMint{
		CheckTurn:    domain.TurnID("tu_" + parts[0]),
		CheckSession: domain.SessionID("se_" + parts[1]),
		EvalAgent:    domain.AgentID(wire.AgentIDPrefix + parts[2]),
		EvalTurn:     domain.TurnID("tu_" + parts[3]),
		EvalSession:  domain.SessionID("se_" + parts[4]),
		EscTurn:      domain.TurnID("tu_" + parts[5]),
		EscSession:   domain.SessionID("se_" + parts[6]),
	}, nil
}

func (s *Service) CreateWatch(ctx context.Context, by domain.Principal, req wire.CreateWatchRequest) (domain.Watch, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Watch{}, err
	}
	if !isUser && caller == "" {
		return domain.Watch{}, refuse(wire.ErrForbidden, "caller may not create a watch")
	}
	if req.Agent == "" {
		return domain.Watch{}, invalid("agent: want an agent id")
	}
	if req.CheckPrompt == "" || !utf8.ValidString(req.CheckPrompt) {
		return domain.Watch{}, invalid("check_prompt: want non-empty UTF-8 text")
	}
	if req.EvalCommand == "" || !utf8.ValidString(req.EvalCommand) {
		return domain.Watch{}, invalid("eval_command: want non-empty UTF-8 command")
	}
	interval := time.Duration(req.IntervalS) * time.Second
	if interval < domain.MinWatchInterval || interval > domain.MaxWatchInterval {
		return domain.Watch{}, invalid("interval_s: want 1 to 86400")
	}
	maxErr := req.MaxRepeatErrors
	if maxErr == 0 {
		maxErr = domain.DefaultMaxRepeatErrors
	}
	if maxErr < domain.MinMaxRepeatErrors || maxErr > domain.MaxMaxRepeatErrors {
		return domain.Watch{}, invalid("max_repeat_errors: want 1 to 10")
	}

	target, err := s.st.Agent(ctx, domain.AgentID(req.Agent))
	if errors.Is(err, store.ErrNotFound) {
		return domain.Watch{}, refuse(wire.ErrNotFound, "no such agent")
	}
	if err != nil {
		return domain.Watch{}, err
	}
	evalHarness := domain.HarnessName(req.EvalHarness)
	if evalHarness == "" {
		evalHarness = target.Harness
	}
	if len(s.rules.Harnesses) > 0 && !s.rules.Harnesses[evalHarness] {
		return domain.Watch{}, &Error{Code: wire.ErrRefused, Reason: string(domain.RefuseUnknownHarness), Message: "harness is not registered"}
	}
	evalModel := req.EvalModel
	if evalModel == "" {
		if evalHarness == target.Harness {
			evalModel = target.Model
		} else {
			return domain.Watch{}, invalid("eval_model: want a model when eval_harness differs from the worker")
		}
	}

	rnd, err := s.randomText(10)
	if err != nil {
		return domain.Watch{}, err
	}
	now := s.now()
	state := domain.WatchIdle
	if req.Paused {
		state = domain.WatchPaused
	}
	w := domain.Watch{
		ID:              domain.WatchID(wire.WatchIDPrefix + rnd),
		Agent:           target.ID,
		CheckPrompt:     req.CheckPrompt,
		EvalCommand:     req.EvalCommand,
		EvalHarness:     evalHarness,
		EvalModel:       evalModel,
		Interval:        interval,
		MaxRepeatErrors: maxErr,
		State:           state,
		NextCheckAt:     now,
	}

	created, err := s.st.CreateWatch(ctx, now, w, func(t domain.Agent, tree domain.Tree) (json.RawMessage, error) {
		switch {
		case !isUser && !tree.IsDescendant(t.ID, caller):
			return nil, refuse(wire.ErrForbidden, "caller may not create a watch for this agent")
		case t.DeletedAt != nil:
			return nil, &Error{Code: wire.ErrRefused, Reason: "agent_deleted", Message: "the agent is deleted"}
		case !domain.CanAct(by, t, domain.ActManage, tree):
			return nil, refuse(wire.ErrForbidden, "caller may not create a watch for this agent")
		case !isStandingAgent(t):
			return nil, &Error{Code: wire.ErrRefused, Reason: "one_task_target", Message: "a one-task agent cannot have a watch"}
		}
		wireW := towire.Watch(w)
		wireW.CreatedAt = now
		wireW.UpdatedAt = now
		return towire.JSON(wire.WatchCreatedPayload{By: towire.Principal(by), Watch: wireW})
	})
	if errors.Is(err, store.ErrNotFound) {
		return domain.Watch{}, refuse(wire.ErrNotFound, "no such agent")
	}
	return created, err
}

func isStandingAgent(a domain.Agent) bool {
	switch l := a.Lifetime.(type) {
	case domain.Standing:
		return true
	case *domain.Standing:
		return l != nil
	}
	return false
}

func (s *Service) GetWatch(ctx context.Context, by domain.Principal, id domain.WatchID) (domain.Watch, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Watch{}, err
	}
	w, err := s.st.Watch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Watch{}, refuse(wire.ErrNotFound, "no such watch")
	}
	if err != nil {
		return domain.Watch{}, err
	}
	if !isUser {
		a, err := s.st.Agent(ctx, w.Agent)
		if err != nil {
			return domain.Watch{}, err
		}
		tree, err := s.st.AgentAncestry(ctx, w.Agent, caller)
		if err != nil {
			return domain.Watch{}, err
		}
		if !domain.CanAct(by, a, domain.ActRead, tree) {
			return domain.Watch{}, refuse(wire.ErrForbidden, "caller may not read this watch")
		}
	}
	return w, nil
}

func (s *Service) ListWatches(ctx context.Context, by domain.Principal) ([]domain.Watch, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return nil, err
	}
	var subtree domain.AgentID
	if !isUser {
		subtree = caller
	}
	return s.st.Watches(ctx, subtree)
}

func (s *Service) ResetWatch(ctx context.Context, by domain.Principal, id domain.WatchID) (domain.Watch, error) {
	return s.mutateWatchState(ctx, by, id, false)
}

func (s *Service) PauseWatch(ctx context.Context, by domain.Principal, id domain.WatchID) (domain.Watch, error) {
	return s.mutateWatchState(ctx, by, id, true)
}

func (s *Service) mutateWatchState(ctx context.Context, by domain.Principal, id domain.WatchID, pause bool) (domain.Watch, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Watch{}, err
	}
	now := s.now()
	w, err := s.st.UpdateWatch(ctx, now, id, func(w domain.Watch, target domain.Agent, tree domain.Tree) (domain.Watch, string, json.RawMessage, error) {
		if !isUser && !tree.IsDescendant(target.ID, caller) {
			return w, "", nil, refuse(wire.ErrForbidden, "caller may not manage this watch")
		}
		if target.DeletedAt != nil {
			return w, "", nil, &Error{Code: wire.ErrRefused, Reason: "agent_deleted", Message: "the agent is deleted"}
		}
		if !domain.CanAct(by, target, domain.ActManage, tree) {
			return w, "", nil, refuse(wire.ErrForbidden, "caller may not manage this watch")
		}
		var (
			next domain.Watch
			err  error
			ev   string
		)
		if pause {
			next, err = domain.PauseWatch(w, now)
			if err == nil && next.State != w.State {
				ev = domain.ServerWatchPaused
			}
		} else {
			next, err = domain.ResetWatch(w, now)
			if err == nil {
				ev = domain.ServerWatchReset
			}
		}
		if errors.Is(err, domain.ErrWatchBusy) {
			return w, "", nil, &Error{Code: wire.ErrRefused, Reason: "watch_busy", Message: "cannot change watch while checking or evaluating"}
		}
		if err != nil || ev == "" {
			return next, "", nil, err
		}
		p, err := towire.JSON(wire.WatchStatePayload{
			By:    towire.Principal(by),
			Watch: string(next.ID),
			State: string(next.State),
		})
		return next, ev, p, err
	})
	if errors.Is(err, store.ErrNotFound) {
		return domain.Watch{}, refuse(wire.ErrNotFound, "no such watch")
	}
	return w, err
}

func (s *Service) TickWatches(ctx context.Context) error {
	ids, err := s.st.ActiveWatchIDs(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		mint, err := s.newWatchMint()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, _, err := s.st.AdvanceWatch(ctx, s.now(), id, mint, s.rules.Harnesses, nil); err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (h *handler) watches(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	list, err := h.svc.ListWatches(r.Context(), by)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := wire.WatchList{Watches: make([]wire.Watch, 0, len(list))}
	for _, item := range list {
		out.Watches = append(out.Watches, towire.Watch(item))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) createWatch(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return
	}
	req, err := createWatchRequestFrom(body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	created, err := h.svc.CreateWatch(r.Context(), by, req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, towire.Watch(created))
}

func (h *handler) getWatch(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	item, err := h.svc.GetWatch(r.Context(), by, domain.WatchID(r.PathValue("id")))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, towire.Watch(item))
}

func (h *handler) resetWatch(w http.ResponseWriter, r *http.Request) {
	h.watchAction(w, r, false)
}

func (h *handler) pauseWatch(w http.ResponseWriter, r *http.Request) {
	h.watchAction(w, r, true)
}

func (h *handler) watchAction(w http.ResponseWriter, r *http.Request, pause bool) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := domain.WatchID(r.PathValue("id"))
	var (
		item domain.Watch
		err  error
	)
	if pause {
		item, err = h.svc.PauseWatch(r.Context(), by, id)
	} else {
		item, err = h.svc.ResetWatch(r.Context(), by, id)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, towire.Watch(item))
}

var allowedWatchKeys = map[string]bool{
	"agent":             true,
	"check_prompt":      true,
	"eval_command":      true,
	"eval_harness":      true,
	"eval_model":        true,
	"interval_s":        true,
	"max_repeat_errors": true,
	"paused":            true,
}

func createWatchRequestFrom(body []byte) (wire.CreateWatchRequest, error) {
	var req wire.CreateWatchRequest
	f, err := jsonin.Object(body)
	if err != nil {
		return req, invalid("body: want one JSON object: " + err.Error())
	}
	for k := range f {
		if !allowedWatchKeys[k] {
			return req, invalid("body: unknown field")
		}
	}
	if req.Agent, err = str(f["agent"], "agent"); err != nil {
		return req, err
	}
	if req.CheckPrompt, err = str(f["check_prompt"], "check_prompt"); err != nil {
		return req, err
	}
	if req.EvalCommand, err = str(f["eval_command"], "eval_command"); err != nil {
		return req, err
	}
	if req.EvalHarness, err = optName(f, "eval_harness"); err != nil {
		return req, err
	}
	if req.EvalModel, err = optName(f, "eval_model"); err != nil {
		return req, err
	}
	interval, err := strictInt64(f["interval_s"], "interval_s")
	if err != nil {
		return req, err
	}
	req.IntervalS = interval
	if raw, ok := f["max_repeat_errors"]; ok {
		maxErr, err := strictInt64(raw, "max_repeat_errors")
		if err != nil {
			return req, err
		}
		if maxErr < domain.MinMaxRepeatErrors || maxErr > domain.MaxMaxRepeatErrors {
			return req, invalid("max_repeat_errors: want 1 to 10")
		}
		req.MaxRepeatErrors = int(maxErr)
	}
	if raw, ok := f["paused"]; ok {
		switch strings.TrimSpace(string(raw)) {
		case "true":
			req.Paused = true
		case "false":
			req.Paused = false
		default:
			return req, invalid("paused: want true or false")
		}
	}
	return req, nil
}

func strictInt64(raw json.RawMessage, name string) (int64, error) {
	if len(raw) == 0 {
		return 0, invalid(name + ": want an integer")
	}
	s := strings.TrimSpace(string(raw))
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, invalid(name + ": want an integer")
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, invalid(name + ": integer out of range")
	}
	return v, nil
}
