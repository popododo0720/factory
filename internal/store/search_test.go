package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

func TestSearchEventsMigrationTriggerAndFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fts.db")

	allMigrations := append([]string(nil), migrations...)
	beforeFTS := allMigrations[:len(allMigrations)-1]
	setMigrations(t, beforeFTS...)
	sOld := open(t, path)
	createAgent(sOld, agent("ag_1"), created)
	createAgent(sOld, agent("ag_2"), created)
	if _, err := sOld.db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', '', 'server', 100, 'turn_input', ?)`, []byte(`{"input":"legacy p150a cache hit"}`)); err != nil {
		t.Fatal(err)
	}
	sOld.Close()

	migrations = allMigrations
	s := open(t, path)
	defer s.Close()

	if _, _, err := s.CreateTurn(ctx, t0, NewTurn{
		ID: "tu_1", NewSession: "se_1", Agent: "ag_1", From: domain.UserPrincipal("dv_1"),
		Session: domain.NewSession{}, Input: "seed turn",
	}, func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
		return json.RawMessage(`{"input":"seed turn"}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartPodRun(ctx, "ag_1", "pr_1", make([]byte, HashLen), t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Schedule(ctx, t0, func(domain.Snapshot) domain.Plan {
		return domain.Plan{Dispatch: []domain.TurnID{"tu_1"}}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{
		{Turn: "tu_1", Seq: 1, At: t0.Add(time.Second), Type: "step_end", Payload: json.RawMessage(`{"text":"fixed err:401 foo-bar and 한글 검색"}`)},
		{Turn: "tu_1", Seq: 2, At: t0.Add(2 * time.Second), Type: "turn_end", Payload: json.RawMessage(`{"outcome":"completed","final_text":"done foo-bar"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_2', '', 'server', 200, 'note', ?)`, []byte(`{"detail":"foo-bar on ag_2"}`)); err != nil {
		t.Fatal(err)
	}

	hitsOld, err := s.SearchEvents(ctx, SearchQuery{Query: "p150a cache"})
	if err != nil || len(hitsOld) != 1 || hitsOld[0].Event.Agent != "ag_1" {
		t.Fatalf("backfill search = (%+v, %v)", hitsOld, err)
	}

	hitsPunct, err := s.SearchEvents(ctx, SearchQuery{Query: `"err:401" foo-bar`})
	if err != nil || len(hitsPunct) != 1 || hitsPunct[0].Event.Type != "step_end" || hitsPunct[0].Snippet == "" {
		t.Fatalf("punctuation search = (%+v, %v)", hitsPunct, err)
	}

	hitsKorean, err := s.SearchEvents(ctx, SearchQuery{Query: "한글"})
	if err != nil || len(hitsKorean) != 1 || hitsKorean[0].Event.Agent != "ag_1" {
		t.Fatalf("unicode search = (%+v, %v)", hitsKorean, err)
	}

	set1, err := s.AgentSet(ctx, "ag_1", false)
	if err != nil {
		t.Fatal(err)
	}
	hitsScoped, err := s.SearchEvents(ctx, SearchQuery{Query: "foo-bar", Agents: &set1, Types: []string{"turn_end"}})
	if err != nil || len(hitsScoped) != 1 || hitsScoped[0].Event.Agent != "ag_1" || hitsScoped[0].Event.Type != "turn_end" {
		t.Fatalf("scoped+typed search = (%+v, %v)", hitsScoped, err)
	}

	if _, err := s.SearchEvents(ctx, SearchQuery{Query: "   "}); !errors.Is(err, ErrInvalidSearchQuery) {
		t.Fatalf("empty search err = %v, want ErrInvalidSearchQuery", err)
	}
}

func TestSessionEventsLatestAndErrors(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "sess.db"))
	defer s.Close()

	if _, _, err := s.SessionEvents(ctx, "ag_missing", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing agent err = %v", err)
	}
	createAgent(s, agent("ag_1"), created)
	if sid, evs, err := s.SessionEvents(ctx, "ag_1", ""); err != nil || sid != "" || len(evs) != 0 {
		t.Fatalf("no sessions = (%q, %d, %v)", sid, len(evs), err)
	}
	if _, _, err := s.SessionEvents(ctx, "ag_1", "se_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session err = %v", err)
	}

	from := domain.UserPrincipal("dv_1")
	if _, _, err := s.CreateTurn(ctx, t0, NewTurn{
		ID: "tu_1", NewSession: "se_1", Agent: "ag_1", From: from,
		Session: domain.NewSession{}, Input: "first turn",
	}, func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
		return json.RawMessage(`{"input":"first turn"}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateTurn(ctx, t0.Add(time.Second), NewTurn{
		ID: "tu_2", NewSession: "se_2", Agent: "ag_1", From: from,
		Session: domain.NewSession{}, Input: "latest turn",
	}, func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
		return json.RawMessage(`{"input":"latest turn"}`), nil
	}); err != nil {
		t.Fatal(err)
	}

	sid, evs, err := s.SessionEvents(ctx, "ag_1", "")
	if err != nil || sid != "se_2" || len(evs) == 0 {
		t.Fatalf("latest session = (%q, %d, %v)", sid, len(evs), err)
	}
	for _, e := range evs {
		if e.Turn != "tu_2" {
			t.Fatalf("unexpected turn in se_2: %+v", e)
		}
	}
}
