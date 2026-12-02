package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

func contextRec(seq int64, turn domain.TurnID, at time.Time, model, prompt string, tools ...string) domain.Event {
	l := map[string]any{"type": "context", "turn_id": string(turn), "first": false, "model": model, "system_prompt": prompt}
	ts := []map[string]string{}
	for _, n := range tools {
		ts = append(ts, map[string]string{"name": n})
	}
	l["tools"] = ts
	b, err := json.Marshal(l)
	if err != nil {
		panic(err)
	}
	return adapterRec(seq, turn, at, string(b))
}

// contextID is the id of ag_1's adapter record seq.
func contextID(t *testing.T, s *Store, seq int64) int64 {
	t.Helper()
	for _, e := range all(t, s) {
		if e.Source == domain.SourceAdapter && e.Seq == seq {
			return e.ID
		}
	}
	t.Fatalf("no adapter record %d", seq)
	return 0
}

func changes(t *testing.T, s *Store) []domain.Event {
	t.Helper()
	var out []domain.Event
	for _, e := range all(t, s) {
		if e.Type == wire.RecordContextChange {
			out = append(out, e)
		}
	}
	return out
}

// next ends the running turn of ag_1 (seq is its turn_end's) and runs the
// next queued one.
func next(t *testing.T, s *Store, seq int64, turn domain.TurnID, at time.Time) {
	t.Helper()
	appendOK(t, s, "ag_1", "pr_1", []domain.Event{adapterRec(seq, turn, at, `{"type":"turn_end","turn_id":"`+string(turn)+`","outcome":"completed","final_text":""}`)}, seq)
	if _, err := s.Schedule(ctx, at, real); err != nil {
		t.Fatal(err)
	}
}

