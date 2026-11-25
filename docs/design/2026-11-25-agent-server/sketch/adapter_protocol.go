// Package adapter is the PUBLIC harness plugin protocol, version 1.
// It is the only thing a plugin author has to implement:
//   - the adapter (required): drives the harness CLI, one JSON object per line;
//   - the keeper (only for a harness with a subscription login): keeps the
//     login fresh and prints a short-lived credential.
//
// The protocol is JSON over stdin/stdout, so a plugin can be written in any
// language. These Go types are the reference; the same content ships as
// proto/adapter/SPEC.md and JSON Schema, which is what a plugin depends on.
//
// SKETCH (4th edition): types only.
package adapter

import "encoding/json"

const ProtocolVersion = 1

// ---- Environment the adapter process receives --------------------------------
//
//   FACTORY_AGENT_ID          agent id
//   FACTORY_AGENT_NAME        display name
//   FACTORY_WORKSPACE         persistent working directory; also the cwd
//   FACTORY_SESSION_DIR       persistent directory private to the adapter;
//                             keep one conversation per session_id here
//   FACTORY_BLOB_DIR          write large content here (screenshots, files)
//                             and refer to it; see "Large content" below
//   FACTORY_CREDENTIAL_FILE   only when the manifest has a login block: the file
//                             the runner keeps up to date with the current
//                             short-lived credential (the keeper's output).
//                             Re-read it before each model request.
//   FACTORY_SERVER_URL        for the `factory` CLI in PATH (spawn/run/ask/wait/ls/rm)
//   FACTORY_TOKEN             this agent's own token, scoped to its subtree
//
// Plus the env vars of every granted Secret.
//
// Model and instructions are NOT in the environment. They arrive with every
// turn, so a change made on the server applies to the next turn of a pod that
// is already running.

// ---- Large content -------------------------------------------------------------
//
// Never put image or file bytes into an event. Write the file into
// FACTORY_BLOB_DIR and put this object where the content would go (inside
// "args" or "result"):
//
//	{"blob_file": "shot-0012.png", "media_type": "image/png"}
//
// The runner uploads the file and rewrites the object into a server blob
// reference before the event is stored.

// ---- runner -> adapter --------------------------------------------------------

type Command struct {
	Type   string `json:"type"` // "turn" | "abort"
	TurnID string `json:"turn_id"`

	// "turn" only
	SessionID    string `json:"session_id,omitempty"`
	Input        string `json:"input,omitempty"`
	Model        string `json:"model,omitempty"`        // the agent's model as configured now
	Instructions string `json:"instructions,omitempty"` // the agent's instructions as configured now
}

// ---- adapter -> runner --------------------------------------------------------

