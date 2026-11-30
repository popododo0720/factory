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

// maxAgentList is the most of GET /api/v1/agents that resolveAgent reads.
// The list has no bound of its own: each agent's instructions may fill a
// request body (64 KiB), and the server's JSON may write a character of
// them as six (<). 256 MiB is some hundreds of agents with the
// largest instructions there can be, and many thousands of usual ones.
const maxAgentList = 256 << 20

// resolveAgent turns what the user typed into an agent: an id of a live
// agent, else the one live agent with that name, else a deleted agent's id.
// No match, or a name several agents have, is an error that lists the ids
// to use instead.
//
// An id is asked for alone first (GET /agents/{ref}), so an agent named by
// its id is found however long the list of agents is; the list is read only
// for a name.
func resolveAgent(ctx context.Context, cl *client, ref string) (api.Agent, error) {
	var byID api.Agent
	idErr := cl.call(ctx, "GET", "/api/v1/agents/"+url.PathEscape(ref), nil, http.StatusOK, &byID,
		func() bool { return byID.ID == ref })
	if idErr == nil && byID.DeletedAt == nil {
		return byID, nil
	}
	if ae := (*apiError)(nil); idErr != nil && !(errors.As(idErr, &ae) && ae.Body.Code == api.ErrNotFound) {
		return api.Agent{}, idErr
	}
	var l api.AgentList
	if err := cl.callUpTo(ctx, maxAgentList, "GET", "/api/v1/agents", nil, http.StatusOK, &l, func() bool { return validAgentList(l) }); err != nil {
		return api.Agent{}, err
	}
	var named []api.Agent
	for _, a := range l.Agents {
		if a.Name == ref {
			named = append(named, a)
		}
	}
	switch {
	case len(named) == 1:
		return named[0], nil
	case len(named) == 0 && idErr == nil:
		return byID, nil // a deleted agent's id
	case len(named) == 0:
		return api.Agent{}, idErr // not_found
	}
	ids := make([]string, len(named))
	for i, a := range named {
		ids[i] = a.ID
	}
	return api.Agent{}, fmt.Errorf("%d agents are named %q; use an id: %s", len(named), ref, strings.Join(ids, ", "))
}

func validAgentList(l api.AgentList) bool {
	if l.Agents == nil {
		return false
	}
	for _, a := range l.Agents {
		if a.ID == "" {
			return false
		}
	}
	return true
}