// Rationale 3-4 (D2): a "context" that differs from the one before it in the
// same conversation gets one context_change right after it: same agent,
// turn and time, source derived, tool names sorted. A conversation's first,
// the same again, a replay and a new conversation's first get none. Its
// context_from and context_to are the ids of the two contexts compared
// (rationale 4-8, D2b), here of the same turn.
func TestContextChange(t *testing.T) {
	s, t1, _ := running(t) // tu_1 and tu_2 in se_1, tu_1 running
	at := t1.Add(time.Second)
	appendOK(t, s, "ag_1", "pr_1", []domain.Event{
		contextRec(1, "tu_1", at, "m1", "p1", "read", "edit"), // the conversation's first
		contextRec(2, "tu_1", at, "m1", "p1", "edit", "read"), // the same, tools in another order
	}, 2)
	if c := changes(t, s); len(c) != 0 {
		t.Fatalf("first and same: %+v", c)
	}

	changed := at.Add(time.Second)
	batch := []domain.Event{contextRec(3, "tu_1", changed, "m2", "p2", "read", "zap", "bash")}
	appendOK(t, s, "ag_1", "pr_1", batch, 3)
	appendOK(t, s, "ag_1", "pr_1", batch, 3) // a resend is a replay
	evs := all(t, s)
	c := changes(t, s)
	if len(c) != 1 {
		t.Fatalf("%d context_change, want 1: %+v", len(c), c)
	}
	ctxRec := evs[slices.IndexFunc(evs, func(e domain.Event) bool { return e.Source == domain.SourceAdapter && e.Seq == 3 })]
	if got := c[0]; got.ID != ctxRec.ID+1 || got.Agent != "ag_1" || got.Turn != "tu_1" || got.Source != domain.SourceDerived ||
		!got.At.Equal(changed) || got.PodRun != "" || got.Seq != 0 {
		t.Errorf("context_change %+v after context %d", got, ctxRec.ID)
	}
	var p wire.ContextChangePayload
	if err := json.Unmarshal(c[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	want := wire.ContextChangePayload{SystemPromptChanged: true, ToolsAdded: []string{"bash", "zap"}, ToolsRemoved: []string{"edit"}, ModelFrom: "m1", ModelTo: "m2",
		ContextFrom: contextID(t, s, 2), ContextTo: ctxRec.ID} // the same one, 2, not 1
	if !jsonEqual(p, want) {
		t.Errorf("payload %s, want %+v", c[0].Payload, want)
	}

	// The next turn of the same conversation compares with the last context
	// of the one before.
	next(t, s, 4, "tu_1", changed)
	appendOK(t, s, "ag_1", "pr_1", []domain.Event{contextRec(5, "tu_2", changed, "m2", "p2", "read", "zap", "bash")}, 5)
	if c := changes(t, s); len(c) != 1 {
		t.Fatalf("same context in the next turn: %d context_change", len(c))
	}
	appendOK(t, s, "ag_1", "pr_1", []domain.Event{contextRec(6, "tu_2", changed, "m2", "p3", "read", "zap", "bash")}, 6)
	if c := changes(t, s); len(c) != 2 || c[1].Turn != "tu_2" ||
		string(c[1].Payload) != fmt.Sprintf(`{"system_prompt_changed":true,"context_from":%d,"context_to":%d}`, contextID(t, s, 5), contextID(t, s, 6)) {
		t.Fatalf("%+v", c)
	}

	// A new conversation's first context has nothing before it (risk 5).
	send(t, s, changed, turnOf("tu_4", "ag_1", "four"), domain.NewSession{}, "se_4", "")
	next(t, s, 7, "tu_2", changed)
	appendOK(t, s, "ag_1", "pr_1", []domain.Event{contextRec(8, "tu_4", changed, "m9", "other", "x")}, 8)
	if c := changes(t, s); len(c) != 2 {
		t.Fatalf("new conversation: %+v", c)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// A batch the store ends the run on (a record of a turn that is not
// running) keeps what came before it, a context and its context_change too.
func TestContextChangeBeforeAMismatch(t *testing.T) {
	s, t1, _ := running(t)
	appendOK(t, s, "ag_1", "pr_1", []domain.Event{contextRec(1, "tu_1", t1, "m1", "p1")}, 1)
	_, err := s.AppendAdapterEvents(ctx, "ag_1", "pr_1", []domain.Event{
		contextRec(2, "tu_1", t1, "m2", "p1"),
		adapterRec(3, "tu_2", t1, `{"type":"step_start","turn_id":"tu_2","step":1}`),
	})
	if !errors.Is(err, ErrRunEnded) {
		t.Fatalf("%v, want ErrRunEnded", err)
	}
	if c := changes(t, s); len(c) != 1 ||
		string(c[0].Payload) != fmt.Sprintf(`{"system_prompt_changed":false,"model_from":"m1","model_to":"m2","context_from":%d,"context_to":%d}`, contextID(t, s, 1), contextID(t, s, 2)) {
		t.Fatalf("%+v", c)
	}
	var adapter int
	for _, e := range all(t, s) {
		if e.Source == domain.SourceAdapter {
			adapter++
		}
	}
	if adapter != 2 {
		t.Errorf("%d adapter records, want 2", adapter)
	}
}

// Migration 7 on a database with a conversation: it has no last context
// (NULL), so its next one counts as its first (risk 6).
func TestContextMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execByHand(db, strings.Join(migrations[:6], "\n")+`
		PRAGMA user_version = 6;
		INSERT INTO agents (id, name, harness, model, instructions, lifetime, pod_mode, secret_refs, login_group, spawn_disposable, spawn_standing, created_at)
			VALUES ('ag_1', 'lead', 'pi', 'm', '', 'standing', 'always', '[]', '', 'no', 'no', 1);
		INSERT INTO sessions (id, agent, title, created_at) VALUES ('se_1', 'ag_1', '', 1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var last sql.NullInt64
	if err := s.db.QueryRow(`SELECT context_event FROM sessions WHERE id = 'se_1'`).Scan(&last); err != nil || last.Valid {
		t.Errorf("context_event %v, %v; want NULL", last, err)
	}
	if v := userVersion(t, path); v != len(migrations) {
		t.Errorf("version %d", v)
	}
	// It points at a record, never at none.
	if _, err := s.db.Exec(`UPDATE sessions SET context_event = 999 WHERE id = 'se_1'`); err == nil {
		t.Error("context_event took an id no record has")
	}
}
