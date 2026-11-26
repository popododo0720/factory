package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	wire "github.com/popododo0720/factory/proto/api"
)

func (r *recorder) StartPodRun(ctx context.Context, agent domain.AgentID, run domain.PodRunID, th []byte, now time.Time, p json.RawMessage) error {
	r.keep([]byte(agent), []byte(run), th, p)
	return r.Store.StartPodRun(ctx, agent, run, th, now, p)
}

func (r *recorder) PodRunByTokenHash(ctx context.Context, th []byte) (domain.AgentID, domain.PodRunID, error) {
	r.keep(th)
	return r.Store.PodRunByTokenHash(ctx, th)
}

func (f *fixture) agent(t *testing.T, id domain.AgentID) {
	t.Helper()
	a := domain.Agent{ID: id, Name: "lead", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn},
		Spawn: domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never}, CreatedAt: t0}
	if _, err := f.st.Spawn(ctx, t0, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: a}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A pod token is the agent on the API and (agent, run) on the runner port,
// for as long as its run is live and the agent exists.
func TestPodToken(t *testing.T) {
	f := newFixture(t)
	f.agent(t, "ag_lead")
	run, token, err := f.svc.NewPodRun(ctx, "ag_lead", "")
	if err != nil || len(run) < 4 || run[:3] != "pr_" || len(token) < 43 {
		t.Fatalf("run %q token %q: %v", run, token, err)
	}
	if p, err := f.svc.Authenticate(ctx, token); err != nil || p != domain.AgentPrincipal("ag_lead") {
		t.Errorf("authenticate: %+v, %v", p, err)
	}
	if a, r, err := f.svc.PodOf(ctx, token); err != nil || a != "ag_lead" || r != run {
		t.Errorf("pod of: %q %q %v", a, r, err)
	}
	evs := f.records(t)
	last := evs[len(evs)-1]
	var got wire.PodStartedPayload
	if json.Unmarshal(last.Payload, &got); last.Type != wire.RecordPodStarted || last.Agent != "ag_lead" || !last.At.Equal(t0) ||
		got != (wire.PodStartedPayload{PodRun: string(run), Harness: "pi"}) || bytes.Contains(last.Payload, []byte(token)) {
		t.Errorf("record %+v %s", last, last.Payload)
	}

	// One live run per agent: a second start waits for the first to end.
	if _, _, err := f.svc.NewPodRun(ctx, "ag_lead", ""); !errors.Is(err, store.ErrRunLive) {
		t.Errorf("second run: %v", err)
	}
	// A device token is no pod token.
	_, devToken, _ := f.first(t, "laptop")
	if _, _, err := f.svc.PodOf(ctx, devToken); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("device token on the runner port: %v", err)
	}
	for _, bad := range []string{"", "nope", token + "x"} {
		if _, _, err := f.svc.PodOf(ctx, bad); code(t, err) != wire.ErrUnauthenticated {
			t.Errorf("pod of %q: %v", bad, err)
		}
	}

	// Ended: refused on both ports.
	if err := f.st.EndPodRun(ctx, run, t0.Add(time.Minute), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Authenticate(ctx, token); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("ended run, api: %v", err)
	}
	if _, _, err := f.svc.PodOf(ctx, token); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("ended run, runner port: %v", err)
	}
	run2, token2, err := f.svc.NewPodRun(ctx, "ag_lead", "factory/pi:1")
	if err != nil || run2 == run || token2 == token {
		t.Fatalf("new run %q: %v", run2, err)
	}
	if _, _, err := f.svc.NewPodRun(ctx, "ag_nope", ""); code(t, err) != wire.ErrNotFound {
		t.Errorf("unknown agent: %v", err)
	}
}

func TestPodTokenOfADeletedAgent(t *testing.T) {
	f := newFixture(t)
	f.agent(t, "ag_1")
	_, token, _ := f.svc.NewPodRun(ctx, "ag_1", "")
	deleteAgent(t, f.path, "ag_1")
	if _, err := f.svc.Authenticate(ctx, token); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("api: %v", err)
	}
	if _, _, err := f.svc.PodOf(ctx, token); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("runner port: %v", err)
	}
	if _, _, err := f.svc.NewPodRun(ctx, "ag_1", ""); code(t, err) != wire.ErrNotFound {
		t.Errorf("new run: %v", err)
	}
}

