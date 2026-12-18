package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

func agent(id domain.AgentID) domain.Agent {
	return domain.Agent{
		ID: id, Name: "lead", Harness: "pi", Model: "m1", Instructions: "be brief",
		Lifetime:  domain.Standing{Pod: domain.AlwaysOn},
		Grants:    domain.Grants{SecretRefs: []string{"gh"}, LoginGroup: "claude"},
		Spawn:     domain.SpawnPolicy{Disposable: domain.Freely, Standing: domain.WithApproval},
		CreatedAt: t0,
	}
}

var created = json.RawMessage(`{"by":{"type":"user","device":"dv_1"}}`)

// createAgent stores a as Spawn does once the rules allowed it.
func createAgent(s *Store, a domain.Agent, payload json.RawMessage) error {
	_, err := s.Spawn(ctx, t0, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: a}, payload, nil
	})
	return err
}

func TestSpawnStoresTheAgent(t *testing.T) {
	s := newStore(t)
	lead := agent("ag_lead")
	if err := createAgent(s, lead, created); err != nil {
		t.Fatal(err)
	}
	sub := agent("ag_sub")
	sub.Parent, sub.Lifetime, sub.Grants = &lead.ID, &domain.Standing{Pod: domain.OnDemand}, domain.Grants{}
	if err := createAgent(s, sub, created); err != nil {
		t.Fatal(err)
	}
	got, err := s.Agent(ctx, "ag_lead")
	if err != nil || !reflect.DeepEqual(got, lead) {
		t.Errorf("agent %+v, %v; want %+v", got, err, lead)
	}
	sub.Lifetime = domain.Standing{Pod: domain.OnDemand}
	if got, err := s.Agent(ctx, "ag_sub"); err != nil || !reflect.DeepEqual(got, sub) {
		t.Errorf("agent %+v, %v; want %+v", got, err, sub)
	}
	if _, err := s.Agent(ctx, "ag_nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown agent: %v", err)
	}
	evs := all(t, s)
	if len(evs) != 2 || evs[0].Source != domain.SourceServer || evs[0].Type != domain.ServerAgentCreated || evs[0].Agent != "ag_lead" ||
		evs[0].Turn != "" || !evs[0].At.Equal(t0) || string(evs[0].Payload) != string(created) || evs[1].Agent != "ag_sub" {
		t.Errorf("records %+v", evs)
	}
}

