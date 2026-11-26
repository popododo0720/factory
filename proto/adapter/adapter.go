// Package adapter is the PUBLIC harness plugin protocol, version 1.
//
// It is the only thing a plugin author has to implement:
//   - the adapter (required): drives the harness CLI, one JSON object per line
//     over stdin/stdout;
//   - the keeper (only for a harness with a subscription login): keeps the
//     login fresh and prints a short-lived credential.
//
// The protocol is JSON, so a plugin can be written in any language. SPEC.md
// and the JSON Schema files in schema/ are what a plugin depends on; these Go
// types are the reference for the same content. Conformance checks an adapter
// against the rules and ships as `factory adapter-test -- <cmd>`.
//
// This package imports only the standard library.
package adapter

import "encoding/json"

// ProtocolVersion is the version an adapter announces in its ready line.
const ProtocolVersion = 1

// MaxInt is the largest integer an event may carry, 2^53-1, so that every
// JSON reader holds it exactly. Integers are written as plain digits.
const MaxInt = 1<<53 - 1

// MaxIDLen is the longest turn_id or session_id, in bytes. With the
// characters ValidID allows, bytes, code points and UTF-16 units agree, and
// an id stays below the usual 255-byte file name limit with room for a suffix.
const MaxIDLen = 128

// ValidID reports whether s is a valid turn_id or session_id (SPEC.md
// section 3): 1 to MaxIDLen ASCII letters, digits, '.', '_' or '-', the
// first a letter or digit. The runner sends only such ids. An id has no path
// separator, but it may still be a reserved name or differ from another only
// in case (SPEC.md section 3).
func ValidID(s string) bool {
	if len(s) == 0 || len(s) > MaxIDLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && (i == 0 || c != '.' && c != '_' && c != '-') {
			return false
		}
	}
	return true
}

// Environment the adapter process receives. See SPEC.md.
const (
	EnvAgentID        = "FACTORY_AGENT_ID"
	EnvAgentName      = "FACTORY_AGENT_NAME"
	EnvWorkspace      = "FACTORY_WORKSPACE"
	EnvSessionDir     = "FACTORY_SESSION_DIR"
	EnvBlobDir        = "FACTORY_BLOB_DIR"
	EnvCredentialFile = "FACTORY_CREDENTIAL_FILE"
	EnvServerURL      = "FACTORY_SERVER_URL"
	EnvToken          = "FACTORY_TOKEN"
)

// ---- runner -> adapter --------------------------------------------------------

// Command is one line the runner writes to the adapter's stdin.
type Command struct {
	Type   string `json:"type"`    // CmdTurn | CmdAbort
	TurnID string `json:"turn_id"` // an id: ValidID

	// turn only
	SessionID    string `json:"session_id,omitempty"` // an id: ValidID
	Input        string `json:"input,omitempty"`
	Model        string `json:"model,omitempty"`        // the agent's model as configured now; never empty in a turn
	Instructions string `json:"instructions,omitempty"` // the agent's instructions as configured now
}

const (
	CmdTurn  = "turn"
	CmdAbort = "abort"
)

// ---- adapter -> runner --------------------------------------------------------

// Event is one line the adapter writes to stdout. Which fields a type may
// carry is listed in SPEC.md and schema/event.schema.json. Integers on the
// wire are plain digits, so json.Unmarshal into Event is the reference
// decoder.
//
// The adapter does not timestamp lines. The runner stamps each line when it
// reads it, and that time is stored with the record.
type Event struct {
	Type   string `json:"type"`
	TurnID string `json:"turn_id,omitempty"`

	// ready
	Protocol int64 `json:"protocol,omitempty"`

	// step_start, delta, step_end, tool_start
	Step int64 `json:"step,omitempty"`

	// delta
	Channel string `json:"channel,omitempty"` // ChannelText | ChannelReasoning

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
	// with. Always a full snapshot; the server works out what changed.
	SystemPrompt string          `json:"system_prompt,omitempty"`
	Tools        json.RawMessage `json:"tools,omitempty"`
	Model        string          `json:"model,omitempty"` // also on step_end: the model that produced the step

	// note: things that are not steps
	Kind   string `json:"kind,omitempty"` // NoteCompaction | NoteRetry
	Detail string `json:"detail,omitempty"`

	// turn_end
	Outcome     string `json:"outcome,omitempty"` // Outcome*
	FinalText   string `json:"final_text,omitempty"`
	Error       string `json:"error,omitempty"`
	RetryAfterS int64  `json:"retry_after_s,omitempty"` // with OutcomeLimited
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
	ChannelText      = "text"
	ChannelReasoning = "reasoning"
)

const (
	NoteCompaction = "compaction"
	NoteRetry      = "retry"
)

const (
	OutcomeCompleted    = "completed"
	OutcomeAborted      = "aborted"
	OutcomeFailed       = "failed"
	OutcomeLimited      = "limited"       // subscription or rate limit reached
	OutcomeAuthRequired = "auth_required" // credential missing, expired or rejected
)

// Usage is the token use of one step.
type Usage struct {
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cache_read,omitempty"`
	CacheWrite int64   `json:"cache_write,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
}

// BlobFile is what an adapter puts inside "args" or "result" instead of large
// content. Only an object with exactly these two keys is a blob reference;
// any other object is ordinary data. The file lives in FACTORY_BLOB_DIR; the runner uploads it and
// rewrites the object into a server reference before the event is stored.
type BlobFile struct {
	BlobFile  string `json:"blob_file"`
	MediaType string `json:"media_type"`
}

// MaxBlobBytes is the largest file a blob reference may name (SPEC.md
// section 5). The server refuses a larger upload.
const MaxBlobBytes = 64 << 20

// ---- Keeper (only for a harness with a login block) ------------------------------

// KeeperLine is one line a keeper prints to stdout. See SPEC.md.
type KeeperLine struct {
	Type       string          `json:"type"`                  // KeeperCredential | KeeperNeedsLogin
	Credential json.RawMessage `json:"credential,omitempty"`  // opaque to the core
	ValidUntil string          `json:"valid_until,omitempty"` // RFC 3339
	Why        string          `json:"why,omitempty"`         // with KeeperNeedsLogin
}

const (
	KeeperCredential = "credential"
	KeeperNeedsLogin = "needs_login"
)
