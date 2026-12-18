package gateway

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
)

// seed stores what the store wants before it takes a pod run's records
// (Shared 2026-11-25-control-loop): the agent, its live run pod.Run, and
// tu_1, the Running turn the tests' records name.
func seed(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	a := domain.Agent{ID: pod.Agent, Name: "lead", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.OnDemand},
		Spawn: domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never}, CreatedAt: t0}
	if _, err := st.Spawn(ctx, t0, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: a}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.StartPodRun(ctx, pod.Agent, pod.Run, make([]byte, store.HashLen), t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateTurn(ctx, t0, store.NewTurn{ID: "tu_1", NewSession: "se_1", Agent: pod.Agent,
		From: domain.UserPrincipal("dv_1"), Session: domain.NewSession{}, Input: "x"},
		func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Schedule(ctx, t0, func(domain.Snapshot) domain.Plan { return domain.Plan{Dispatch: []domain.TurnID{"tu_1"}} }); err != nil {
		t.Fatal(err)
	}
}