// An agent is not the human: the human's calls refuse its token.
func TestPodTokenOverHTTP(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	f.agent(t, "ag_1")
	_, token, _ := f.svc.NewPodRun(ctx, "ag_1", "")
	failure(t, c.do("GET", "/api/v1/devices", "", bearer(token)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("POST", "/api/v1/pairings", "", bearer(token)...), http.StatusForbidden, wire.ErrForbidden)
}

// The pod token reaches the store and the disk only as its hash.
func TestOnlyThePodTokenHashIsStored(t *testing.T) {
	f := newFixture(t)
	f.agent(t, "ag_1")
	run, token, _ := f.svc.NewPodRun(ctx, "ag_1", "")
	f.svc.Authenticate(ctx, token)
	f.svc.PodOf(ctx, token)
	f.st.EndPodRun(ctx, run, t0, json.RawMessage(`{}`))
	h := hashOf(token)
	sawHash := false
	for _, a := range f.st.args {
		if bytes.Contains(a, []byte(token)) {
			t.Errorf("the store was given %q, which holds the token", a)
		}
		sawHash = sawHash || bytes.Equal(a, h)
	}
	if !sawHash {
		t.Error("the store never saw the token's hash")
	}
	f.st.Close()
	files, _ := filepath.Glob(f.path + "*")
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(token)) {
			t.Errorf("%s holds the token", filepath.Base(file))
		}
	}
}

// deleteAgent marks the agent deleted by SQL, on a second connection: the
// store has no delete yet.
func deleteAgent(t *testing.T, path string, id domain.AgentID) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = ?`, string(id)); err != nil {
		t.Fatal(err)
	}
}

// zeros is a random source that always gives the same bytes, so a device
// token and a pod token come from the same random output.
type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// The kind of a token is in the token: even from the same random bytes, a
// device token is no pod token and a pod token is no device token.
func TestTokenKindsNeverMeet(t *testing.T) {
	f := newFixture(t)
	f.svc = New(f.st, testRules, f.clk.now, zeros{})
	f.agent(t, "ag_1")
	_, devToken, _ := f.first(t, "laptop")
	_, podToken, err := f.svc.NewPodRun(ctx, "ag_1", "")
	if err != nil {
		t.Fatal(err)
	}
	if podToken != podTokenPrefix+devToken || bytes.Equal(hashOf(podToken), hashOf(devToken)) {
		t.Fatalf("device %q, pod %q: not the same random output", devToken, podToken)
	}
	if p, err := f.svc.Authenticate(ctx, devToken); err != nil || !p.IsUser() {
		t.Errorf("device token: %+v %v", p, err)
	}
	if p, err := f.svc.Authenticate(ctx, podToken); err != nil || p != domain.AgentPrincipal("ag_1") {
		t.Errorf("pod token: %+v %v", p, err)
	}
	if _, _, err := f.svc.PodOf(ctx, devToken); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("device token on the runner port: %v", err)
	}
	// A pod token's hash put in the devices table is still read as a pod
	// token, and a device token's hash in pod_runs as a device token: each
	// kind is looked up in its own table only.
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO devices (id, name, token_hash, created_at, last_seen) VALUES ('dv_x', 'x', ?, 1, 1)`, hashOf(podTokenPrefix+"forged")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Authenticate(ctx, podTokenPrefix+"forged"); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("pod-shaped token found in devices: %v", err)
	}
	if _, err := db.Exec(`UPDATE pod_runs SET ended_at = 1`); err != nil { // room for a live run
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('pr_y', 'ag_1', ?, 1)`, hashOf("forged")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.PodOf(ctx, "forged"); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("device-shaped token found in pod_runs, runner port: %v", err)
	}
	if _, err := f.svc.Authenticate(ctx, "forged"); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("device-shaped token found in pod_runs, api: %v", err)
	}
}

// EndPodRun ends the run with a pod_stopped saying why; again, nothing; an
// unknown run is not found. With a turn that is not running, nothing.
func TestEndPodRun(t *testing.T) {
	f := newFixture(t)
	f.agent(t, "ag_lead")
	run, token, err := f.svc.NewPodRun(ctx, "ag_lead", "")
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.records(t))
	if err := f.svc.EndPodRun(ctx, run, "tu_none", "abort_grace"); err != nil || len(f.records(t)) != before {
		t.Errorf("for a turn that is not running: %v", err)
	}
	if _, _, err := f.svc.PodOf(ctx, token); err != nil {
		t.Errorf("for a turn that is not running, the token: %v", err)
	}
	if err := f.svc.EndPodRun(ctx, run, "", "crashed"); err != nil {
		t.Fatal(err)
	}
	evs := f.records(t)
	last := evs[len(evs)-1]
	var got wire.PodStoppedPayload
	if json.Unmarshal(last.Payload, &got); last.Type != wire.RecordPodStopped || last.Agent != "ag_lead" || !last.At.Equal(t0) ||
		got != (wire.PodStoppedPayload{PodRun: string(run), Reason: "crashed"}) {
		t.Errorf("record %+v %s", last, last.Payload)
	}
	if _, _, err := f.svc.PodOf(ctx, token); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("ended run's token: %v", err)
	}
	if err := f.svc.EndPodRun(ctx, run, "", "crashed"); err != nil || len(f.records(t)) != len(evs) {
		t.Errorf("again: %v", err)
	}
	if err := f.svc.EndPodRun(ctx, "pr_nope", "", "crashed"); code(t, err) != wire.ErrNotFound {
		t.Errorf("unknown run: %v", err)
	}
}