// An allowed agent the store cannot take stores neither the row nor the record.
func TestSpawnAllowedRefusals(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	orphan := agent("ag_2")
	orphan.Parent = new(domain.AgentID)
	*orphan.Parent = "ag_nope"
	for name, c := range map[string]struct {
		a       domain.Agent
		payload string
	}{
		"one task":       {func() domain.Agent { a := agent("ag_2"); a.Lifetime = domain.OneTask{Task: "x"}; return a }(), string(created)},
		"no lifetime":    {func() domain.Agent { a := agent("ag_2"); a.Lifetime = nil; return a }(), string(created)},
		"nil pointer":    {func() domain.Agent { a := agent("ag_2"); a.Lifetime = (*domain.Standing)(nil); return a }(), string(created)},
		"bad pod mode":   {func() domain.Agent { a := agent("ag_2"); a.Lifetime = domain.Standing{}; return a }(), string(created)},
		"bad permission": {func() domain.Agent { a := agent("ag_2"); a.Spawn.Standing = "maybe"; return a }(), string(created)},
		"no harness":     {func() domain.Agent { a := agent("ag_2"); a.Harness = ""; return a }(), string(created)},
		"no id":          {func() domain.Agent { a := agent(""); return a }(), string(created)},
		"no time":        {func() domain.Agent { a := agent("ag_2"); a.CreatedAt = time.Time{}; return a }(), string(created)},
		"deleted":        {func() domain.Agent { a := agent("ag_2"); a.DeletedAt = &t0; return a }(), string(created)},
		"same id":        {agent("ag_1"), string(created)},
		"unknown parent": {orphan, string(created)},
		"array payload":  {agent("ag_2"), `[]`},
		"null payload":   {agent("ag_2"), `null`},
	} {
		if err := createAgent(s, c.a, json.RawMessage(c.payload)); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if n := count(t, s, "agents"); n != 1 {
		t.Errorf("%d agents, want 1", n)
	}
	if n := len(all(t, s)); n != 1 {
		t.Errorf("%d records, want 1", n)
	}
}

func TestPodRuns(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	started := json.RawMessage(`{"pod_run":"pr_1"}`)
	if err := s.StartPodRun(ctx, "ag_1", "pr_1", hash("pod-1"), t0, started); err != nil {
		t.Fatal(err)
	}
	if a, r, err := s.PodRunByTokenHash(ctx, hash("pod-1")); err != nil || a != "ag_1" || r != "pr_1" {
		t.Errorf("by token: %q %q %v", a, r, err)
	}
	if err := s.StartPodRun(ctx, "ag_1", "pr_2", hash("pod-2"), t0, started); !errors.Is(err, ErrRunLive) {
		t.Errorf("second live run: %v", err)
	}
	for _, bad := range []string{"device token", "pod-2"} {
		if _, _, err := s.PodRunByTokenHash(ctx, hash(bad)); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	stopped := json.RawMessage(`{"pod_run":"pr_1","reason":"restarted"}`)
	if err := s.EndPodRun(ctx, "pr_1", t0.Add(time.Minute), stopped); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PodRunByTokenHash(ctx, hash("pod-1")); !errors.Is(err, ErrNotFound) {
		t.Errorf("ended run: %v", err)
	}
	if err := s.EndPodRun(ctx, "pr_1", t0.Add(2*time.Minute), stopped); err != nil {
		t.Errorf("end twice: %v", err)
	}
	if err := s.EndPodRun(ctx, "pr_nope", t0, stopped); !errors.Is(err, ErrNotFound) {
		t.Errorf("end unknown: %v", err)
	}
	if err := s.StartPodRun(ctx, "ag_1", "pr_2", hash("pod-2"), t0.Add(time.Minute), started); err != nil {
		t.Fatalf("after the end: %v", err)
	}
	evs := all(t, s)
	want := []string{domain.ServerAgentCreated, domain.ServerPodStarted, domain.ServerPodStopped, domain.ServerPodStarted}
	if len(evs) != len(want) {
		t.Fatalf("records %+v", evs)
	}
	for i, e := range evs {
		if e.Type != want[i] || e.Agent != "ag_1" || e.Source != domain.SourceServer {
			t.Errorf("record %d: %+v", i, e)
		}
	}
	if !evs[2].At.Equal(t0.Add(time.Minute)) || string(evs[2].Payload) != string(stopped) {
		t.Errorf("pod_stopped %+v", evs[2])
	}

	// Refused starts store nothing.
	for name, err := range map[string]error{
		"unknown agent": s.StartPodRun(ctx, "ag_nope", "pr_3", hash("pod-3"), t0, started),
		"short hash":    s.StartPodRun(ctx, "ag_1", "pr_3", []byte("pod-3"), t0, started),
		"no time":       s.StartPodRun(ctx, "ag_1", "pr_3", hash("pod-3"), time.Time{}, started),
	} {
		if err == nil {
			t.Errorf("%s: started", name)
		}
	}
	s.EndPodRun(ctx, "pr_2", t0.Add(time.Hour), stopped)
	for name, err := range map[string]error{
		"same run id":  s.StartPodRun(ctx, "ag_1", "pr_1", hash("pod-3"), t0, started),
		"same token":   s.StartPodRun(ctx, "ag_1", "pr_3", hash("pod-1"), t0, started),
		"bad payload":  s.StartPodRun(ctx, "ag_1", "pr_3", hash("pod-3"), t0, json.RawMessage(`"x"`)),
		"empty run id": s.StartPodRun(ctx, "ag_1", "", hash("pod-3"), t0, started),
	} {
		if err == nil {
			t.Errorf("%s: started", name)
		}
	}
	if n := count(t, s, "pod_runs"); n != 2 {
		t.Errorf("%d runs, want 2", n)
	}
	if n := len(all(t, s)); n != 5 {
		t.Errorf("%d records, want 5", n)
	}
}

// A deleted agent's token stops working, and its pod cannot start again.
func TestDeletedAgentHasNoPod(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	s.StartPodRun(ctx, "ag_1", "pr_1", hash("pod-1"), t0, json.RawMessage(`{}`))
	if _, err := s.db.Exec(`UPDATE agents SET deleted_at = ? WHERE id = 'ag_1'`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PodRunByTokenHash(ctx, hash("pod-1")); !errors.Is(err, ErrNotFound) {
		t.Errorf("token of a deleted agent: %v", err)
	}
	s.EndPodRun(ctx, "pr_1", t0, json.RawMessage(`{}`))
	if err := s.StartPodRun(ctx, "ag_1", "pr_2", hash("pod-2"), t0, json.RawMessage(`{}`)); !errors.Is(err, ErrNotFound) {
		t.Errorf("start for a deleted agent: %v", err)
	}
	if a, err := s.Agent(ctx, "ag_1"); err != nil || a.DeletedAt == nil || !a.DeletedAt.Equal(t0) {
		t.Errorf("deleted agent %+v, %v", a, err)
	}
}

// Each rule of the schema refuses a row that breaks it, a NULL in a required
// column too; foreign keys are on. Rows go in by SQL, as a later bug in Go
// would write them.
func TestSchemaRules(t *testing.T) {
	s := newStore(t)
	exec := func(q string) error { _, err := execByHand(s.db, q); return err }
	const agentCols = `INSERT INTO agents (id, parent, name, harness, model, instructions, lifetime, pod_mode, task, secret_refs, login_group, spawn_disposable, spawn_standing, created_at) VALUES `
	const turnCols = `INSERT INTO turns (id, session, agent, from_kind, from_id, parent_turn, send_key, input, state, wait_reason, started_at, outcome, final_text, error, ended_at, created_at) VALUES `
	for _, q := range []string{
		agentCols + `('ag_1', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[]', '', 'yes', 'no', 1)`,
		agentCols + `('ag_2', 'ag_1', 'b', 'pi', 'm', '', 'one_task', NULL, 'do it', '["x"]', '', 'no', 'no', 1)`,
		`INSERT INTO sessions (id, agent, title, created_at) VALUES ('se_1', 'ag_1', '', 1), ('se_2', 'ag_2', '', 1)`,
		turnCols + `('tu_1', 'se_1', 'ag_1', 'user', 'dv_1', NULL, 'k1', 'hi', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`,
		turnCols + `('tu_2', 'se_2', 'ag_2', 'agent', 'ag_1', 'tu_1', '', 'go', 'running', NULL, 5, NULL, NULL, NULL, NULL, 1)`,
		turnCols + `('tu_3', 'se_1', 'ag_1', 'system', '', NULL, '', 'note', 'done', NULL, NULL, 'completed', 'ok', '', 9, 1)`,
		turnCols + `('tu_4', 'se_1', 'ag_1', 'user', 'dv_2', NULL, 'k1', 'hi', 'queued', 'capacity', NULL, NULL, NULL, NULL, NULL, 1)`, // same key, another device
		turnCols + `('tu_5', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'a', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`,            // no key: never a repeat
		turnCols + `('tu_6', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'a', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`,
		`INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('pr_1', 'ag_1', randomblob(32), 1)`,
		`INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('pr_2', 'ag_2', randomblob(32), 1)`,
	} {
		if err := exec(q); err != nil {
			t.Fatalf("a good row was refused: %v\n%s", err, q)
		}
	}
	agentRow := func(r string) string { return agentCols + r }
	turnRow := func(r string) string { return turnCols + r }
	for name, q := range map[string]string{
		"agent: empty id":            agentRow(`('', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[]', '', 'yes', 'no', 1)`),
		"agent: unknown parent":      agentRow(`('ag_9', 'ag_x', 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[]', '', 'yes', 'no', 1)`),
		"agent: empty harness":       agentRow(`('ag_9', NULL, 'a', '', 'm', '', 'standing', 'always', NULL, '[]', '', 'yes', 'no', 1)`),
		"agent: bad lifetime":        agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'forever', 'always', NULL, '[]', '', 'yes', 'no', 1)`),
		"agent: standing, no mode":   agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', NULL, NULL, '[]', '', 'yes', 'no', 1)`),
		"agent: standing, bad mode":  agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'often', NULL, '[]', '', 'yes', 'no', 1)`),
		"agent: standing + task":     agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', 'x', '[]', '', 'yes', 'no', 1)`),
		"agent: one task, no task":   agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'one_task', NULL, NULL, '[]', '', 'yes', 'no', 1)`),
		"agent: one task + mode":     agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'one_task', 'always', 'x', '[]', '', 'yes', 'no', 1)`),
		"agent: refs not json":       agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, 'gh', '', 'yes', 'no', 1)`),
		"agent: refs hold a number":  agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '["gh", 1]', '', 'yes', 'no', 1)`),
		"agent: refs hold an object": agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[{}]', '', 'yes', 'no', 1)`),
		"agent: refs hold null":      agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[null]', '', 'yes', 'no', 1)`),
		"agent: refs hold an array":  agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[["gh"]]', '', 'yes', 'no', 1)`),
		"agent: refs an object":      agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '{}', '', 'yes', 'no', 1)`),
		"agent: bad permission":      agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[]', '', 'maybe', 'no', 1)`),
		"agent: NULL permission":     agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[]', '', 'yes', NULL, 1)`),
		"agent: time as text":        agentRow(`('ag_9', NULL, 'a', 'pi', 'm', '', 'standing', 'always', NULL, '[]', '', 'yes', 'no', 'now')`),

		"run: unknown agent":     `INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('pr_9', 'ag_x', randomblob(32), 1)`,
		"run: second live":       `INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('pr_9', 'ag_1', randomblob(32), 1)`,
		"run: short hash":        `INSERT INTO pod_runs (id, agent, token_hash, started_at, ended_at) VALUES ('pr_9', 'ag_1', randomblob(31), 1, 2)`,
		"run: token as text":     `INSERT INTO pod_runs (id, agent, token_hash, started_at, ended_at) VALUES ('pr_9', 'ag_1', '0123456789abcdef0123456789abcdef', 1, 2)`,
		"run: empty id":          `INSERT INTO pod_runs (id, agent, token_hash, started_at, ended_at) VALUES ('', 'ag_1', randomblob(32), 1, 2)`,
		"session: unknown agent": `INSERT INTO sessions (id, agent, title, created_at) VALUES ('se_9', 'ag_x', '', 1)`,

		"turn: session of another agent": turnRow(`('tu_9', 'se_2', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: unknown session":          turnRow(`('tu_9', 'se_x', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: unknown parent turn":      turnRow(`('tu_9', 'se_1', 'ag_1', 'agent', 'ag_2', 'tu_x', '', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: parent turn from a user":  turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', 'tu_1', '', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: bad from kind":            turnRow(`('tu_9', 'se_1', 'ag_1', 'device', 'dv_1', NULL, '', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: system with an id":        turnRow(`('tu_9', 'se_1', 'ag_1', 'system', 'x', NULL, '', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: user without an id":       turnRow(`('tu_9', 'se_1', 'ag_1', 'user', '', NULL, '', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: same key, same device":    turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, 'k1', 'x', 'queued', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: bad state":                turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'paused', '', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: queued, NULL reason":      turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'queued', NULL, NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: queued, bad reason":       turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'queued', 'tired', NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: queued + started":         turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'queued', '', 5, NULL, NULL, NULL, NULL, 1)`),
		"turn: queued + outcome":         turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'queued', '', NULL, 'completed', NULL, NULL, NULL, 1)`),
		"turn: running, NULL start":      turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'running', NULL, NULL, NULL, NULL, NULL, NULL, 1)`),
		"turn: running + reason":         turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'running', '', 5, NULL, NULL, NULL, NULL, 1)`),
		"turn: running + ended":          turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'running', NULL, 5, NULL, NULL, NULL, 9, 1)`),
		"turn: done, NULL outcome":       turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'done', NULL, NULL, NULL, 'ok', '', 9, 1)`),
		"turn: done, bad outcome":        turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'done', NULL, NULL, 'great', 'ok', '', 9, 1)`),
		"turn: done, NULL final text":    turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'done', NULL, NULL, 'completed', NULL, '', 9, 1)`),
		"turn: done, NULL error":         turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'done', NULL, NULL, 'completed', 'ok', NULL, 9, 1)`),
		"turn: done, NULL end":           turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'done', NULL, NULL, 'completed', 'ok', '', NULL, 1)`),
		"turn: done + started":           turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'done', NULL, 5, 'completed', 'ok', '', 9, 1)`),
		"turn: done + reason":            turnRow(`('tu_9', 'se_1', 'ag_1', 'user', 'dv_1', NULL, '', 'x', 'done', '', NULL, 'completed', 'ok', '', 9, 1)`),

		"delete an agent with a run": `DELETE FROM agents WHERE id = 'ag_2'`,
		"update refs to a number":    `UPDATE agents SET secret_refs = '[1]' WHERE id = 'ag_1'`,
	} {
		if err := exec(q); err == nil {
			t.Errorf("%s: stored", name)
		} else if strings.Contains(err.Error(), "syntax") || strings.Contains(err.Error(), "no such") {
			t.Errorf("%s: a broken test row: %v", name, err)
		}
	}
	var fk int
	if err := queryRowByHand(s.db, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign_keys = %d, %v", fk, err)
	}
}

