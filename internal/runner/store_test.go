//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/store"
)

// seedRun stores what the store wants before it takes a pod run's records
// (Shared 2026-11-25-control-loop), as internal/gateway's seed does: the
// agent, named name, its live run p.Run, and turns, Queued in this order.
func seedRun(t *testing.T, st *store.Store, name string, p gateway.Pod, turns ...domain.TurnID) {
	t.Helper()
	ctx, now := context.Background(), time.Now()
	a := domain.Agent{ID: p.Agent, Name: name, Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.OnDemand},
		Spawn: domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never}, CreatedAt: now}
	if _, err := st.Spawn(ctx, now, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: a}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	hash := make([]byte, store.HashLen) // unique per run; the tests' PodAuth does not read it
	copy(hash, p.Run)
	if err := st.StartPodRun(ctx, p.Agent, p.Run, hash, now, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	for _, id := range turns {
		if _, _, err := st.CreateTurn(ctx, time.Now(), store.NewTurn{ID: id, NewSession: domain.SessionID("se_" + id), Agent: p.Agent,
			From: domain.UserPrincipal("dv_1"), Session: domain.NewSession{}, Input: "x"},
			func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
				return json.RawMessage(`{}`), nil
			}); err != nil {
			t.Fatal(err)
		}
	}
}

// loop is the store with one step of a control loop before each batch: an
// agent with a live run and no Running turn gets its oldest Queued turn. So
// the gateway takes a runner's turns one after the other, as the server's
// loop dispatches them.
type loop struct{ *store.Store }

func (l loop) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (int64, error) {
	if _, err := l.Schedule(ctx, time.Now(), dispatchNext); err != nil {
		return 0, err
	}
	return l.Store.AppendAdapterEvents(ctx, agent, run, events)
}

func dispatchNext(s domain.Snapshot) domain.Plan {
	busy := map[domain.AgentID]bool{}
	next := map[domain.AgentID]domain.Turn{}
	for _, tu := range s.Turns {
		switch tu.State.(type) {
		case domain.Running:
			busy[tu.Agent] = true
		case domain.Queued:
			if n, ok := next[tu.Agent]; !ok || tu.CreatedAt.Before(n.CreatedAt) || tu.CreatedAt.Equal(n.CreatedAt) && tu.ID < n.ID {
				next[tu.Agent] = tu
			}
		}
	}
	var p domain.Plan
	for agent, tu := range next {
		if _, live := s.Pods[agent]; live && !busy[agent] {
			p.Dispatch = append(p.Dispatch, tu.ID)
		}
	}
	return p
}

// adapterRecords are the adapter records stored (not the server's), every page.
func adapterRecords(t *testing.T, st *store.Store) []domain.Event {
	t.Helper()
	var out []domain.Event
	for after := int64(0); ; {
		evs, next, err := st.EventsAfter(context.Background(), after, store.EventFilter{}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, slices.DeleteFunc(evs, func(e domain.Event) bool { return e.Source != domain.SourceAdapter })...)
		if next == after {
			return out
		}
		after = next
	}
}