// Rules:
//   - emit Ready once, before reading the first command. Ready is a handshake:
//     it is not a record and is not stored;
//   - one turn at a time; every "turn" gets exactly one TurnEnd;
//   - "delta" lines are live-only and may be dropped; every other line of a
//     turn is a durable record;
//   - emit "context" before the first step of a turn (see below); a harness
//     that cannot read its own system prompt sends what it can and leaves the
//     rest empty;
//   - a session_id seen before must continue that conversation, also after a
//     restart of the process (state lives in FACTORY_SESSION_DIR);
//   - report "auth_required" only after re-reading FACTORY_CREDENTIAL_FILE and
//     finding it missing, expired, or rejected by the provider.
//
// The adapter does not timestamp lines. The runner stamps each line when it
// reads it, and that time is stored with the record.
//
// Numbers (decided 2026-11-25, after build step 1 friction):
//   - an integer field is written with digits only (`0`, `17`): no sign, no
//     fraction, no exponent, and at most 9007199254740991 (2^53-1). `1.0` and
//     `1e0` are invalid;
//   - cost_usd is any JSON number that is not negative and fits a double;
//   - the JSON Schema describes shape. It cannot express notation, so it
//     accepts more than this. SPEC.md wins and adapter-test checks SPEC.md.
// Reason: with this rule every reader uses its standard JSON decoder and
// agrees with the checker without a shared number parser. Strict first:
// loosening later is compatible, tightening is not.
type Event struct {
	Type   string `json:"type"`
	TurnID string `json:"turn_id,omitempty"`

	// ready
	Protocol int `json:"protocol,omitempty"`

	// step_start, delta, step_end, tool_start
	Step int `json:"step,omitempty"`

	// delta
	Channel string `json:"channel,omitempty"` // "text" | "reasoning"

	// delta, step_end
	Text      string `json:"text,omitempty"`
	Reasoning string `json:"reasoning,omitempty"` // step_end

	// step_end
	Usage *Usage `json:"usage,omitempty"`

	// tool_start, tool_end
	CallID       string          `json:"call_id,omitempty"`
	ParentCallID string          `json:"parent_call_id,omitempty"` // nested sub-tool
	Name         string          `json:"name,omitempty"`
	Args         json.RawMessage `json:"args,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`

	// context: the full system prompt, tool list and model the next step runs
	// with. Send it at the start of every turn and again whenever any of the
	// three changes mid-turn. Always a full snapshot; the server works out and
	// records what changed.
	SystemPrompt string          `json:"system_prompt,omitempty"`
	Tools        json.RawMessage `json:"tools,omitempty"`
	Model        string          `json:"model,omitempty"` // also on step_end: the model that produced the step

	// note: things that are not steps (kind: "compaction" | "retry")
	Kind   string `json:"kind,omitempty"`
	Detail string `json:"detail,omitempty"`

	// turn_end
	Outcome     string `json:"outcome,omitempty"` // see Outcome* below
	FinalText   string `json:"final_text,omitempty"`
	Error       string `json:"error,omitempty"`
	RetryAfterS int    `json:"retry_after_s,omitempty"` // with "limited"
}

const (
	EvReady     = "ready"
	EvStepStart = "step_start"
	EvDelta     = "delta"
	EvToolStart = "tool_start"
	EvToolEnd   = "tool_end"
	EvStepEnd   = "step_end"
	EvContext   = "context"
	EvNote      = "note"
	EvTurnEnd   = "turn_end"
)

const (
	OutcomeCompleted    = "completed"
	OutcomeAborted      = "aborted"
	OutcomeFailed       = "failed"
	OutcomeLimited      = "limited"       // subscription or rate limit reached
	OutcomeAuthRequired = "auth_required" // credential missing, expired or rejected
)

type Usage struct {
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cache_read,omitempty"`
	CacheWrite int64   `json:"cache_write,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
}

// ---- Keeper (only for a harness with a login block) ------------------------------
//
// The keeper is a long-running command in the login's own pod, the only pod
// that mounts the login files. It prints one KeeperLine to stdout whenever the
// state changes, and in any case before the previous credential has less than
// ten minutes left.
//
// Rules:
//   - Credential is whatever the harness's adapter needs to make model
//     requests for a limited time. The core never looks inside it;
//   - it must NOT contain a refresh token or anything else that outlives
//     ValidUntil. It is handed to pods that run untrusted work;
//   - print "needs_login" when the human has not logged in yet or the login
//     can no longer be refreshed.
type KeeperLine struct {
	Type       string          `json:"type"`                  // "credential" | "needs_login"
	Credential json.RawMessage `json:"credential,omitempty"`  // opaque to the core
	ValidUntil string          `json:"valid_until,omitempty"` // RFC 3339
	Why        string          `json:"why,omitempty"`         // with "needs_login"
}

// ---- Conformance ---------------------------------------------------------------

// Conformance runs a scripted conversation against an adapter command and
// reports every rule it breaks. Shipped as `factory adapter-test -- <cmd>`.
// Plugin authors run it locally; the core runs it against the pi adapter in CI.
func Conformance(adapterCmd []string, env []string) []Violation { panic("not implemented") }

type Violation struct {
	Rule   string
	Detail string
}
