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
// api.AgentIDPrefix is an id and only an id: GET /agents/{ref}, whose answer
// must be that id, live or deleted (a write then refuses a deleted one).
// It never reads the list, so a 404, stale or not, never falls through to an
// agent that has the id as its name (review #63 split r1, r2). An agent
// whose name starts with the prefix is named by its id.
//
// Anything else is a name: the one live agent with it. No match, or a name
// several agents have, is an error; several lists the ids to use instead.
func resolveAgent(ctx context.Context, cl *client, ref string) (api.Agent, error) {
	if isID(ref) {
		var a api.Agent
		err := cl.call(ctx, "GET", "/api/v1/agents/"+url.PathEscape(ref), nil, http.StatusOK, &a,
			func() bool { return validAgent(a) && a.ID == ref })
		return a, err
	}
	l, err := listAgents(ctx, cl)
	if err != nil {
		return api.Agent{}, err
	}
	var named []api.Agent
	for _, a := range l.Agents {
		if a.Name == ref {
			named = append(named, a)
		}
	}
	switch len(named) {
	case 0:
		return api.Agent{}, refusal(api.ErrNotFound, fmt.Sprintf("no live agent is named %q", ref))
	case 1:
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

// maxAgentList bounds GET /agents, which has no paging yet (E3b adds it):
// the list JSON of all live agents is at most 256 MiB. In agents that is
// under 700 with the longest instructions JSON escapes the most (65,000
// bytes, each up to 6 in JSON), more with shorter ones. A var for a test.
var maxAgentList = 256 << 20

// listAgents reads every live agent. Over maxAgentList it ends with 4 and
// says what still works: an id, which never needs the list.
func listAgents(ctx context.Context, cl *client) (api.AgentList, error) {
	var l api.AgentList
	err := cl.callUpTo(ctx, maxAgentList, "GET", "/api/v1/agents", nil, http.StatusOK, &l, func() bool { return validAgentList(l) })
	if errors.Is(err, errTooBig) {
		return l, fmt.Errorf("%w\nfactory: the agent list is over what this CLI reads (%d MiB); running it again will not help.\n"+
			"factory: name agents by id: agent create prints it, and every agent's is in its agent_created record (GET /api/v1/records?types=agent_created)", err, maxAgentList>>20)
	}
	return l, err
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