// A pod_stopped record that cannot be written leaves the run live: the token
// still works, and a retry ends it with one record.
func TestEndPodRunIsOneTransaction(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	s.StartPodRun(ctx, "ag_1", "pr_1", hash("pod-1"), t0, json.RawMessage(`{}`))
	for _, bad := range []string{`[]`, `null`, `"x"`, ``} {
		if err := s.EndPodRun(ctx, "pr_1", t0, json.RawMessage(bad)); err == nil {
			t.Fatalf("payload %q: ended", bad)
		}
	}
	if _, _, err := s.PodRunByTokenHash(ctx, hash("pod-1")); err != nil {
		t.Fatalf("after failed ends the token no longer works: %v", err)
	}
	if err := s.EndPodRun(ctx, "pr_1", t0, json.RawMessage(`{"reason":"idle"}`)); err != nil {
		t.Fatal(err)
	}
	s.EndPodRun(ctx, "pr_1", t0, json.RawMessage(`{"reason":"idle"}`))
	stopped := 0
	for _, e := range all(t, s) {
		if e.Type == domain.ServerPodStopped {
			stopped++
		}
	}
	if _, _, err := s.PodRunByTokenHash(ctx, hash("pod-1")); !errors.Is(err, ErrNotFound) || stopped != 1 {
		t.Errorf("after the retry: %v, %d pod_stopped records", err, stopped)
	}
}

