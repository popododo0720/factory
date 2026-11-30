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

// resolveAgent turns what the user typed into an agent: an id of a live
// agent, else the one live agent with that name, else GET /agents/{ref} (a
// deleted agent's id). No match, or a name several agents have, is an error
// that lists the ids to use instead.
//
// The id is asked first, on its own (GET /agents/{ref}), so an id works
// whatever the size of the list; only a name reads the list. An answer for
// another id than ref is not the API's.
func resolveAgent(ctx context.Context, cl *client, ref string) (api.Agent, error) {
	var byID api.Agent
	err := refusal(api.ErrNotFound, "no such agent")
	if ref != "." && ref != ".." { // no id; a path would lose them (a proxy cleans it)
		err = cl.call(ctx, "GET", "/api/v1/agents/"+url.PathEscape(ref), nil, http.StatusOK, &byID,
			func() bool { return validAgent(byID) && byID.ID == ref })
	}
	var ae *apiError
	switch {
	case err == nil && byID.DeletedAt == nil:
		return byID, nil
	case err != nil && !(errors.As(err, &ae) && ae.Body.Code == api.ErrNotFound):
		return api.Agent{}, err
	}
	l, lerr := listAgents(ctx, cl)
	if lerr != nil {
		return api.Agent{}, lerr
	}
	var named []api.Agent
	for _, a := range l.Agents {
		if a.ID == ref { // the list is newer than a 404 before it: an id still comes first
			return a, nil
		}
		if a.Name == ref {
			named = append(named, a)
		}
	}
	switch len(named) {
	case 1:
		return named[0], nil
	case 0:
		return byID, err // a deleted agent, or not_found
	}
	ids := make([]string, len(named))
	for i, a := range named {
		ids[i] = a.ID
	}
	return api.Agent{}, fmt.Errorf("%d agents are named %q: %s; use an id", len(named), ref, strings.Join(ids, ", "))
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

func validAgent(a api.Agent) bool {
	return a.ID != "" && a.Name != "" && a.Harness != "" && a.Model != "" && a.Lifetime.Type != "" && !a.CreatedAt.IsZero() &&
		(a.Parent == nil || *a.Parent != "") && (a.DeletedAt == nil || !a.DeletedAt.IsZero())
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
