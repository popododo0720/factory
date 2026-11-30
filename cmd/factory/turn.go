package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/popododo0720/factory/proto/api"
)

// abort <turn id> [--json]: asks the turn to stop (POST
// /turns/{id}/abort) and says what the turn is now. A queued turn ends
// aborted at once; a running one is only marked and ends when its runner
// stops it; a done one stays as it is. Run again (after a 4 too), it ends
// the same: asking twice changes nothing (store.AbortTurn).
func abort(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("abort")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err == nil && pos[0] == "" {
		err = fmt.Errorf("%w: an empty turn id", errUsage)
	}
	if err != nil {
		return err
	}
	id := pos[0]
	var t api.Turn
	if err := cl.call(ctx, "POST", "/api/v1/turns/"+url.PathEscape(id)+"/abort", nil, http.StatusOK, &t,
		func() bool { return aborted(t, id) }); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, t)
	}
	var out string
	switch {
	case t.State.Type == api.TurnRunning:
		out = "asked to stop, still running"
	case t.State.Outcome == api.OutcomeAborted:
		out = "aborted"
	default:
		out = "already done (" + t.State.Outcome + ")"
	}
	_, err = fmt.Fprintf(e.stdout, "%s %s\n", t.ID, out)
	return err
}

// aborted: t is turn id, whole, as an abort leaves it: running (marked) or
// done, never queued (openapi.yaml, abortTurn).
func aborted(t api.Turn, id string) bool {
	return validTurn(t) && t.ID == id && t.State.Type != api.TurnQueued
}

// validTurn: t has what the API always sends, its state one of the three
// with exactly its own fields (proto/api TurnState), its sender one of the
// three principals.
func validTurn(t api.Turn) bool {
	s := t.State
	var state bool
	switch s.Type {
	case api.TurnQueued:
		state = s.Reason != nil && s.StartedAt == nil && s.Outcome == "" && s.FinalText == nil && s.Error == nil && s.EndedAt == nil
	case api.TurnRunning:
		state = s.StartedAt != nil && !s.StartedAt.IsZero() && s.Reason == nil && s.Outcome == "" && s.FinalText == nil && s.Error == nil && s.EndedAt == nil
	case api.TurnDone:
		state = (s.Outcome == api.OutcomeCompleted || s.Outcome == api.OutcomeAborted || s.Outcome == api.OutcomeFailed) &&
			s.FinalText != nil && s.Error != nil && s.EndedAt != nil && !s.EndedAt.IsZero() && s.Reason == nil && s.StartedAt == nil
	}
	var from bool
	switch f := t.From; f.Type {
	case api.PrincipalUser:
		from = f.Device != "" && f.Agent == ""
	case api.PrincipalAgent:
		from = isID(f.Agent) && f.Device == ""
	case api.PrincipalSystem:
		from = f.Device == "" && f.Agent == ""
	}
	return state && from && t.ID != "" && t.Session != "" && isID(t.Agent) && !t.CreatedAt.IsZero() &&
		(t.ParentTurn == nil || *t.ParentTurn != "")
}
