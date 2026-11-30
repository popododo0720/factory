package main

import (
	"context"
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
func resolveAgent(ctx context.Context, cl *client, ref string) (api.Agent, error) {
	l, err := listAgents(ctx, cl)
	if err != nil {
		return api.Agent{}, err
	}
	var named []api.Agent
	for _, a := range l.Agents {
		if a.ID == ref {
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
		var a api.Agent
		err := cl.call(ctx, "GET", "/api/v1/agents/"+url.PathEscape(ref), nil, http.StatusOK, &a, func() bool { return validAgent(a) })
		return a, err
	}
	ids := make([]string, len(named))
	for i, a := range named {
		ids[i] = a.ID
	}
	return api.Agent{}, fmt.Errorf("%d agents are named %q: %s; use an id", len(named), ref, strings.Join(ids, ", "))
}

func listAgents(ctx context.Context, cl *client) (api.AgentList, error) {
	var l api.AgentList
	err := cl.call(ctx, "GET", "/api/v1/agents", nil, http.StatusOK, &l, func() bool { return validAgentList(l) })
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
