package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

type WatchState string

const (
	WatchIdle       WatchState = "idle"
	WatchChecking   WatchState = "checking"
	WatchEvaluating WatchState = "evaluating"
	WatchTripped    WatchState = "tripped"
	WatchPaused     WatchState = "paused"
)

const (
	DefaultMaxRepeatErrors    = 3
	MinMaxRepeatErrors        = 1
	MaxMaxRepeatErrors        = 10
	MinWatchInterval          = time.Second
	MaxWatchInterval          = 24 * time.Hour
	MaxWatchErrorSummaryBytes = 512
	maxEvalOutputBytes        = 4096
)

const SealedEvalInstructions = "Sealed eval gate. Execute only the requested evaluation command deterministically in your isolated workspace without modifying the target worker workspace or spawning agents. Emit a single final JSON object {\"verdict\":\"pass\"} on success or {\"verdict\":\"fail\",\"error\":\"<concise reason>\"} on failure."

var ErrWatchBusy = errors.New("watch is executing an active check or eval turn")

type Watch struct {
	ID                WatchID
	Agent             AgentID
	CheckPrompt       string
	EvalCommand       string
	EvalHarness       HarnessName
	EvalModel         string
	Interval          time.Duration
	MaxRepeatErrors   int
	State             WatchState
	ActiveTurn        *TurnID
	EvalAgent         *AgentID
	EvalTurn          *TurnID
	LastErrorHash     string
	LastErrorSummary  string
	ConsecutiveErrors int
	TripCount         int
	LastCheckAt       *time.Time
	NextCheckAt       time.Time
	TrippedAt         *time.Time
	EscalationTurn    *TurnID
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type WatchAction string

const (
	WatchNoop       WatchAction = "noop"
	WatchPause      WatchAction = "pause"
	WatchStartCheck WatchAction = "start_check"
	WatchStartEval  WatchAction = "start_eval"
	WatchRecordPass WatchAction = "record_pass"
	WatchRecordFail WatchAction = "record_fail"
	WatchTrip       WatchAction = "trip"
)

type WatchStepInput struct {
	Now              time.Time
	Watch            Watch
	AgentExists      bool
	AgentDeleted     bool
	AgentHasOpenTurn bool
	Parent           *AgentID
	ParentDeleted    bool
	ParentIsOneTask  bool
	ActiveTurn       *Turn
	EvalTurn         *Turn
	NextCheckTurn    TurnID
	NextEvalAgent    AgentID
	NextEvalTurn     TurnID
}

type WatchStepOutput struct {
	Watch            Watch
	Action           WatchAction
	Changed          bool
	CheckPrompt      string
	EvalPrompt       string
	EscalateTo       *AgentID
	EscalationKey    string
	EscalationPrompt string
	ErrorHash        string
	ErrorSummary     string
}

var (
	reEntityID = regexp.MustCompile(`\b(?:tu|pr|se|ag|wa|dv|lg|ap)_[A-Za-z0-9._-]+\b`)
	reRFC3339  = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[tT ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[zZ]|[+-]\d{2}:?\d{2})?\b`)
	reISODate  = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
	reTimeOnly = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
	reUUID     = regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reRunName  = regexp.MustCompile(`\brun-[0-9a-f]{32}\b`)
	reHexAddr  = regexp.MustCompile(`\b0x[0-9a-f]+\b`)
	reTempPath = regexp.MustCompile(`/tmp/[^\s:,;'")\]}]+`)
	reSpace    = regexp.MustCompile(`\s+`)
)

func NormalizeError(raw string) string {
	s := reEntityID.ReplaceAllString(strings.TrimSpace(raw), "<id>")
	s = strings.ToLower(s)
	s = reRFC3339.ReplaceAllString(s, "<ts>")
	s = reISODate.ReplaceAllString(s, "<date>")
	s = reTimeOnly.ReplaceAllString(s, "<time>")
	s = reUUID.ReplaceAllString(s, "<uuid>")
	s = reRunName.ReplaceAllString(s, "<run>")
	s = reHexAddr.ReplaceAllString(s, "<hex>")
	s = reTempPath.ReplaceAllString(s, "<tmp>")
	s = reSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	return truncateUTF8(s, MaxWatchErrorSummaryBytes)
}

func ErrorHash(raw string) string {
	norm := NormalizeError(raw)
	if norm == "" {
		norm = "unknown error"
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func FormatWatchCheckPrompt(w Watch) string {
	return "ZERO-JUDGMENT WATCH CHECK (bounded execution only; do not alter architecture, expand scope, or spawn child agents):\n" + w.CheckPrompt
}

func FormatSealedEvalPrompt(w Watch, workerTurn Turn) string {
	var outcome string
	var body string
	if d, ok := stateValue(workerTurn.State).(Done); ok {
		outcome = string(d.Outcome)
		if d.Error != "" {
			body = d.Error
		} else {
			body = d.FinalText
		}
	}
	body = truncateUTF8(strings.TrimSpace(body), maxEvalOutputBytes)
	return fmt.Sprintf("SEALED EVAL GATE (isolated ephemeral sandbox; run deterministic check):\nCommand: %s\nWorker Turn: %s (outcome: %s)\nWorker Output:\n%s\n\nReturn {\"verdict\":\"pass\"} if the gate passed or {\"verdict\":\"fail\",\"error\":\"<concise reason>\"} if it failed.",
		w.EvalCommand, workerTurn.ID, outcome, body)
}

func FormatEscalationReport(w Watch, errHash, errSummary string) string {
	return fmt.Sprintf("WATCH CIRCUIT BREAKER TRIPPED\nwatch: %s\nworker: %s\nconsecutive_errors: %d/%d\nerror_hash: %s\nerror_summary: %s\neval_command: %s",
		w.ID, w.Agent, w.ConsecutiveErrors, w.MaxRepeatErrors, errHash, errSummary, w.EvalCommand)
}

func ParseEvalVerdict(outcome Outcome, finalText, errText string) (passed bool, errSummary string) {
	if outcome != Completed {
		msg := strings.TrimSpace(errText)
		if msg == "" {
			msg = "eval turn " + string(outcome)
		}
		return false, truncateUTF8(msg, MaxWatchErrorSummaryBytes)
	}
	trimmed := strings.TrimSpace(finalText)
	if verdict, msg, ok := parseVerdictJSON(trimmed); ok {
		if verdict == "pass" {
			return true, ""
		}
		if msg == "" {
			msg = "eval failed"
		}
		return false, truncateUTF8(msg, MaxWatchErrorSummaryBytes)
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if verdict, msg, ok := parseVerdictJSON(line); ok {
			if verdict == "pass" {
				return true, ""
			}
			if msg == "" {
				msg = "eval failed"
			}
			return false, truncateUTF8(msg, MaxWatchErrorSummaryBytes)
		}
	}
	upper := strings.ToUpper(trimmed)
	if strings.Contains(upper, "EVAL_FAIL") {
		for _, line := range lines {
			if strings.Contains(strings.ToUpper(line), "EVAL_FAIL") {
				return false, truncateUTF8(strings.TrimSpace(line), MaxWatchErrorSummaryBytes)
			}
		}
		return false, "eval failed"
	}
	if strings.Contains(upper, "EVAL_PASS") {
		return true, ""
	}
	return false, "missing deterministic eval pass verdict"
}

func parseVerdictJSON(s string) (verdict, errText string, ok bool) {
	if !strings.HasPrefix(s, "{") {
		return "", "", false
	}
	var obj struct {
		Verdict string `json:"verdict"`
		Error   string `json:"error"`
	}
	if json.Unmarshal([]byte(s), &obj) != nil {
		return "", "", false
	}
	switch strings.ToLower(strings.TrimSpace(obj.Verdict)) {
	case "pass":
		return "pass", "", true
	case "fail":
		return "fail", strings.TrimSpace(obj.Error), true
	default:
		return "", "", false
	}
}

func StepWatch(in WatchStepInput) WatchStepOutput {
	w := in.Watch
	now := in.Now.UTC()
	out := WatchStepOutput{Watch: w, Action: WatchNoop}

	if !in.AgentExists || in.AgentDeleted {
		if w.State == WatchPaused && w.ActiveTurn == nil && w.EvalAgent == nil && w.EvalTurn == nil && w.TrippedAt == nil {
			return out
		}
		w.State = WatchPaused
		w.ActiveTurn = nil
		w.EvalAgent = nil
		w.EvalTurn = nil
		w.TrippedAt = nil
		w.UpdatedAt = now
		out.Watch = w
		out.Action = WatchPause
		out.Changed = true
		return out
	}

	switch w.State {
	case WatchPaused, WatchTripped:
		return out

	case WatchIdle:
		if now.Before(w.NextCheckAt) || in.AgentHasOpenTurn {
			return out
		}
		turnID := in.NextCheckTurn
		w.State = WatchChecking
		w.ActiveTurn = &turnID
		w.EvalAgent = nil
		w.EvalTurn = nil
		w.TrippedAt = nil
		w.LastCheckAt = &now
		w.UpdatedAt = now
		out.Watch = w
		out.Action = WatchStartCheck
		out.Changed = true
		out.CheckPrompt = FormatWatchCheckPrompt(w)
		return out

	case WatchChecking:
		if in.ActiveTurn == nil {
			return failWatchStep(in, "active check turn missing")
		}
		done, ok := stateValue(in.ActiveTurn.State).(Done)
		if !ok {
			return out
		}
		if done.Outcome != Completed {
			msg := strings.TrimSpace(done.Error)
			if msg == "" {
				msg = "check turn " + string(done.Outcome)
			}
			return failWatchStep(in, msg)
		}
		evalAgent := in.NextEvalAgent
		evalTurn := in.NextEvalTurn
		w.State = WatchEvaluating
		w.ActiveTurn = nil
		w.EvalAgent = &evalAgent
		w.EvalTurn = &evalTurn
		w.UpdatedAt = now
		out.Watch = w
		out.Action = WatchStartEval
		out.Changed = true
		out.EvalPrompt = FormatSealedEvalPrompt(w, *in.ActiveTurn)
		return out

	case WatchEvaluating:
		if in.EvalTurn == nil {
			return failWatchStep(in, "eval turn missing")
		}
		done, ok := stateValue(in.EvalTurn.State).(Done)
		if !ok {
			return out
		}
		passed, errSummary := ParseEvalVerdict(done.Outcome, done.FinalText, done.Error)
		if !passed {
			return failWatchStep(in, errSummary)
		}
		w.State = WatchIdle
		w.ActiveTurn = nil
		w.EvalAgent = nil
		w.EvalTurn = nil
		w.LastErrorHash = ""
		w.LastErrorSummary = ""
		w.ConsecutiveErrors = 0
		w.TrippedAt = nil
		w.NextCheckAt = now.Add(w.Interval)
		w.UpdatedAt = now
		out.Watch = w
		out.Action = WatchRecordPass
		out.Changed = true
		return out
	}

	return out
}

func failWatchStep(in WatchStepInput, rawErr string) WatchStepOutput {
	w := in.Watch
	now := in.Now.UTC()
	summary := strings.TrimSpace(rawErr)
	if summary == "" {
		summary = "unknown error"
	}
	summary = truncateUTF8(summary, MaxWatchErrorSummaryBytes)
	errHash := ErrorHash(summary)

	if errHash == w.LastErrorHash {
		w.ConsecutiveErrors++
	} else {
		w.LastErrorHash = errHash
		w.ConsecutiveErrors = 1
	}
	w.LastErrorSummary = summary
	w.ActiveTurn = nil
	w.EvalAgent = nil
	w.EvalTurn = nil
	w.UpdatedAt = now

	threshold := w.MaxRepeatErrors
	if threshold < MinMaxRepeatErrors {
		threshold = DefaultMaxRepeatErrors
	}

	out := WatchStepOutput{
		Changed:      true,
		ErrorHash:    errHash,
		ErrorSummary: summary,
	}
	if w.ConsecutiveErrors >= threshold {
		w.State = WatchTripped
		w.TripCount++
		w.TrippedAt = &now
		out.Action = WatchTrip
		if in.Parent != nil && !in.ParentDeleted && !in.ParentIsOneTask {
			pid := *in.Parent
			out.EscalateTo = &pid
			out.EscalationKey = fmt.Sprintf("watch-trip-%s-%d", w.ID, w.TripCount)
			out.EscalationPrompt = FormatEscalationReport(w, errHash, summary)
		}
	} else {
		w.State = WatchIdle
		w.TrippedAt = nil
		w.NextCheckAt = now.Add(w.Interval)
		out.Action = WatchRecordFail
	}
	out.Watch = w
	return out
}

func ResetWatch(w Watch, now time.Time) (Watch, error) {
	if w.State == WatchChecking || w.State == WatchEvaluating {
		return w, ErrWatchBusy
	}
	t := now.UTC()
	w.State = WatchIdle
	w.ActiveTurn = nil
	w.EvalAgent = nil
	w.EvalTurn = nil
	w.LastErrorHash = ""
	w.LastErrorSummary = ""
	w.ConsecutiveErrors = 0
	w.TrippedAt = nil
	w.NextCheckAt = t
	w.UpdatedAt = t
	return w, nil
}

func PauseWatch(w Watch, now time.Time) (Watch, error) {
	if w.State == WatchChecking || w.State == WatchEvaluating {
		return w, ErrWatchBusy
	}
	if w.State == WatchPaused {
		return w, nil
	}
	t := now.UTC()
	w.State = WatchPaused
	w.ActiveTurn = nil
	w.EvalAgent = nil
	w.EvalTurn = nil
	w.TrippedAt = nil
	w.UpdatedAt = t
	return w, nil
}