// set is an UpdateAgent callback that asks for these values and payload.
func set(model, instructions string, payload json.RawMessage) func(domain.Agent) (string, string, json.RawMessage, error) {
	return func(domain.Agent) (string, string, json.RawMessage, error) { return model, instructions, payload, nil }
}

// UpdateAgent writes the two values and agent_changed in one commit, and
// changes nothing else of the agent.
func TestUpdateAgent(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	commits := 0
	s.AfterCommit(func() { commits++ })
	var seen domain.Agent
	changed := json.RawMessage(`{"by":{"type":"user","device":"dv_1"},"model":{"from":"m1","to":"m2"}}`)
	at := t0.Add(time.Minute)
	got, err := s.UpdateAgent(ctx, at, "ag_1", func(a domain.Agent) (string, string, json.RawMessage, error) {
		seen = a
		return "m2", "be long", changed, nil
	})
	want := agent("ag_1")
	if err != nil || !reflect.DeepEqual(seen, want) {
		t.Fatalf("the callback saw %+v, %v; want %+v", seen, err, want)
	}
	want.Model, want.Instructions = "m2", "be long"
	if !reflect.DeepEqual(got, want) {
		t.Errorf("returned %+v, want %+v", got, want)
	}
	if read, err := s.Agent(ctx, "ag_1"); err != nil || !reflect.DeepEqual(read, want) {
		t.Errorf("stored %+v, %v; want %+v", read, err, want)
	}
	evs := all(t, s)
	last := evs[len(evs)-1]
	if len(evs) != 2 || last.Type != domain.ServerAgentChanged || last.Source != domain.SourceServer || last.Agent != "ag_1" ||
		last.Turn != "" || !last.At.Equal(at) || string(last.Payload) != string(changed) || commits != 1 {
		t.Errorf("records %+v, %d commits", evs, commits)
	}
}

