package domain

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeErrorAndErrorHash(t *testing.T) {
	a := "FAIL at 2026-12-18T10:15:30.123456Z in /tmp/build-991/pkg_test.go (tu_abc123 run-0123456789abcdef0123456789abcdef 0x7fff12ab)   uuid=123e4567-e89b-12d3-a456-426614174000"
	b := "fail at 2026-12-19T22:01:02Z in /tmp/other-tmp-dir/file.txt (tu_zzz999 run-fedcba9876543210fedcba9876543210 0xdeadbeef) uuid=abcdef01-2345-6789-abcd-ef0123456789"
	na, nb := NormalizeError(a), NormalizeError(b)
	if strings.Contains(na, "pkg_test.go") || strings.Contains(nb, "file.txt") {
		t.Fatalf("normalized kept temp path tail: %q / %q", na, nb)
	}
	if na != nb {
		t.Fatalf("normalized mismatch:\n  a=%q\n  b=%q", na, nb)
	}
	if ErrorHash(a) != ErrorHash(b) {
		t.Fatalf("hashes differ for identical normalized error")
	}
	c := "fail with compile error on another package"
	if ErrorHash(a) == ErrorHash(c) {
		t.Fatalf("distinct errors hashed identically")
	}
	if ErrorHash("") != ErrorHash("   \n\t ") {
		t.Fatalf("empty error hash mismatch")
	}
}

func TestParseEvalVerdict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outcome   Outcome
		finalText string
		errText   string
		wantPass  bool
		wantErr   string
	}{
		{"json pass", Completed, `{"verdict":"pass"}`, "", true, ""},
		{"json pass multiline", Completed, "running go test\nok\n{\"verdict\":\"pass\"}\n", "", true, ""},
		{"json fail", Completed, `{"verdict":"fail","error":"exit status 2"}`, "", false, "exit status 2"},
		{"marker pass", Completed, "all checks good\nEVAL_PASS\n", "", true, ""},
		{"marker fail precedence", Completed, "EVAL_PASS\nEVAL_FAIL: test broken", "", false, "EVAL_FAIL: test broken"},
		{"ambiguous fail closed", Completed, "looks fine maybe", "", false, "missing deterministic eval pass verdict"},
		{"failed outcome", Failed, `{"verdict":"pass"}`, "process killed", false, "process killed"},
		{"aborted outcome", Aborted, "", "", false, "eval turn aborted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass, summary := ParseEvalVerdict(tc.outcome, tc.finalText, tc.errText)
			if pass != tc.wantPass {
				t.Fatalf("pass=%v, want %v (summary=%q)", pass, tc.wantPass, summary)
			}
			if tc.wantErr != "" && summary != tc.wantErr {
				t.Fatalf("summary=%q, want %q", summary, tc.wantErr)
			}
		})
	}
}

