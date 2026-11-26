package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Single-line rules: one line on its own, without the turn around it.
// schema/event.schema.json says the same; schema_test.go checks that both
// accept and reject the same lines.

type fieldKind int

const (
	kString   fieldKind = iota // any string
	kID                        // non-empty string
	kTurnID                    // a turn_id: ValidID
	kStep                      // integer >= 1
	kUint                      // integer >= 0
	kBool                      // boolean
	kArray                     // array
	kJSON                      // any JSON value
	kChannel                   // ChannelText | ChannelReasoning
	kNoteKind                  // NoteCompaction | NoteRetry
	kOutcome                   // Outcome*
	kUsage                     // Usage object
	kNumber                    // number >= 0 that fits in a double
)

// eventFields lists, per type, every field the type may carry. "type" is
// implied.
var eventFields = map[string]map[string]fieldKind{
	EvReady:     {"protocol": kUint},
	EvStepStart: {"turn_id": kTurnID, "step": kStep},
	EvDelta:     {"turn_id": kTurnID, "step": kStep, "channel": kChannel, "text": kID},
	EvToolStart: {"turn_id": kTurnID, "step": kStep, "call_id": kID, "parent_call_id": kID, "name": kID, "args": kJSON},
	EvToolEnd:   {"turn_id": kTurnID, "call_id": kID, "result": kJSON, "is_error": kBool},
	EvStepEnd:   {"turn_id": kTurnID, "step": kStep, "text": kString, "reasoning": kString, "usage": kUsage, "model": kString},
	EvContext:   {"turn_id": kTurnID, "system_prompt": kString, "tools": kArray, "model": kID},
	EvNote:      {"turn_id": kTurnID, "kind": kNoteKind, "detail": kString},
	EvTurnEnd:   {"turn_id": kTurnID, "outcome": kOutcome, "final_text": kString, "error": kString, "retry_after_s": kUint},
}

// eventRequired lists the fields each type must carry.
var eventRequired = map[string][]string{
	EvReady:     {"protocol"},
	EvStepStart: {"turn_id", "step"},
	EvDelta:     {"turn_id", "step", "channel", "text"},
	EvToolStart: {"turn_id", "step", "call_id", "name"},
	EvToolEnd:   {"turn_id", "call_id"},
	EvStepEnd:   {"turn_id", "step"},
	EvContext:   {"turn_id", "model"},
	EvNote:      {"turn_id", "kind"},
	EvTurnEnd:   {"turn_id", "outcome"},
}

var usageFields = map[string]fieldKind{"input": kUint, "output": kUint, "cache_read": kUint, "cache_write": kUint, "cost_usd": kNumber}

// plainInt is how SPEC.md writes integers: digits only, no sign, decimal
// point or exponent.
var plainInt = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

var enums = map[fieldKind][]string{
	kChannel:  {ChannelText, ChannelReasoning},
	kNoteKind: {NoteCompaction, NoteRetry},
	kOutcome:  {OutcomeCompleted, OutcomeAborted, OutcomeFailed, OutcomeLimited, OutcomeAuthRequired},
}

// parseLine checks one stdout line (without its newline) against the
// single-line rules. It returns the event when the line can be followed as
// one (it may still have broken a rule: see vs), and readable=false when it
// cannot be read as an event at all.
func parseLine(raw []byte) (ev Event, readable bool, vs []Violation) {
	add := func(rule, format string, a ...any) {
		vs = append(vs, Violation{Rule: rule, Detail: fmt.Sprintf(format, a...)})
	}
	raw = bytes.Trim(raw, " \t\r") // JSON whitespace around the object is fine
	var fields map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) || json.Unmarshal(raw, &fields) != nil {
		add(RuleLineJSON, "not one JSON object per line: %s", clip(string(raw)))
		return Event{}, false, vs
	}
	// encoding/json reads both quietly: bad bytes as U+FFFD, a key twice as
	// its last value. Two readers of the line could then see two lines.
	if !utf8.Valid(raw) {
		add(RuleLineJSON, "line is not valid UTF-8: %s", clip(strings.ToValidUTF8(string(raw), "\uFFFD")))
		return Event{}, false, vs
	}
	if k := twiceKey(raw); k != "" {
		add(RuleLineJSON, "key %q twice in one line: %s", k, clip(string(raw)))
		return Event{}, false, vs
	}
	var typ string
	if t, has := fields["type"]; !has || json.Unmarshal(t, &typ) != nil || typ == "" {
		add(RuleEventType, "line has no string \"type\": %s", clip(string(raw)))
		return Event{}, false, vs
	}
	allowed, known := eventFields[typ]
	if !known {
		add(RuleEventType, "unknown type %q", typ)
		return Event{}, false, vs
	}
	readable = true
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if name == "type" {
			continue
		}
		kind, has := allowed[name]
		if !has {
			add(RuleEventFields, "%s: field %q is not part of a %s line", typ, name, typ)
			continue
		}
		if msg := checkValue(kind, fields[name]); msg != "" {
			add(RuleEventFields, "%s: field %q %s", typ, name, msg)
			readable = false
		}
	}
	for _, name := range eventRequired[typ] {
		if _, has := fields[name]; !has {
			add(RuleEventFields, "%s: required field %q is missing", typ, name)
		}
	}
	if !readable {
		return Event{}, false, vs
	}
	if err := json.Unmarshal(raw, &ev); err != nil { // cannot fail after checkValue; kept as a guard
		add(RuleEventFields, "%s: %v", typ, err)
		return Event{}, false, vs
	}
	switch typ {
	case EvReady:
		if _, has := fields["protocol"]; has && ev.Protocol != ProtocolVersion {
			add(RuleReadyProtocol, "ready announces protocol %d, want %d", ev.Protocol, ProtocolVersion)
		}
	case EvTurnEnd:
		if ev.Outcome == OutcomeFailed && ev.Error == "" {
			add(RuleTurnOutcome, "%s: outcome failed without an error", ev.TurnID)
		}
		if _, has := fields["retry_after_s"]; has && ev.Outcome != OutcomeLimited {
			add(RuleTurnOutcome, "%s: retry_after_s is only for outcome %q, got %q", ev.TurnID, OutcomeLimited, ev.Outcome)
		}
	}
	return ev, true, vs
}

