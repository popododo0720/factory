package control

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
)

type fakeKeepers struct {
	mu      sync.Mutex
	running map[domain.LoginID]bool
	trace   *[]string
}

func (k *fakeKeepers) Running(_ context.Context) map[domain.LoginID]bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make(map[domain.LoginID]bool, len(k.running))
	for id, v := range k.running {
		out[id] = v
	}
	return out
}

func (k *fakeKeepers) StartKeeper(_ context.Context, login domain.Login) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.running[login.ID] = true
	*k.trace = append(*k.trace, "start:"+string(login.ID))
	return nil
}

func (k *fakeKeepers) SyncKeepers(_ context.Context, live map[domain.LoginID]domain.Login) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := live["lg_1"]; ok {
		*k.trace = append(*k.trace, "sync:lg_1")
	} else {
		*k.trace = append(*k.trace, "sync:empty")
	}
	return nil
}

func (k *fakeKeepers) Deliver(_ context.Context, run domain.PodRunID, login domain.LoginID) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	*k.trace = append(*k.trace, "deliver:"+string(run)+":"+string(login))
	return nil
}

type tracedRunners struct {
	conn  map[domain.PodRunID]domain.AgentID
	trace *[]string
}

func (r *tracedRunners) Connected() map[domain.PodRunID]domain.AgentID {
	out := make(map[domain.PodRunID]domain.AgentID, len(r.conn))
	for k, v := range r.conn {
		out[k] = v
	}
	return out
}

func (r *tracedRunners) Tell(run domain.PodRunID, want runnerwire.ToRunner) {
	*r.trace = append(*r.trace, "tell:"+string(run)+":"+want.Type+":"+want.TurnID)
}

func TestLoopKeepersStartSyncDeliverBeforeTell(t *testing.T) {
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := domain.Agent{
		ID: "ag_1", Name: "lead", Harness: "pi", Model: "m", Instructions: "be brief",
		Lifetime:  domain.Standing{Pod: domain.OnDemand},
		Grants:    domain.Grants{LoginGroup: "claude"},
		Spawn:     domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never},
		CreatedAt: t0,
	}
	if _, err := st.Spawn(ctx, t0, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: a}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.StartPodRun(ctx, "ag_1", "pr_1", make([]byte, store.HashLen), t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateTurn(ctx, t0, store.NewTurn{
		ID: "tu_1", NewSession: "se_1", Agent: "ag_1", From: domain.UserPrincipal("dv_1"),
		Session: domain.NewSession{}, Input: "hi",
	}, func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateLogin(ctx, t0, domain.Login{ID: "lg_1", Harness: "pi", Group: "claude"}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetLoginCredential(ctx, t0.Add(time.Second), "lg_1", []byte(`{"tok":"k"}`), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	now := t0.Add(2 * time.Second)
	var trace []string
	rn := &tracedRunners{conn: map[domain.PodRunID]domain.AgentID{"pr_1": "ag_1"}, trace: &trace}
	km := &fakeKeepers{running: map[domain.LoginID]bool{}, trace: &trace}
	pds := &pods{st: st, now: &now}
	loop := New(st, rn, pds, Config{
		Limits:  limits,
		Now:     func() time.Time { return now },
		Keepers: km,
	})

	if err := loop.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	wantTick1 := []string{"start:lg_1", "sync:lg_1", "deliver:pr_1:lg_1", "tell:pr_1:turn:tu_1"}
	if !reflect.DeepEqual(trace, wantTick1) {
		t.Fatalf("tick1 trace = %v, want %v", trace, wantTick1)
	}

	trace = nil
	now = now.Add(time.Second)
	if err := loop.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	wantTick2 := []string{"sync:lg_1", "deliver:pr_1:lg_1", "tell:pr_1:turn:tu_1"}
	if !reflect.DeepEqual(trace, wantTick2) {
		t.Fatalf("tick2 trace = %v, want %v", trace, wantTick2)
	}
	if idxD, idxT := slices.Index(trace, "deliver:pr_1:lg_1"), slices.Index(trace, "tell:pr_1:turn:tu_1"); idxD < 0 || idxD > idxT {
		t.Fatalf("deliver not before tell: %v", trace)
	}
}