func TestStepWatchCircuitBreakerAndRecovery(t *testing.T) {
	parent := AgentID("ag_l3")
	w := Watch{
		ID:              "wa_1",
		Agent:           "ag_l4",
		CheckPrompt:     "run tests",
		EvalCommand:     "go test ./...",
		EvalHarness:     "pi",
		EvalModel:       "m-eval",
		Interval:        30 * time.Second,
		MaxRepeatErrors: DefaultMaxRepeatErrors,
		State:           WatchIdle,
		NextCheckAt:     t0,
	}

	// Busy worker skips check.
	busyOut := StepWatch(WatchStepInput{
		Now: t0, Watch: w, AgentExists: true, AgentHasOpenTurn: true,
		Parent: &parent, NextCheckTurn: "tu_c1",
	})
	if busyOut.Action != WatchNoop || busyOut.Changed {
		t.Fatalf("busy worker should noop, got %+v", busyOut)
	}

	// Before interval skips check.
	earlyOut := StepWatch(WatchStepInput{
		Now: t0.Add(-time.Second), Watch: w, AgentExists: true,
		Parent: &parent, NextCheckTurn: "tu_c1",
	})
	if earlyOut.Action != WatchNoop || earlyOut.Changed {
		t.Fatalf("early tick should noop, got %+v", earlyOut)
	}

	now := t0
	var lastEscalationKey string
	for attempt := 1; attempt <= 3; attempt++ {
		startOut := StepWatch(WatchStepInput{
			Now: now, Watch: w, AgentExists: true, Parent: &parent,
			NextCheckTurn: TurnID("tu_chk_" + string(rune('0'+attempt))),
		})
		if startOut.Action != WatchStartCheck || startOut.Watch.State != WatchChecking {
			t.Fatalf("attempt %d start check: %+v", attempt, startOut)
		}
		if !strings.Contains(startOut.CheckPrompt, "ZERO-JUDGMENT WATCH CHECK") {
			t.Fatalf("missing zero-judgment framing: %q", startOut.CheckPrompt)
		}
		w = startOut.Watch

		chkTurn := Turn{
			ID:    *w.ActiveTurn,
			Agent: w.Agent,
			State: Done{Outcome: Completed, FinalText: "edited", EndedAt: now.Add(time.Second)},
		}
		evalOut := StepWatch(WatchStepInput{
			Now: now.Add(time.Second), Watch: w, AgentExists: true, Parent: &parent,
			ActiveTurn:    &chkTurn,
			NextEvalAgent: AgentID("ag_eval_" + string(rune('0'+attempt))),
			NextEvalTurn:  TurnID("tu_eval_" + string(rune('0'+attempt))),
		})
		if evalOut.Action != WatchStartEval || evalOut.Watch.State != WatchEvaluating {
			t.Fatalf("attempt %d start eval: %+v", attempt, evalOut)
		}
		if !strings.Contains(evalOut.EvalPrompt, w.EvalCommand) {
			t.Fatalf("eval prompt missing command: %q", evalOut.EvalPrompt)
		}
		w = evalOut.Watch

		evalTurn := Turn{
			ID:    *w.EvalTurn,
			Agent: *w.EvalAgent,
			State: Done{
				Outcome:   Completed,
				FinalText: `{"verdict":"fail","error":"exit 1 at 2026-12-18T00:00:0` + string(rune('0'+attempt)) + `Z in /tmp/dir` + string(rune('0'+attempt)) + `/a.go"}`,
				EndedAt:   now.Add(2 * time.Second),
			},
		}
		resOut := StepWatch(WatchStepInput{
			Now: now.Add(2 * time.Second), Watch: w, AgentExists: true, Parent: &parent,
			EvalTurn: &evalTurn,
		})
		w = resOut.Watch
		if attempt < 3 {
			if resOut.Action != WatchRecordFail || w.State != WatchIdle || w.ConsecutiveErrors != attempt {
				t.Fatalf("attempt %d fail outcome: %+v", attempt, resOut)
			}
		} else {
			if resOut.Action != WatchTrip || w.State != WatchTripped || w.ConsecutiveErrors != 3 || w.TripCount != 1 {
				t.Fatalf("attempt 3 should trip, got %+v", resOut)
			}
			if resOut.EscalateTo == nil || *resOut.EscalateTo != parent || resOut.EscalationKey == "" {
				t.Fatalf("missing escalation on trip: %+v", resOut)
			}
			lastEscalationKey = resOut.EscalationKey
		}
		now = w.NextCheckAt
	}

	// Tripped watch does not execute anything further.
	trippedOut := StepWatch(WatchStepInput{Now: now.Add(time.Hour), Watch: w, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_nope"})
	if trippedOut.Action != WatchNoop || trippedOut.Changed {
		t.Fatalf("tripped watch acted: %+v", trippedOut)
	}

	// Checking/Evaluating refuses Reset and Pause.
	busyCheck := w
	busyCheck.State = WatchChecking
	if _, err := ResetWatch(busyCheck, now); err == nil {
		t.Fatal("ResetWatch allowed while checking")
	}
	if _, err := PauseWatch(busyCheck, now); err == nil {
		t.Fatal("PauseWatch allowed while checking")
	}

	// Reset and pass clears streak and resets next check.
	resetW, err := ResetWatch(w, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ResetWatch: %v", err)
	}
	if resetW.State != WatchIdle || resetW.ConsecutiveErrors != 0 || resetW.LastErrorHash != "" || resetW.TrippedAt != nil {
		t.Fatalf("reset state invalid: %+v", resetW)
	}

	// Different error resets consecutive streak to 1 instead of tripping immediately,
	// and second trip gets a monotonic new EscalationKey.
	resetW.LastErrorHash = ErrorHash("err alpha")
	resetW.ConsecutiveErrors = 2
	out := StepWatch(WatchStepInput{Now: resetW.NextCheckAt, Watch: resetW, AgentExists: true, Parent: &parent, NextCheckTurn: "tu_chk_b"})
	resetW = out.Watch
	chkFail := Turn{ID: *resetW.ActiveTurn, Agent: resetW.Agent, State: Done{Outcome: Failed, Error: "err beta"}}
	diffOut := StepWatch(WatchStepInput{Now: now.Add(2 * time.Minute), Watch: resetW, AgentExists: true, Parent: &parent, ActiveTurn: &chkFail})
	if diffOut.Action != WatchRecordFail || diffOut.Watch.ConsecutiveErrors != 1 {
		t.Fatalf("distinct error should reset streak to 1: %+v", diffOut)
	}

	// Deleted agent pauses active watch cleanly.
	delOut := StepWatch(WatchStepInput{Now: now.Add(3 * time.Minute), Watch: diffOut.Watch, AgentExists: true, AgentDeleted: true})
	if delOut.Action != WatchPause || delOut.Watch.State != WatchPaused || delOut.Watch.ActiveTurn != nil {
		t.Fatalf("deleted agent pause: %+v", delOut)
	}
	if lastEscalationKey == "watch-trip-wa_1-2" {
		t.Fatal("unexpected key collision")
	}
}
