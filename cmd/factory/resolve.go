package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/popododo0720/factory/proto/api"
)

// resolveAgent turns what the user typed into an agent. What starts with
// api.AgentIDPrefix and has more after it (isID) is an id and only an id:
// GET /agents/{ref}, whose answer must be that id, live or deleted (a write
// then refuses a deleted one). A 404, stale or not, never falls through to
// an agent that has the id as its name (review #63 split r1, r2): the error
// says the text was read as an id. An agent whose name looks like an id is
// named by its id.
//
// Anything else is a name: GET /agents?name=, the one live agent with it,
// never the whole list. No match, or a name several agents have, is an
// error; several lists the ids to use instead.
func resolveAgent(ctx context.Context, cl *client, ref string) (api.Agent, error) {
	if isID(ref) {
		var a api.Agent
		err := cl.call(ctx, "GET", "/api/v1/agents/"+url.PathEscape(ref), nil, http.StatusOK, &a,
			func() bool { return validAgent(a) && a.ID == ref })
		if ae := (*apiError)(nil); errors.As(err, &ae) && ae.Body.Code == api.ErrNotFound {
			err = fmt.Errorf("%w\nfactory: %q was read as an id (it starts with %s); an agent with a name like that is named by its id (agent ls)", err, ref, api.AgentIDPrefix)
		}
		return a, err
	}
	named, err := listAgents(ctx, cl, ref)
	switch {
	case err != nil:
		return api.Agent{}, err
	case len(named) == 0:
		return api.Agent{}, refusal(api.ErrNotFound, fmt.Sprintf("no live agent is named %q", ref))
	case len(named) == 1:
		return named[0], nil
	}
	return api.Agent{}, fmt.Errorf("%d agents are named %q: %s; use an id", len(named), ref, ids(named))
}

func ids(as []api.Agent) string {
	s := make([]string, len(as))
	for i, a := range as {
		s[i] = a.ID
	}
	return strings.Join(s, ", ")
}

// listAgents reads every live agent ("" = any name), page by page.
func listAgents(ctx context.Context, cl *client, name string) ([]api.Agent, error) {
	var all []api.Agent
	err := agentPages(ctx, cl, name, func(a api.Agent) error {
		all = append(all, a)
		return nil
	})
	return all, err
}

// agentPages reads GET /agents (name: only that name; "" = any) until end,
// and gives each agent to each as its page comes. A page is the API's
// answer only when it matches what was asked: the after and the name sent,
// empty pages too (review #71 r1, r2: a later page passed off as the first,
// or a page of another filter, would hide a second agent of a name), whole, live agents of that name, next the last one's id (the after
// sent when empty), more to come only after a page with agents, the agents
// in the list's order ((created_at, id) only grows, across pages too), and
// no id twice in the whole read (an id again with a later created_at).
func agentPages(ctx context.Context, cl *client, name string, each func(api.Agent) error) error {
	var last *api.Agent
	seen := map[string]bool{}
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	for {
		path := "/api/v1/agents"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		var l api.AgentList
		after := q.Get("after")
		err := cl.call(ctx, "GET", path, nil, http.StatusOK, &l, func() bool {
			next := after
			if len(l.Agents) > 0 {
				next = l.Agents[len(l.Agents)-1].ID
			}
			return validAgentList(l) && l.After == after && l.Name == name && l.Next == next && (l.End || len(l.Agents) > 0) &&
				inOrder(last, l.Agents, name) && unseen(seen, l.Agents)
		})
		if err != nil {
			return err
		}
		for _, a := range l.Agents {
			if err := each(a); err != nil {
				return err
			}
		}
		if l.End {
			return nil
		}
		last = &l.Agents[len(l.Agents)-1]
		q.Set("after", l.Next)
	}
}

// unseen: no agent of as is in seen, nor twice in as; it adds them.
func unseen(seen map[string]bool, as []api.Agent) bool {
	for _, a := range as {
		if seen[a.ID] {
			return false
		}
		seen[a.ID] = true
	}
	return true
}

// inOrder: each agent after the one before it (last: the previous page's,
// nil for none) by (created_at, id), and of that name when name is not "".
func inOrder(last *api.Agent, as []api.Agent, name string) bool {
	for i := range as {
		a := &as[i]
		if (name != "" && a.Name != name) || (last != nil && !(last.CreatedAt.Before(a.CreatedAt) ||
			(last.CreatedAt.Equal(a.CreatedAt) && last.ID < a.ID))) {
			return false
		}
		last = a
	}
	return true
}

// validAgent: whole, and its ids are ids (api.AgentIDPrefix): an id that
// is not would be read as a name when the user types it back (review #63
// split r3).
func validAgent(a api.Agent) bool {
	return isID(a.ID) && a.Name != "" && a.Harness != "" && a.Model != "" && a.Lifetime.Type != "" && !a.CreatedAt.IsZero() &&
		(a.Parent == nil || isID(*a.Parent)) && (a.DeletedAt == nil || !a.DeletedAt.IsZero())
}

// isID: what resolveAgent takes for an id and only an id.
func isID(s string) bool {
	return strings.HasPrefix(s, api.AgentIDPrefix) && len(s) > len(api.AgentIDPrefix)
}

// validAgentList: every agent whole and live (the list has no deleted ones).
func validAgentList(l api.AgentList) bool {
	if l.Agents == nil {
		return false
	}
	for _, a := range l.Agents {
		if !validAgent(a) || a.DeletedAt != nil {
			return false
		}
	}
	return true
}

// refusal is the not_found a lookup that asked nothing ends with.
func refusal(code api.ErrorCode, msg string) error {
	return &apiError{Status: http.StatusNotFound, Body: api.Error{Code: code, Message: msg}}
}
