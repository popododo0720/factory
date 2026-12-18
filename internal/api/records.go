package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

// GET /api/v1/records: reading records back, with an end (proto/api
// RecordPage). No index serves a read by agent or by type: each page looks
// at a bounded span of ids, so a page may be empty and still not the end.

const (
	defaultRecordLimit = 100
	maxRecordLimit     = 500
)

// AgentSet is the agent and, when below, every agent below it, for
// RecordQuery.Agents, with the newest record id when it was read (store
// AgentSet). Human only, for now. ErrNotFound for no such agent.
func (s *Service) AgentSet(ctx context.Context, by domain.Principal, root domain.AgentID, below bool) (*store.AgentSet, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return nil, err
	}
	if !isUser {
		tree, err := s.st.AgentAncestry(ctx, root, caller)
		if err != nil {
			return nil, err
		}
		if root != caller && !tree.IsDescendant(root, caller) {
			return nil, refuse(wire.ErrForbidden, "this caller may not read that agent's records")
		}
	}
	set, err := s.st.AgentSet(ctx, root, below)
	if errors.Is(err, store.ErrNotFound) {
		return nil, refuse(wire.ErrNotFound, "no such agent")
	}
	if err != nil {
		return nil, err
	}
	return &set, nil
}

func (h *handler) records(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		writeError(w, r, err)
		return
	}
	req, err := recordsRequestFrom(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	ctx, q := r.Context(), req.query
	// last: the newest id BEFORE the read, so End never says "all" of a
	// record committed after the read began. With an agent, the set's own:
	// the read looks no further. Reading down (before), the end is 1.
	var last int64
	switch {
	case req.agent != "":
		q.Agents, err = h.svc.AgentSet(ctx, by, req.agent, req.subtree)
		if q.Agents != nil {
			last = q.Agents.AsOf()
		}
	case !isUser:
		q.Agents, err = h.svc.AgentSet(ctx, by, caller, true)
		if q.Agents != nil {
			last = q.Agents.AsOf()
		}
	case !q.Back:
		last, err = h.svc.LastRecord(ctx, by)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	evs, next, err := h.svc.Records(ctx, by, q, req.limit)
	if err != nil {
		writeError(w, r, err)
		return
	}
	end := next >= last
	if q.Back {
		end = next <= 1
	}
	page := wire.RecordPage{Records: make([]wire.Record, 0, len(evs)), Next: next, End: end}
	for _, e := range evs {
		page.Records = append(page.Records, towire.Record(e))
	}
	writeJSON(w, http.StatusOK, page)
}

// recordsRequest is the query of GET /api/v1/records, read.
type recordsRequest struct {
	query   RecordQuery // After or Before, and Types; Agents comes from agent and subtree
	limit   int
	agent   domain.AgentID // "" = any
	subtree bool           // only with agent
}

// recordsRequestFrom reads the query of GET /api/v1/records. Each parameter
// comes once at most; a number is in decimal as the server writes it (no
// sign, no leading zero). Parameters it does not know are ignored.
func recordsRequestFrom(r *http.Request) (recordsRequest, error) {
	req := recordsRequest{limit: defaultRecordLimit}
	vs, err := query(r)
	if err != nil {
		return req, err
	}
	if req.query.Types, err = typesFrom(vs); err != nil {
		return req, err
	}
	after := false
	if req.query.After, after, err = numParam(vs, "after", 0, math.MaxInt64); err != nil {
		return req, err
	}
	if req.query.Before, req.query.Back, err = numParam(vs, "before", 0, math.MaxInt64); err != nil {
		return req, err
	}
	if after && req.query.Back {
		return req, invalid("before: not with after")
	}
	limit, set, err := numParam(vs, "limit", 1, maxRecordLimit)
	if err != nil {
		return req, err
	}
	if set {
		req.limit = int(limit)
	}
	agent, set, err := oneParam(vs, "agent")
	switch {
	case err != nil:
		return req, err
	case set && agent == "":
		return req, invalid("agent: an agent id")
	}
	req.agent = domain.AgentID(agent)
	subtree, set, err := oneParam(vs, "subtree")
	switch {
	case err != nil:
		return req, err
	case !set || subtree == "false":
	case subtree != "true":
		return req, invalid("subtree: true or false")
	case agent == "":
		return req, invalid("subtree: only with agent")
	default:
		req.subtree = true
	}
	return req, nil
}

// oneParam is a query parameter that comes once at most; set says it came.
func oneParam(vs url.Values, name string) (v string, set bool, err error) {
	all, ok := vs[name]
	switch {
	case !ok:
		return "", false, nil
	case len(all) != 1:
		return "", false, invalid(name + ": once")
	}
	return all[0], true, nil
}

// numParam is a number from lo to hi, in decimal as the server writes it
// (no sign, no leading zero), once at most.
func numParam(vs url.Values, name string, lo, hi int64) (int64, bool, error) {
	v, ok, err := oneParam(vs, name)
	if !ok || err != nil {
		return 0, false, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < lo || n > hi || strconv.FormatInt(n, 10) != v {
		return 0, false, invalid(fmt.Sprintf("%s: want a number from %d to %d", name, lo, hi))
	}
	return n, true, nil
}