// A nil payload writes nothing and commits nothing; an error from the
// callback comes back as it is, and nothing is written either.
func TestUpdateAgentWithoutAChange(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	commits := 0
	s.AfterCommit(func() { commits++ })
	if got, err := s.UpdateAgent(ctx, t0, "ag_1", set("m2", "x", nil)); err != nil || !reflect.DeepEqual(got, agent("ag_1")) {
		t.Errorf("nil payload: %+v, %v", got, err)
	}
	refused := errors.New("refused")
	if _, err := s.UpdateAgent(ctx, t0, "ag_1", func(domain.Agent) (string, string, json.RawMessage, error) {
		return "m2", "x", json.RawMessage(`{}`), refused
	}); err != refused {
		t.Errorf("callback error: %v", err)
	}
	if a, _ := s.Agent(ctx, "ag_1"); !reflect.DeepEqual(a, agent("ag_1")) || len(all(t, s)) != 1 || commits != 0 {
		t.Errorf("agent %+v, %d records, %d commits", a, len(all(t, s)), commits)
	}
	called := false
	if _, err := s.UpdateAgent(ctx, t0, "ag_nope", func(domain.Agent) (string, string, json.RawMessage, error) {
		called = true
		return "", "", nil, nil
	}); !errors.Is(err, ErrNotFound) || called {
		t.Errorf("unknown agent: %v, called %v", err, called)
	}
}