// CheckLine checks one stdout line, without its newline, against every rule
// that needs no other line (SPEC.md sections 2 and 4): no violation means the
// line is valid on its own, and ev is what it says. Nested JSON in args and
// result is not looked into. The runner checks each line with it before the
// line gets a seq.
func CheckLine(raw []byte) (ev Event, vs []Violation) {
	if len(raw) > MaxLineBytes {
		return Event{}, []Violation{{Rule: RuleLineJSON, Detail: fmt.Sprintf("line longer than %d bytes: %s", MaxLineBytes, clip(string(raw[:200])))}}
	}
	ev, _, vs = parseLine(raw)
	if len(vs) > 0 {
		return Event{}, vs
	}
	return ev, nil
}

// twiceKey returns a key that the object raw (valid JSON) names twice at its
// top level, or "".
func twiceKey(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.Token() // {
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		k, _ := tok.(string)
		if seen[k] {
			return k
		}
		seen[k] = true
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return ""
		}
	}
	return ""
}

// checkValue returns why v is not a valid value of kind k, or "".
func checkValue(k fieldKind, v json.RawMessage) string {
	v = bytes.TrimSpace(v)
	if k != kJSON && string(v) == "null" {
		return "is null"
	}
	switch k {
	case kString, kID, kTurnID, kChannel, kNoteKind, kOutcome:
		var s string
		if json.Unmarshal(v, &s) != nil {
			return "is not a string: " + clip(string(v))
		}
		if k == kID && s == "" {
			return "is empty"
		}
		if k == kTurnID && !ValidID(s) {
			return fmt.Sprintf("is not a valid id (1 to %d of A-Z a-z 0-9 . _ -, first a letter or digit): %q", MaxIDLen, clip(s))
		}
		if e := enums[k]; e != nil && !slices.Contains(e, s) {
			return fmt.Sprintf("is %q, want one of %v", s, e)
		}
	case kStep, kUint:
		if !plainInt.Match(v) {
			return "must be written as an integer like 1, got " + clip(string(v))
		}
		n, err := strconv.ParseUint(string(v), 10, 64)
		if err != nil || n > MaxInt {
			return fmt.Sprintf("is above %d: %s", uint64(MaxInt), clip(string(v)))
		}
		if k == kStep && n < 1 {
			return "is 0; steps count from 1"
		}
	case kNumber:
		var f float64
		if err := json.Unmarshal(v, &f); err != nil {
			return "is not a number that fits in a double: " + clip(string(v))
		}
		// -1e-500 reads as -0: look at the literal, not only the value.
		// -0 itself is zero and fine.
		mant, _, _ := strings.Cut(strings.ToLower(string(v)), "e")
		if f < 0 || strings.HasPrefix(mant, "-") && strings.ContainsAny(mant, "123456789") {
			return "is negative: " + clip(string(v))
		}
	case kBool:
		if string(v) != "true" && string(v) != "false" {
			return "is not a boolean: " + clip(string(v))
		}
	case kArray:
		var a []json.RawMessage
		if json.Unmarshal(v, &a) != nil {
			return "is not an array: " + clip(string(v))
		}
	case kUsage:
		var u map[string]json.RawMessage
		if json.Unmarshal(v, &u) != nil {
			return "is not an object: " + clip(string(v))
		}
		for _, name := range slices.Sorted(maps.Keys(u)) {
			sub, has := usageFields[name]
			if !has {
				return fmt.Sprintf("has unknown field %q", name)
			}
			if msg := checkValue(sub, u[name]); msg != "" {
				return name + " " + msg
			}
		}
		for _, name := range []string{"input", "output"} {
			if _, has := u[name]; !has {
				return fmt.Sprintf("has no %q", name)
			}
		}
	}
	return ""
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
