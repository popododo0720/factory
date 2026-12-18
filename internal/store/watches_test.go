package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestWatchStoreLifecycleAndDeleteDone(t *testing.T) {
	s := newStore(t)
	l3 := plain("ag_l3", "l3")
	l4 := plain("ag_l4", "l4")
	l4.Parent = &l3.ID
	other := plain("ag_other", "other")
	for _, a := range []domain.Agent{l3, l4, other} {
		if err := createAgent(s, a, created); err != nil {
			t.Fatal(err)
		}
	}

	w, err := s.CreateWatch(ctx, t0, domain.Watch{
		ID:              "wa_1",
		Agent:           "ag_l4",
		CheckPrompt:     "run pkg checks",
		EvalCommand:     "go test ./pkg/...",
		EvalHarness:     "pi",
		EvalModel:       "m-eval",
		Interval:        10 * time.Second,
		MaxRepeatErrors: 3,
		State:           domain.WatchIdle,
		NextCheckAt:     t0,
	}, func(target domain.Agent, tree domain.Tree) (json.RawMessage, error) {
		if target.ID != "ag_l4" || !tree.IsDescendant("ag_l4", "ag_l3") {
			t.Fatalf("unexpected target/tree: %+v", target)
		}
		return towire.JSON(wire.WatchCreatedPayload{By: towire.Principal(domain.UserPrincipal("dv_1"))})
	})
	if err != nil {
		t.Fatal(err)
	}
	wOther, err := s.CreateWatch(ctx, t0, domain.Watch{
		ID:              "wa_other",
		Agent:           "ag_other",
		CheckPrompt:     "other",
		EvalCommand:     "true",
		EvalHarness:     "pi",
		EvalModel:       "m-eval",
		Interval:        10 * time.Second,
		MaxRepeatErrors: 3,
		State:           domain.WatchPaused,
		NextCheckAt:     t0,
	}, func(domain.Agent, domain.Tree) (json.RawMessage, error) {
		return towire.JSON(wire.WatchCreatedPayload{By: towire.Principal(domain.UserPrincipal("dv_1"))})
	})
	if err != nil {
		t.Fatal(err)
	}

	allWatches, err := s.Watches(ctx, "")
	if err != nil || len(allWatches) != 2 {
		t.Fatalf("Watches() = %d, err=%v", len(allWatches), err)
	}
	subWatches, err := s.Watches(ctx, "ag_l3")
	if err != nil || len(subWatches) != 1 || subWatches[0].ID != w.ID {
		t.Fatalf("Watches(ag_l3) = %+v, err=%v", subWatches, err)
	}
	active, err := s.ActiveWatchIDs(ctx)
	if err != nil || len(active) != 1 || active[0] != w.ID || wOther.ID == active[0] {
		t.Fatalf("ActiveWatchIDs = %v, err=%v", active, err)
	}

	// Query plans for hot watch/turn checks must use indexes.
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"active watches":  {qActiveWatches, nil},
		"agent open turn": {qAgentOpenTurns, []any{"ag_l4"}},
	} {
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+q.sql, q.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			rows.Scan(&id, &parent, &unused, &detail)
			plan = append(plan, detail)
		}
		rows.Close()
		p := strings.Join(plan, "; ")
		if len(plan) == 0 || strings.Contains(p, "SCAN ") || strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%s plan bad: %s", name, p)
		}
	}

	now := t0
	reg := map[domain.HarnessName]bool{"pi": true}
	var lastEvalAgent domain.AgentID
	for attempt := 1; attempt <= 3; attempt++ {
		chkID := domain.TurnID("tu_chk_" + string(rune('0'+attempt)))
		evAgID := domain.AgentID("ag_eval_" + string(rune('0'+attempt)))
		evTuID := domain.TurnID("tu_eval_" + string(rune('0'+attempt)))
		w, act, err := s.AdvanceWatch(ctx, now, w.ID, WatchMint{
			CheckTurn:    chkID,
			CheckSession: domain.SessionID("se_chk_" + string(rune('0'+attempt))),
		}, reg, nil)
		if err != nil || act != domain.WatchStartCheck || w.ActiveTurn == nil || *w.ActiveTurn != chkID {
			t.Fatalf("attempt %d start check: act=%s w=%+v err=%v", attempt, act, w, err)
		}

		// Finish check turn -> triggers isolated root OneTask eval agent.
		chkTurn, err := s.Turn(ctx, chkID)
		if err != nil || !chkTurn.Async || !chkTurn.From.IsSystem() {
			t.Fatalf("check turn %+v, err=%v", chkTurn, err)
		}
		if _, err := s.db.Exec(`UPDATE turns SET state = 'done', wait_reason = NULL, outcome = 'completed', final_text = 'fixed', error = '', ended_at = ? WHERE id = ?`, nanos(now.Add(time.Second)), string(chkID)); err != nil {
			t.Fatal(err)
		}
		w, act, err = s.AdvanceWatch(ctx, now.Add(time.Second), w.ID, WatchMint{
			EvalAgent:   evAgID,
			EvalTurn:    evTuID,
			EvalSession: domain.SessionID("se_ev_" + string(rune('0'+attempt))),
		}, reg, nil)
		if err != nil || act != domain.WatchStartEval || w.EvalAgent == nil || *w.EvalAgent != evAgID {
			t.Fatalf("attempt %d start eval: act=%s w=%+v err=%v", attempt, act, w, err)
		}
		evalAg, err := s.Agent(ctx, evAgID)
		if err != nil || evalAg.Parent != nil {
			t.Fatalf("eval agent must be isolated root: %+v err=%v", evalAg, err)
		}
		if _, ok := evalAg.Lifetime.(domain.OneTask); !ok {
			t.Fatalf("eval agent lifetime = %T, want OneTask", evalAg.Lifetime)
		}
		lastEvalAgent = evAgID

		// Finish eval turn with identical normalized error -> on 3rd attempt trips & escalates.
		errPayload := `{"verdict":"fail","error":"exit status 1 at /tmp/tmp-` + string(rune('a'+attempt)) + `/x.go"}`
		if _, err := s.db.Exec(`UPDATE turns SET state = 'done', wait_reason = NULL, outcome = 'completed', final_text = ?, error = '', ended_at = ? WHERE id = ?`, errPayload, nanos(now.Add(2*time.Second)), string(evTuID)); err != nil {
			t.Fatal(err)
		}

		// Schedule must detect finished OneTask agent and DeleteDone it cleanly.
		plan, err := s.Schedule(ctx, now.Add(2*time.Second), real)
		if err != nil {
			t.Fatalf("schedule DeleteDone: %v", err)
		}
		var deletedEval bool
		for _, id := range plan.DeleteDone {
			if id == evAgID {
				deletedEval = true
			}
		}
		if !deletedEval {
			t.Fatalf("expected %s in plan.DeleteDone, got %v", evAgID, plan.DeleteDone)
		}
		deletedAg, err := s.Agent(ctx, evAgID)
		if err != nil || deletedAg.DeletedAt == nil {
			t.Fatalf("eval agent %s should be marked deleted after DeleteDone: %+v", evAgID, deletedAg)
		}

		w, act, err = s.AdvanceWatch(ctx, now.Add(2*time.Second), w.ID, WatchMint{
			EscTurn:    "tu_esc_1",
			EscSession: "se_esc_1",
		}, reg, nil)
		if err != nil {
			t.Fatalf("attempt %d finish eval: %v", attempt, err)
		}
		if attempt < 3 && (act != domain.WatchRecordFail || w.ConsecutiveErrors != attempt) {
			t.Fatalf("attempt %d fail: act=%s w=%+v", attempt, act, w)
		}
		if attempt == 3 {
			if act != domain.WatchTrip || w.State != domain.WatchTripped || w.EscalationTurn == nil || *w.EscalationTurn != "tu_esc_1" {
				t.Fatalf("attempt 3 trip: act=%s w=%+v", act, w)
			}
			escTurn, err := s.Turn(ctx, *w.EscalationTurn)
			if err != nil || escTurn.Agent != "ag_l3" || !escTurn.Async || escTurn.From != domain.AgentPrincipal("ag_l4") {
				t.Fatalf("escalation turn: %+v err=%v", escTurn, err)
			}
		}
		now = w.NextCheckAt
	}
	if lastEvalAgent == "" {
		t.Fatal("missing eval agent")
	}

	// Reset and pause updates.
	if _, err := s.UpdateWatch(ctx, now.Add(time.Minute), w.ID, func(w domain.Watch, _ domain.Agent, _ domain.Tree) (domain.Watch, string, json.RawMessage, error) {
		nw, err := domain.ResetWatch(w, now.Add(time.Minute))
		if err != nil {
			return w, "", nil, err
		}
		p, err := towire.JSON(wire.WatchStatePayload{By: towire.Principal(domain.UserPrincipal("dv_1")), Watch: string(nw.ID), State: string(nw.State)})
		return nw, domain.ServerWatchReset, p, err
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Watch(ctx, w.ID)
	if err != nil || got.State != domain.WatchIdle || got.ConsecutiveErrors != 0 || got.LastErrorHash != "" {
		t.Fatalf("after reset: %+v err=%v", got, err)
	}
}