// A deleted agent is read and handed to the callback, which refuses it
// (internal/api's agent_deleted); the store does not decide that.
func TestUpdateAgentSeesADeletedAgent(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	if _, err := s.db.Exec(`UPDATE agents SET deleted_at = ? WHERE id = 'ag_1'`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	var seen domain.Agent
	s.UpdateAgent(ctx, t0, "ag_1", func(a domain.Agent) (string, string, json.RawMessage, error) {
		seen = a
		return "", "", nil, nil
	})
	if seen.DeletedAt == nil || !seen.DeletedAt.Equal(t0) {
		t.Errorf("the callback saw %+v", seen)
	}
}

// The row and the record are one transaction: when the record cannot be
// written, the row does not change.
func TestUpdateAgentIsOneTransaction(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	for _, bad := range []string{`[]`, `null`, `"x"`, `{`} {
		if _, err := s.UpdateAgent(ctx, t0, "ag_1", set("m2", "be long", json.RawMessage(bad))); err == nil {
			t.Errorf("payload %q: updated", bad)
		}
	}
	if a, _ := s.Agent(ctx, "ag_1"); !reflect.DeepEqual(a, agent("ag_1")) || len(all(t, s)) != 1 {
		t.Errorf("after failed updates: %+v, %d records", a, len(all(t, s)))
	}
}

func TestAgentsSubtreeOfAndAncestry(t *testing.T) {
	s := newStore(t)
	r1 := agent("ag_r1")
	r2 := agent("ag_r2")
	r2.Name = "r2"
	c1 := agent("ag_c1")
	c1.Parent, c1.Name = &r1.ID, "c1"
	g1 := agent("ag_g1")
	g1.Parent, g1.Name = &c1.ID, "g1"
	for i, a := range []domain.Agent{r1, r2, c1, g1} {
		a.CreatedAt = t0.Add(time.Duration(i) * time.Second)
		if err := createAgent(s, a, created); err != nil {
			t.Fatal(err)
		}
	}
	page, end, err := s.Agents(ctx, AgentPage{SubtreeOf: "ag_r1", Limit: 2})
	if err != nil || end || len(page) != 2 || page[0].ID != "ag_r1" || page[1].ID != "ag_c1" {
		t.Fatalf("page1: %+v end=%v err=%v", page, end, err)
	}
	page2, end2, err := s.Agents(ctx, AgentPage{SubtreeOf: "ag_r1", After: page[1].ID, Limit: 2})
	if err != nil || !end2 || len(page2) != 1 || page2[0].ID != "ag_g1" {
		t.Fatalf("page2: %+v end=%v err=%v", page2, end2, err)
	}
	tree, err := s.AgentAncestry(ctx, "ag_g1", "ag_r2")
	if err != nil || !tree.IsDescendant("ag_g1", "ag_r1") || tree.IsDescendant("ag_r2", "ag_r1") {
		t.Fatalf("ancestry err=%v", err)
	}
	if p, ok := tree.Parent("ag_g1"); !ok || p != "ag_c1" {
		t.Fatalf("parent=%q ok=%v", p, ok)
	}
}
