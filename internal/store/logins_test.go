package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestLoginCRUDAndKeeperToken(t *testing.T) {
	s := newStore(t)
	l1 := domain.Login{ID: "lg_1", Harness: "pi", Group: "claude"}
	l2 := domain.Login{ID: "lg_2", Harness: "pi", Group: "claude"}

	rec, err := s.CreateLogin(ctx, t0, l1, json.RawMessage(`{"login":"lg_1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Login.ID != "lg_1" || rec.Login.Harness != "pi" || rec.Login.Group != "claude" {
		t.Fatalf("created login %+v", rec.Login)
	}
	if _, ok := rec.Login.State.(domain.LoginNeedsHuman); !ok {
		t.Fatalf("initial state %T, want LoginNeedsHuman", rec.Login.State)
	}
	if _, err := s.CreateLogin(ctx, t0.Add(time.Second), l2, json.RawMessage(`{"login":"lg_2"}`)); err != nil {
		t.Fatal(err)
	}

	got, err := s.Login(ctx, "lg_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Login.ID != "lg_1" {
		t.Fatalf("Login %+v", got)
	}

	list, err := s.Logins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Login.ID != "lg_1" || list[1].Login.ID != "lg_2" {
		t.Fatalf("Logins %+v", list)
	}

	tokHash := hash("keeper-secret-1")
	if err := s.SetKeeperToken(ctx, "lg_1", tokHash); err != nil {
		t.Fatal(err)
	}
	byTok, err := s.LoginByKeeperTokenHash(ctx, tokHash)
	if err != nil {
		t.Fatal(err)
	}
	if byTok.ID != "lg_1" {
		t.Fatalf("LoginByKeeperTokenHash = %+v", byTok)
	}
	if err := s.SetKeeperToken(ctx, "lg_missing", tokHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing SetKeeperToken err = %v, want ErrNotFound", err)
	}

	validUntil := t0.Add(time.Hour)
	if _, err := s.SetLoginCredential(ctx, t0.Add(2*time.Second), "lg_1", []byte(`{"token":"abc"}`), validUntil); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteLogin(ctx, t0.Add(3*time.Second), "lg_1", json.RawMessage(`{"login":"lg_1"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Login(ctx, "lg_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted Login err = %v, want ErrNotFound", err)
	}
	if _, _, err := s.LoginCredential(ctx, "lg_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted LoginCredential err = %v, want ErrNotFound", err)
	}
	if _, err := s.LoginByKeeperTokenHash(ctx, tokHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted LoginByKeeperTokenHash err = %v, want ErrNotFound", err)
	}
	if err := s.DeleteLogin(ctx, t0.Add(4*time.Second), "lg_1", json.RawMessage(`{"login":"lg_1"}`)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteLogin err = %v, want ErrNotFound", err)
	}

	evs := all(t, s)
	var types []string
	for _, e := range evs {
		types = append(types, e.Type)
	}
	wantTypes := []string{
		domain.ServerLoginAdded,
		domain.ServerLoginAdded,
		domain.ServerLoginStateChange,
		domain.ServerLoginDeleted,
	}
	if !reflect.DeepEqual(types, wantTypes) {
		t.Fatalf("events = %v, want %v", types, wantTypes)
	}
}

func TestLoginCredentialAndCoolingRefresh(t *testing.T) {
	s := newStore(t)
	if _, err := s.CreateLogin(ctx, t0, domain.Login{ID: "lg_1", Harness: "pi", Group: "claude"}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLoginCredential(ctx, t0, "lg_1", []byte("cred"), t0); !errors.Is(err, ErrExpiredCredential) {
		t.Fatalf("expired cred err = %v, want ErrExpiredCredential", err)
	}

	v1 := t0.Add(2 * time.Hour)
	rec, err := s.SetLoginCredential(ctx, t0.Add(time.Second), "lg_1", []byte("cred-v1"), v1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec.Login.State, domain.LoginReady{ValidUntil: v1}) {
		t.Fatalf("state = %+v", rec.Login.State)
	}
	cred, vu, err := s.LoginCredential(ctx, "lg_1")
	if err != nil || !bytes.Equal(cred, []byte("cred-v1")) || !vu.Equal(v1) {
		t.Fatalf("LoginCredential = (%q, %v, %v)", cred, vu, err)
	}

	coolUntil := t0.Add(10 * time.Minute)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyLoginChangeTx(ctx, tx, t0.Add(2*time.Second), "lg_1", domain.LoginCooling{Until: coolUntil}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.commit(tx); err != nil {
		t.Fatal(err)
	}

	v2 := t0.Add(3 * time.Hour)
	rec2, err := s.SetLoginCredential(ctx, t0.Add(3*time.Second), "lg_1", []byte("cred-v2"), v2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec2.Login.State, domain.LoginCooling{Until: coolUntil}) {
		t.Fatalf("refresh during cooling changed state to %+v", rec2.Login.State)
	}
	cred2, vu2, err := s.LoginCredential(ctx, "lg_1")
	if err != nil || !bytes.Equal(cred2, []byte("cred-v2")) || !vu2.Equal(v2) {
		t.Fatalf("refreshed LoginCredential = (%q, %v, %v)", cred2, vu2, err)
	}

	rec3, err := s.SetLoginNeedsHuman(ctx, t0.Add(4*time.Second), "lg_1", "token revoked")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec3.Login.State, domain.LoginNeedsHuman{Why: "token revoked"}) {
		t.Fatalf("needs_human state = %+v", rec3.Login.State)
	}
	if _, _, err := s.LoginCredential(ctx, "lg_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after needs_human LoginCredential err = %v, want ErrNotFound", err)
	}
}

func TestScheduleDeliverEndCoolingAndTurnFailover(t *testing.T) {
	s := newStore(t)
	a := agent("ag_1")
	a.Grants.LoginGroup = "claude"
	if err := createAgent(s, a, created); err != nil {
		t.Fatal(err)
	}
	if err := s.StartPodRun(ctx, "ag_1", "pr_1", hash("pod-1"), t0, started); err != nil {
		t.Fatal(err)
	}
	send(t, s, t0, turnOf("tu_1", "ag_1", "hello"), domain.CurrentSession{}, "se_1", "")

	if _, err := s.CreateLogin(ctx, t0, domain.Login{ID: "lg_1", Harness: "pi", Group: "claude"}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLogin(ctx, t0, domain.Login{ID: "lg_2", Harness: "pi", Group: "claude"}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLoginCredential(ctx, t0.Add(time.Second), "lg_1", []byte("cred-1"), t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLoginCredential(ctx, t0.Add(time.Second), "lg_2", []byte("cred-2"), t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyLoginChangeTx(ctx, tx, t0.Add(2*time.Second), "lg_2", domain.LoginCooling{Until: t0.Add(5 * time.Minute)}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.commit(tx); err != nil {
		t.Fatal(err)
	}

	t1 := t0.Add(10 * time.Second)
	var seenSnap domain.Snapshot
	p, err := s.Schedule(ctx, t1, func(snap domain.Snapshot) domain.Plan {
		seenSnap = snap
		return domain.Plan{
			Deliver:  map[domain.AgentID]domain.LoginID{"ag_1": "lg_1"},
			Dispatch: []domain.TurnID{"tu_1"},
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seenSnap.Logins) != 2 || p.Deliver["ag_1"] != "lg_1" {
		t.Fatalf("snap logins = %d, plan = %+v", len(seenSnap.Logins), p)
	}

	t2 := t0.Add(20 * time.Second)
	if _, err := s.Schedule(ctx, t2, func(snap domain.Snapshot) domain.Plan {
		seenSnap = snap
		return domain.Plan{}
	}); err != nil {
		t.Fatal(err)
	}
	podInfo := seenSnap.Pods["ag_1"]
	if podInfo.Login == nil || *podInfo.Login != "lg_1" {
		t.Fatalf("snapshot pod login = %v, want lg_1", podInfo.Login)
	}

	limitedEv := domain.Event{
		Turn:    "tu_1",
		Seq:     1,
		At:      t0.Add(25 * time.Second),
		Type:    "turn_end",
		Payload: json.RawMessage(`{"outcome":"limited","retry_after_s":120}`),
	}
	if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{limitedEv}); err != nil {
		t.Fatal(err)
	}

	rec1, err := s.Login(ctx, "lg_1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec1.Login.State, domain.LoginCooling{Until: t0.Add(145 * time.Second)}) {
		t.Fatalf("lg_1 state after limited = %+v", rec1.Login.State)
	}
	if got := state(t, s, "tu_1"); !reflect.DeepEqual(got, domain.Queued{Reason: domain.WaitLogin}) {
		t.Fatalf("tu_1 state after limited = %+v, want WaitLogin", got)
	}

	evs := all(t, s)
	lastChange := evs[len(evs)-2]
	if lastChange.Type != domain.ServerLoginStateChange {
		t.Fatalf("expected login_state_change, got %s", lastChange.Type)
	}
	var lcp wire.LoginStatePayload
	if err := json.Unmarshal(lastChange.Payload, &lcp); err != nil {
		t.Fatal(err)
	}
	if lcp.CauseAgent == nil || *lcp.CauseAgent != "ag_1" || lcp.CauseTurn == nil || *lcp.CauseTurn != "tu_1" {
		t.Fatalf("unexpected cause in login_state_change: %+v", lcp)
	}

	t3 := t0.Add(6 * time.Minute)
	if _, err := s.Schedule(ctx, t3, func(snap domain.Snapshot) domain.Plan {
		return domain.Plan{EndCooling: []domain.LoginID{"lg_1", "lg_2"}}
	}); err != nil {
		t.Fatal(err)
	}
	rec1After, err := s.Login(ctx, "lg_1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec1After.Login.State, domain.LoginReady{ValidUntil: t0.Add(2 * time.Hour)}) {
		t.Fatalf("lg_1 after EndCooling = %+v", rec1After.Login.State)
	}
	rec2After, err := s.Login(ctx, "lg_2")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec2After.Login.State, domain.LoginNeedsHuman{Why: "credential expired while cooling"}) {
		t.Fatalf("lg_2 after EndCooling = %+v", rec2After.Login.State)
	}

	if _, err := s.Schedule(ctx, t3.Add(time.Second), func(domain.Snapshot) domain.Plan {
		return domain.Plan{Dispatch: []domain.TurnID{"tu_1"}}
	}); err != nil {
		t.Fatal(err)
	}
	authEv := domain.Event{
		Turn:    "tu_1",
		Seq:     2,
		At:      t3.Add(2 * time.Second),
		Type:    "turn_end",
		Payload: json.RawMessage(`{"outcome":"auth_required","error":"401 invalid"}`),
	}
	if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{authEv}); err != nil {
		t.Fatal(err)
	}
	rec1Auth, err := s.Login(ctx, "lg_1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec1Auth.Login.State, domain.LoginNeedsHuman{Why: "401 invalid"}) {
		t.Fatalf("lg_1 after auth_required = %+v", rec1Auth.Login.State)
	}
	if got := state(t, s, "tu_1"); !reflect.DeepEqual(got, domain.Queued{Reason: domain.WaitLogin}) {
		t.Fatalf("tu_1 after auth_required = %+v, want WaitLogin", got)
	}
}
