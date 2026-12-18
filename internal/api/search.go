package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

const (
	maxSearchQueryBytes = 512
	defaultSearchLimit  = 50
	maxSearchLimit      = 200
)

func (s *Service) SearchRecords(ctx context.Context, _ domain.Principal, q store.SearchQuery) ([]store.SearchHit, error) {
	if strings.TrimSpace(q.Query) == "" {
		return nil, invalid("q: required non-empty query")
	}
	if len(q.Query) > maxSearchQueryBytes {
		return nil, invalid("q: too long")
	}
	hits, err := s.st.SearchEvents(ctx, q)
	if errors.Is(err, store.ErrInvalidSearchQuery) {
		return nil, invalid("q: required non-empty query")
	}
	return hits, err
}

func (s *Service) AgentHandoff(ctx context.Context, by domain.Principal, id domain.AgentID, session domain.SessionID, maxBytes int) (domain.SessionHandoff, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.SessionHandoff{}, err
	}
	if !isUser {
		tree, err := s.st.AgentAncestry(ctx, id, caller)
		if errors.Is(err, store.ErrNotFound) {
			return domain.SessionHandoff{}, refuse(wire.ErrNotFound, "no such agent")
		}
		if err != nil {
			return domain.SessionHandoff{}, err
		}
		if id != caller && !tree.IsDescendant(id, caller) {
			return domain.SessionHandoff{}, refuse(wire.ErrForbidden, "this caller may not read that agent's handoff")
		}
	}
	sessID, evs, err := s.st.SessionEvents(ctx, id, session)
	if errors.Is(err, store.ErrNotFound) {
		return domain.SessionHandoff{}, refuse(wire.ErrNotFound, "agent or session not found")
	}
	if err != nil {
		return domain.SessionHandoff{}, err
	}
	return domain.SummarizeSession(id, sessID, evs, maxBytes), nil
}

func (h *handler) searchRecords(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		writeError(w, r, err)
		return
	}
	vs, err := query(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	qStr, hasQ, err := oneParam(vs, "q")
	switch {
	case err != nil:
		writeError(w, r, err)
		return
	case !hasQ || strings.TrimSpace(qStr) == "":
		writeError(w, r, invalid("q: required non-empty query"))
		return
	}
	types, err := typesFrom(vs)
	if err != nil {
		writeError(w, r, err)
		return
	}
	limitVal, hasLimit, err := numParam(vs, "limit", 1, maxSearchLimit)
	if err != nil {
		writeError(w, r, err)
		return
	}
	limit := defaultSearchLimit
	if hasLimit {
		limit = int(limitVal)
	}
	agRaw, hasAgent, err := oneParam(vs, "agent")
	switch {
	case err != nil:
		writeError(w, r, err)
		return
	case hasAgent && agRaw == "":
		writeError(w, r, invalid("agent: an agent id"))
		return
	}
	subtreeRaw, hasSubtree, err := oneParam(vs, "subtree")
	subtree := false
	switch {
	case err != nil:
		writeError(w, r, err)
		return
	case !hasSubtree || subtreeRaw == "false":
	case subtreeRaw != "true":
		writeError(w, r, invalid("subtree: true or false"))
		return
	case agRaw == "":
		writeError(w, r, invalid("subtree: only with agent"))
		return
	default:
		subtree = true
	}

	ctx := r.Context()
	var agents *store.AgentSet
	switch {
	case agRaw != "":
		agents, err = h.svc.AgentSet(ctx, by, domain.AgentID(agRaw), subtree)
	case !isUser:
		agents, err = h.svc.AgentSet(ctx, by, caller, true)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}

	hits, err := h.svc.SearchRecords(ctx, by, store.SearchQuery{
		Query:  qStr,
		Agents: agents,
		Types:  types,
		Limit:  limit,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := wire.RecordSearchPage{Hits: make([]wire.RecordSearchHit, 0, len(hits))}
	for _, hit := range hits {
		out.Hits = append(out.Hits, wire.RecordSearchHit{
			Record:  towire.Record(hit.Event),
			Snippet: hit.Snippet,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) agentHandoff(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := domain.AgentID(r.PathValue("id"))
	if id == "" {
		writeError(w, r, invalid("id: missing agent id"))
		return
	}
	vs, err := query(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	sessRaw, hasSess, err := oneParam(vs, "session")
	switch {
	case err != nil:
		writeError(w, r, err)
		return
	case hasSess && sessRaw == "":
		writeError(w, r, invalid("session: an id"))
		return
	}
	maxBytesVal, hasMax, err := numParam(vs, "max_bytes", domain.MinHandoffMaxBytes, domain.MaxHandoffMaxBytes)
	if err != nil {
		writeError(w, r, err)
		return
	}
	maxBytes := 0
	if hasMax {
		maxBytes = int(maxBytesVal)
	}
	res, err := h.svc.AgentHandoff(r.Context(), by, id, domain.SessionID(sessRaw), maxBytes)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, towire.Handoff(res))
}
