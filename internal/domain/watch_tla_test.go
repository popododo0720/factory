package domain

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func mapErrorHashToTLA(errHash string) string {
	switch errHash {
	case "":
		return ""
	case ErrorHash("err alpha"):
		return "h1"
	default:
		return "h2"
	}
}

func emitWatchTrace(t *testing.T, f *os.File, action string, w Watch, workerBusy bool, escalations int) {
	t.Helper()
	if f == nil {
		return
	}
	state := map[string]any{
		"state":             string(w.State),
		"workerBusy":        workerBusy,
		"evalActive":        w.State == WatchEvaluating,
		"lastHash":          mapErrorHashToTLA(w.LastErrorHash),
		"streak":            w.ConsecutiveErrors,
		"tripCount":         w.TripCount,
		"escalations":       escalations,
		"workerCanReadEval": false,
	}
	row := map[string]any{"state": state}
	if action != "" {
		row["action"] = action
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

func TestWatchCircuitBreakerTraceConformance(t *testing.T) {
	var tf *os.File
	if p := os.Getenv("TLA_WATCH_TRACE_OUT"); p != "" {
		var err error
		tf, err = os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer tf.Close()
	}

	parent := AgentID("ag_l3")
	w := Watch{
		ID:              "wa_trace",
		Agent:           "ag_l4",
		CheckPrompt:     "run checks",
		EvalCommand:     "go test ./...",
		EvalHarness:     "pi",
		EvalModel:       "m-eval",
		Interval:        10 * time.Second,
		MaxRepeatErrors: 3,
		State:           WatchIdle,
		NextCheckAt:     t0,
	}
	now := t0
	escalations := 0
	emitWatchTrace(t, tf, "", w, false, escalations)

	// External worker turn blocks start, then finishes.
	out := StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, AgentHasOpenTurn: true, Parent: &parent, NextCheckTurn: "tu_skip"})
	if out.Action != WatchNoop {
		t.Fatalf("expected noop while busy: %+v", out)
	}
	emitWatchTrace(t, tf, "ExternalTurnStart", w, true, escalations)
	emitWatchTrace(t, tf, "ExternalTurnEnd", w, false, escalations)

	// 1. Check -> Eval fail h1 (streak=1)
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_c1"})
	w = out.Watch
	emitWatchTrace(t, tf, "StartCheck", w, true, escalations)

	tC1 := Turn{ID: *w.ActiveTurn, Agent: w.Agent, State: Done{Outcome: Completed, FinalText: "ok", EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, ActiveTurn: &tC1, NextEvalAgent: "ag_e1", NextEvalTurn: "tu_e1"})
	w = out.Watch
	emitWatchTrace(t, tf, "CheckComplete", w, false, escalations)

	tE1 := Turn{ID: *w.EvalTurn, Agent: *w.EvalAgent, State: Done{Outcome: Completed, FinalText: `{"verdict":"fail","error":"err alpha"}`, EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, EvalTurn: &tE1})
	w = out.Watch
	emitWatchTrace(t, tf, "EvalFail", w, false, escalations)

	// 2. Check -> Eval fail h2 resets streak to 1
	now = w.NextCheckAt
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_c2"})
	w = out.Watch
	emitWatchTrace(t, tf, "StartCheck", w, true, escalations)

	tC2 := Turn{ID: *w.ActiveTurn, Agent: w.Agent, State: Done{Outcome: Completed, FinalText: "ok", EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, ActiveTurn: &tC2, NextEvalAgent: "ag_e2", NextEvalTurn: "tu_e2"})
	w = out.Watch
	emitWatchTrace(t, tf, "CheckComplete", w, false, escalations)

	tE2 := Turn{ID: *w.EvalTurn, Agent: *w.EvalAgent, State: Done{Outcome: Completed, FinalText: `{"verdict":"fail","error":"err beta"}`, EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, EvalTurn: &tE2})
	w = out.Watch
	emitWatchTrace(t, tf, "EvalFail", w, false, escalations)

	// 3. Check -> EvalPass clears streak to 0
	now = w.NextCheckAt
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_c3"})
	w = out.Watch
	emitWatchTrace(t, tf, "StartCheck", w, true, escalations)

	tC3 := Turn{ID: *w.ActiveTurn, Agent: w.Agent, State: Done{Outcome: Completed, FinalText: "ok", EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, ActiveTurn: &tC3, NextEvalAgent: "ag_e3", NextEvalTurn: "tu_e3"})
	w = out.Watch
	emitWatchTrace(t, tf, "CheckComplete", w, false, escalations)

	tE3 := Turn{ID: *w.EvalTurn, Agent: *w.EvalAgent, State: Done{Outcome: Completed, FinalText: `{"verdict":"pass"}`, EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, EvalTurn: &tE3})
	w = out.Watch
	emitWatchTrace(t, tf, "EvalPass", w, false, escalations)

	// 4. Three consecutive h1 failures -> CheckFail x2 then EvalFail trip -> Escalation!
	now = w.NextCheckAt
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_c4"})
	w = out.Watch
	emitWatchTrace(t, tf, "StartCheck", w, true, escalations)
	tC4 := Turn{ID: *w.ActiveTurn, Agent: w.Agent, State: Done{Outcome: Failed, Error: "err alpha", EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, ActiveTurn: &tC4})
	w = out.Watch
	emitWatchTrace(t, tf, "CheckFail", w, false, escalations)

	now = w.NextCheckAt
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_c5"})
	w = out.Watch
	emitWatchTrace(t, tf, "StartCheck", w, true, escalations)
	tC5 := Turn{ID: *w.ActiveTurn, Agent: w.Agent, State: Done{Outcome: Failed, Error: "err alpha", EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, ActiveTurn: &tC5})
	w = out.Watch
	emitWatchTrace(t, tf, "CheckFail", w, false, escalations)

	now = w.NextCheckAt
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_c6"})
	w = out.Watch
	emitWatchTrace(t, tf, "StartCheck", w, true, escalations)
	tC6 := Turn{ID: *w.ActiveTurn, Agent: w.Agent, State: Done{Outcome: Completed, FinalText: "ok", EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, ActiveTurn: &tC6, NextEvalAgent: "ag_e6", NextEvalTurn: "tu_e6"})
	w = out.Watch
	emitWatchTrace(t, tf, "CheckComplete", w, false, escalations)
	tE6 := Turn{ID: *w.EvalTurn, Agent: *w.EvalAgent, State: Done{Outcome: Completed, FinalText: `{"verdict":"fail","error":"err alpha"}`, EndedAt: now}}
	out = StepWatch(WatchStepInput{Now: now, Watch: w, AgentExists: true, Parent: &parent, EvalTurn: &tE6})
	w = out.Watch
	if out.Action != WatchTrip || out.EscalateTo == nil {
		t.Fatalf("expected trip on 3rd consecutive err alpha: %+v", out)
	}
	escalations++
	emitWatchTrace(t, tf, "EvalFail", w, false, escalations)

	// 5. Pause then Reset
	w, err := PauseWatch(w, now)
	if err != nil {
		t.Fatalf("PauseWatch: %v", err)
	}
	emitWatchTrace(t, tf, "Pause", w, false, escalations)
	w, err = ResetWatch(w, now)
	if err != nil {
		t.Fatalf("ResetWatch: %v", err)
	}
	emitWatchTrace(t, tf, "Reset", w, false, escalations)
}
