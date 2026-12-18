package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestWatchHTTPValidationAndAuthz(t *testing.T) {
	f := newFixture(t)
	_, devTok, by := f.first(t, "laptop")
	c := f.serve(t)

	l3, err := f.svc.Spawn(ctx, by, domain.SpawnRequest{
		Name: "l3", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn},
		Spawn: &domain.SpawnPolicy{Disposable: domain.Freely, Standing: domain.Freely},
	})
	if err != nil {
		t.Fatal(err)
	}
	l4, err := f.svc.Spawn(ctx, by, domain.SpawnRequest{
		Parent: &l3.ID, Name: "l4", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.OnDemand},
	})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := f.svc.Spawn(ctx, by, domain.SpawnRequest{
		Name: "peer", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.OnDemand},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, l3Tok, err := f.svc.NewPodRun(ctx, l3.ID, "pi:1")
	if err != nil {
		t.Fatal(err)
	}
	_, l4Tok, err := f.svc.NewPodRun(ctx, l4.ID, "pi:1")
	if err != nil {
		t.Fatal(err)
	}
	_, peerTok, err := f.svc.NewPodRun(ctx, peer.ID, "pi:1")
	if err != nil {
		t.Fatal(err)
	}

	// Reject unknown fields and invalid numbers on create.
	failure(t, c.do("POST", "/api/v1/watches", `{"agent":"`+string(l4.ID)+`","check_prompt":"p","eval_command":"go test","interval_s":10,"extra":1}`, bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("POST", "/api/v1/watches", `{"agent":"`+string(l4.ID)+`","check_prompt":"p","eval_command":"go test","interval_s":0}`, bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("POST", "/api/v1/watches", `{"agent":"`+string(l4.ID)+`","check_prompt":"p","eval_command":"go test","interval_s":10.5}`, bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("POST", "/api/v1/watches", `{"agent":"`+string(l4.ID)+`","check_prompt":"p","eval_command":"go test","interval_s":10,"eval_harness":"unknown"}`, bearer(devTok)...), http.StatusConflict, wire.ErrRefused)

	// L4 cannot create a watch on itself; peer cannot create for L4; L3 ancestor CAN create for L4.
	reqBody := `{"agent":"` + string(l4.ID) + `","check_prompt":"fix tests","eval_command":"go test ./...","interval_s":15}`
	failure(t, c.do("POST", "/api/v1/watches", reqBody, bearer(l4Tok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("POST", "/api/v1/watches", reqBody, bearer(peerTok)...), http.StatusForbidden, wire.ErrForbidden)

	var created wire.Watch
	read(t, c.do("POST", "/api/v1/watches", reqBody, bearer(l3Tok)...), http.StatusCreated, &created)
	if created.Agent != string(l4.ID) || created.EvalHarness != "pi" || created.EvalModel != "m" || created.MaxRepeatErrors != 3 || created.State != wire.WatchIdle {
		t.Fatalf("created watch = %+v", created)
	}

	// L4 can GET its own watch and list it; peer gets 403/empty.
	var got wire.Watch
	read(t, c.do("GET", "/api/v1/watches/"+created.ID, "", bearer(l4Tok)...), http.StatusOK, &got)
	if got.ID != created.ID {
		t.Fatalf("got=%+v want %s", got, created.ID)
	}
	failure(t, c.do("GET", "/api/v1/watches/"+created.ID, "", bearer(peerTok)...), http.StatusForbidden, wire.ErrForbidden)

	var peerList wire.WatchList
	read(t, c.do("GET", "/api/v1/watches", "", bearer(peerTok)...), http.StatusOK, &peerList)
	if len(peerList.Watches) != 0 {
		t.Fatalf("peer saw watches: %+v", peerList.Watches)
	}

	// L4 cannot pause/reset its own watch (ActManage required); human/L3 can.
	failure(t, c.do("POST", "/api/v1/watches/"+created.ID+"/pause", "", bearer(l4Tok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("POST", "/api/v1/watches/"+created.ID+"/reset", "", bearer(l4Tok)...), http.StatusForbidden, wire.ErrForbidden)

	var paused wire.Watch
	read(t, c.do("POST", "/api/v1/watches/"+created.ID+"/pause", "", bearer(l3Tok)...), http.StatusOK, &paused)
	if paused.State != wire.WatchPaused {
		t.Fatalf("paused = %+v", paused)
	}

	var reset wire.Watch
	read(t, c.do("POST", "/api/v1/watches/"+created.ID+"/reset", "", bearer(devTok)...), http.StatusOK, &reset)
	if reset.State != wire.WatchIdle {
		t.Fatalf("reset = %+v", reset)
	}
}

func TestWatchEndToEndTripAndEscalation(t *testing.T) {
	f := newFixture(t)
	_, _, by := f.first(t, "laptop")
	c := f.serve(t)
	l3, err := f.svc.Spawn(ctx, by, domain.SpawnRequest{Name: "l3", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn}})
	if err != nil {
		t.Fatal(err)
	}
	l4, err := f.svc.Spawn(ctx, by, domain.SpawnRequest{Parent: &l3.ID, Name: "l4", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.OnDemand}})
	if err != nil {
		t.Fatal(err)
	}

	w, err := f.svc.CreateWatch(ctx, by, wire.CreateWatchRequest{
		Agent:       string(l4.ID),
		CheckPrompt: "run unit tests",
		EvalCommand: "go test ./...",
		IntervalS:   5,
	})
	if err != nil {
		t.Fatal(err)
	}

	for attempt := 1; attempt <= 3; attempt++ {
		if err := f.svc.TickWatches(ctx); err != nil {
			t.Fatal(err)
		}
		cur, err := f.svc.GetWatch(ctx, by, w.ID)
		if err != nil || cur.State != domain.WatchChecking || cur.ActiveTurn == nil {
			t.Fatalf("attempt %d expected checking, got %+v err=%v", attempt, cur, err)
		}
		// Busy watch refuses pause/reset with 409 refused watch_busy.
		_, tok, _ := f.first(t, "other")
		e := failure(t, c.do("POST", "/api/v1/watches/"+string(w.ID)+"/pause", "", bearer(tok)...), http.StatusConflict, wire.ErrRefused)
		if e.Reason != "watch_busy" {
			t.Fatalf("busy pause reason = %q", e.Reason)
		}

		// Simulate L4 check turn running and completing.
		f.clk.add(time.Second)
		runID, _, err := f.svc.NewPodRun(ctx, l4.ID, "pi:1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.Schedule(ctx, f.clk.now(), func(s domain.Snapshot) domain.Plan {
			return domain.Plan{Dispatch: []domain.TurnID{*cur.ActiveTurn}}
		}); err != nil {
			t.Fatal(err)
		}
		completeTurn(t, f, l4.ID, runID, *cur.ActiveTurn, "ok")
		if err := f.svc.EndPodRun(ctx, runID, "", "idle"); err != nil {
			t.Fatal(err)
		}

		// TickWatches spawns isolated root OneTask eval agent.
		if err := f.svc.TickWatches(ctx); err != nil {
			t.Fatal(err)
		}
		cur, err = f.svc.GetWatch(ctx, by, w.ID)
		if err != nil || cur.State != domain.WatchEvaluating || cur.EvalAgent == nil || cur.EvalTurn == nil {
			t.Fatalf("attempt %d expected evaluating, got %+v err=%v", attempt, cur, err)
		}
		evalRunID, _, err := f.svc.NewPodRun(ctx, *cur.EvalAgent, "pi:1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.Schedule(ctx, f.clk.now(), func(s domain.Snapshot) domain.Plan {
			return domain.Plan{Dispatch: []domain.TurnID{*cur.EvalTurn}}
		}); err != nil {
			t.Fatal(err)
		}
		completeTurn(t, f, *cur.EvalAgent, evalRunID, *cur.EvalTurn, `{"verdict":"fail","error":"exit status 2 at /tmp/run-x/file.go"}`)

		// Schedule deletes finished OneTask agent and TickWatches advances watch.
		if err := f.svc.EndPodRun(ctx, evalRunID, "", "agent_done"); err != nil {
			t.Fatal(err)
		}
		plan, err := f.st.Schedule(ctx, f.clk.now(), func(s domain.Snapshot) domain.Plan {
			for k := range s.Pods {
				p := s.Pods[k]
				p.Connected = true
				s.Pods[k] = p
			}
			s.Limits = f.svc.rules.Limits
			return domain.Schedule(s)
		})
		if err != nil || len(plan.DeleteDone) == 0 {
			t.Fatalf("expected DeleteDone, plan=%+v err=%v", plan, err)
		}
		if err := f.svc.TickWatches(ctx); err != nil {
			t.Fatal(err)
		}
		f.clk.add(6 * time.Second)
	}

	tripped, err := f.svc.GetWatch(ctx, by, w.ID)
	if err != nil || tripped.State != domain.WatchTripped || tripped.ConsecutiveErrors != 3 || tripped.EscalationTurn == nil {
		t.Fatalf("expected tripped watch with escalation turn: %+v err=%v", tripped, err)
	}
	esc, err := f.svc.Turn(ctx, by, *tripped.EscalationTurn)
	if err != nil || esc.Agent != l3.ID || !esc.Async || esc.From != domain.AgentPrincipal(l4.ID) {
		t.Fatalf("escalation turn mismatch: %+v err=%v", esc, err)
	}
}

func completeTurn(t *testing.T, f *fixture, ag domain.AgentID, run domain.PodRunID, tu domain.TurnID, text string) {
	t.Helper()
	line, err := json.Marshal(map[string]any{
		"type":       "turn_end",
		"turn_id":    string(tu),
		"outcome":    "completed",
		"final_text": text,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AppendAdapterEvents(ctx, ag, run, []domain.Event{{
		Agent: ag, Turn: tu, Source: domain.SourceAdapter, PodRun: run, Seq: 1, At: f.clk.now(), Type: "turn_end", Payload: line,
	}}); err != nil {
		t.Fatal(err)
	}
}
