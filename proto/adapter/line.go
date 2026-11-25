package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

// Single-line rules: one line on its own, without the turn around it.
// schema/event.schema.json says the same; schema_test.go checks that both
// accept and reject the same lines.

type fieldKind int

const (
	kString   fieldKind = iota // any string
	kID                        // non-empty string
	kStep                      // integer >= 1
	kInt                       // integer
	kUint                      // integer >= 0
	kBool                      // boolean
	kArray                     // array
	kJSON                      // any JSON value
	kChannel                   // ChannelText | ChannelReasoning
	kNoteKind                  // NoteCompaction | NoteRetry
	kOutcome                   // Outcome*
	kUsage                     // Usage object
	kNumber                    // number >= 0
)

// eventFields lists, per type, every field the type may carry. "type" is
// implied.
var eventFields = map[string]map[string]fieldKind{
	EvReady:     {"protocol": kInt},
	EvStepStart: {"turn_id": kID, "step": kStep},
	EvDelta:     {"turn_id": kID, "step": kStep, "channel": kChannel, "text": kID},
	EvToolStart: {"turn_id": kID, "step": kStep, "call_id": kID, "parent_call_id": kID, "name": kID, "args": kJSON},
	EvToolEnd:   {"turn_id": kID, "call_id": kID, "result": kJSON, "is_error": kBool},
	EvStepEnd:   {"turn_id": kID, "step": kStep, "text": kString, "reasoning": kString, "usage": kUsage, "model": kString},
	EvContext:   {"turn_id": kID, "system_prompt": kString, "tools": kArray, "model": kID},
	EvNote:      {"turn_id": kID, "kind": kNoteKind, "detail": kString},
	EvTurnEnd:   {"turn_id": kID, "outcome": kOutcome, "final_text": kString, "error": kString, "retry_after_s": kUint},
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
	// JSON integers may be written 1.0 or 1e0; rewrite them for the Go types.
	for name, kind := range allowed {
		if v, has := fields[name]; has && (kind == kStep || kind == kInt || kind == kUint) {
			n, _ := intValue(v)
			fields[name] = json.RawMessage(strconv.FormatInt(n, 10))
		}
	}
	if u, has := fields["usage"]; has {
		var m map[string]json.RawMessage
		json.Unmarshal(u, &m)
		for name, v := range m {
			if usageFields[name] == kUint {
				n, _ := intValue(v)
				m[name] = json.RawMessage(strconv.FormatInt(n, 10))
			}
		}
		fields["usage"], _ = json.Marshal(m)
	}
	norm, _ := json.Marshal(fields)
	if err := json.Unmarshal(norm, &ev); err != nil { // cannot fail after checkValue; kept as a guard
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

// checkValue returns why v is not a valid value of kind k, or "".
func checkValue(k fieldKind, v json.RawMessage) string {
	v = bytes.TrimSpace(v)
	if k != kJSON && string(v) == "null" {
		return "is null"
	}
	switch k {
	case kString, kID, kChannel, kNoteKind, kOutcome:
		var s string
		if json.Unmarshal(v, &s) != nil {
			return "is not a string: " + clip(string(v))
		}
		if k == kID && s == "" {
			return "is empty"
		}
		if e := enums[k]; e != nil && !slices.Contains(e, s) {
			return fmt.Sprintf("is %q, want one of %v", s, e)
		}
	case kStep, kInt, kUint:
		n, msg := intValue(v)
		if msg != "" {
			return msg
		}
		if (k == kStep && n < 1) || (k == kUint && n < 0) {
			return fmt.Sprintf("is %d, too small", n)
		}
	case kNumber:
		if _, msg := numberValue(v); msg != "" {
			return msg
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

// intValue reads a JSON integer the way JSON Schema does: any number with
// no fractional part (1, 1.0, 1e0) that fits in an int64. The literal is
// read exactly; nothing is rounded before the check.
func intValue(v json.RawMessage) (int64, string) {
	r, msg := exactNumber(v)
	switch {
	case msg != "":
		return 0, msg
	case r == nil: // magnitude beyond 1e1000 or below 1e-1000, not zero
		return 0, "is not an integer in the 64-bit range: " + clip(string(v))
	case !r.IsInt():
		return 0, "is not an integer: " + clip(string(v))
	case !r.Num().IsInt64():
		return 0, "is outside the 64-bit integer range: " + clip(string(v))
	}
	return r.Num().Int64(), ""
}

// numberValue reads a JSON number >= 0 that fits in a float64.
func numberValue(v json.RawMessage) (float64, string) {
	lit := strings.TrimSpace(string(v))
	r, msg := exactNumber(v)
	switch {
	case msg != "":
		return 0, msg
	case r == nil && strings.HasPrefix(lit, "-"):
		return 0, "is negative: " + clip(lit)
	case r == nil && !hugeExp(lit):
		return 0, "" // positive and below 1e-1000: 0 as a float64
	case r == nil:
		return 0, "is outside the float64 range: " + clip(lit)
	case r.Sign() < 0:
		return 0, "is negative: " + clip(lit)
	}
	if r.Cmp(maxFloat) > 0 {
		return 0, "is outside the float64 range: " + clip(lit)
	}
	f, _ := r.Float64()
	return f, ""
}

var maxFloat = new(big.Rat).SetFloat64(math.MaxFloat64)

// maxExp bounds the exponents read exactly, so a literal like 1e999999999
// cannot make the checker allocate without bound.
const maxExp = 1000

// exactNumber parses a JSON number literal exactly. It returns nil (and no
// message) for a non-zero number whose exponent is beyond ±maxExp.
func exactNumber(v json.RawMessage) (*big.Rat, string) {
	lit := strings.TrimSpace(string(v))
	d := json.NewDecoder(strings.NewReader(lit))
	d.UseNumber()
	var x any
	if d.Decode(&x) != nil {
		return nil, "is not JSON"
	}
	if _, ok := x.(json.Number); !ok {
		return nil, "is not a number: " + clip(lit)
	}
	mant, exp, _ := strings.Cut(strings.ToLower(lit), "e")
	if strings.Trim(mant, "-0.") == "" {
		return new(big.Rat), "" // zero, whatever the exponent
	}
	if exp != "" {
		e, err := strconv.Atoi(strings.TrimPrefix(exp, "+"))
		if err != nil || e > maxExp || e < -maxExp {
			return nil, ""
		}
	}
	r, ok := new(big.Rat).SetString(lit)
	if !ok {
		return nil, "is not a number: " + clip(lit)
	}
	return r, ""
}

func hugeExp(lit string) bool {
	_, exp, _ := strings.Cut(strings.ToLower(lit), "e")
	return !strings.HasPrefix(exp, "-")
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
