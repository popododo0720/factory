package adapter

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type schemaFile struct {
	OneOf []struct {
		Ref string `json:"$ref"`
	} `json:"oneOf"`
	Defs map[string]struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	} `json:"$defs"`
}

func loadSchema(t *testing.T, name string) schemaFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("schema", name))
	if err != nil {
		t.Fatal(err)
	}
	var s schemaFile
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

func oneOfNames(s schemaFile) []string {
	var out []string
	for _, r := range s.OneOf {
		out = append(out, strings.TrimPrefix(r.Ref, "#/$defs/"))
	}
	slices.Sort(out)
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "type" {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func without(list []string, drop string) []string {
	out := slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == drop })
	slices.Sort(out)
	return out
}

// jsonTags returns the json names of a struct's fields, without "type".
func jsonTags(v any) []string {
	var out []string
	rt := reflect.TypeOf(v)
	for i := range rt.NumField() {
		name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
		if name != "type" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// The checker and event.schema.json must describe the same events.
func TestCommandAndKeeperSchemasMatchTypes(t *testing.T) {
	for _, tc := range []struct {
		file string
		typ  any
	}{{"command.schema.json", Command{}}, {"keeper.schema.json", KeeperLine{}}} {
		s := loadSchema(t, tc.file)
		var union []string
		for _, name := range oneOfNames(s) {
			union = append(union, sortedKeys(s.Defs[name].Properties)...)
		}
		slices.Sort(union)
		if got, want := slices.Compact(union), jsonTags(tc.typ); !slices.Equal(got, want) {
			t.Errorf("%s: schema fields %v, Go type %v", tc.file, got, want)
		}
	}
}

// proto/adapter is the public package plugin authors see; it must import
// only the standard library (module-map.md).
func TestImportsOnlyStdlib(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %s; proto/adapter may import only the standard library", f, path)
			}
		}
	}
}

// ---- schema and checker agree on real lines -----------------------------------

// validate is a small JSON Schema evaluator for the keywords the schema
// files use: $ref (local), oneOf, allOf, if/then, type, const, enum,
// minLength, minimum, required, properties, additionalProperties: false.
func validate(root, s map[string]any, v any) bool {
	if ref, ok := s["$ref"].(string); ok {
		def := root["$defs"].(map[string]any)[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		return validate(root, def, v)
	}
	if one, ok := s["oneOf"].([]any); ok {
		n := 0
		for _, sub := range one {
			if validate(root, sub.(map[string]any), v) {
				n++
			}
		}
		if n != 1 {
			return false
		}
	}
	if all, ok := s["allOf"].([]any); ok {
		for _, sub := range all {
			if !validate(root, sub.(map[string]any), v) {
				return false
			}
		}
	}
	if cond, ok := s["if"].(map[string]any); ok && validate(root, cond, v) {
		if then, ok := s["then"].(map[string]any); ok && !validate(root, then, v) {
			return false
		}
	}
	if c, ok := s["const"]; ok && !jsonEqual(c, v) {
		return false
	}
	if e, ok := s["enum"].([]any); ok && !slices.ContainsFunc(e, func(x any) bool { return jsonEqual(x, v) }) {
		return false
	}
	switch s["type"] {
	case "object":
		if _, ok := v.(map[string]any); !ok {
			return false
		}
	case "string":
		if _, ok := v.(string); !ok {
			return false
		}
	case "integer":
		if r := rat(v); r == nil || !r.IsInt() {
			return false
		}
	case "number":
		if rat(v) == nil {
			return false
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return false
		}
	case "array":
		if _, ok := v.([]any); !ok {
			return false
		}
	}
	if n := rat(s["minLength"]); n != nil {
		if str, isStr := v.(string); isStr && big.NewRat(int64(len(str)), 1).Cmp(n) < 0 {
			return false
		}
	}
	if r := rat(v); r != nil {
		if m := rat(s["minimum"]); m != nil && r.Cmp(m) < 0 {
			return false
		}
		if m := rat(s["maximum"]); m != nil && r.Cmp(m) > 0 {
			return false
		}
	}
	obj, isObj := v.(map[string]any)
	if !isObj {
		return true
	}
	for _, r := range asSlice(s["required"]) {
		if _, has := obj[r.(string)]; !has {
			return false
		}
	}
	props, _ := s["properties"].(map[string]any)
	for k, val := range obj {
		sub, has := props[k]
		if !has {
			if s["additionalProperties"] == false {
				return false
			}
			continue
		}
		if !validate(root, sub.(map[string]any), val) {
			return false
		}
	}
	return true
}

// rat reads a json.Number exactly; nil for anything else. Values are
// decoded with UseNumber, so nothing is rounded before the schema checks.
func rat(v any) *big.Rat {
	n, ok := v.(json.Number)
	if !ok {
		return nil
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok {
		return nil
	}
	return r
}

func jsonEqual(a, b any) bool {
	if ra, rb := rat(a), rat(b); ra != nil || rb != nil {
		return ra != nil && rb != nil && ra.Cmp(rb) == 0
	}
	return reflect.DeepEqual(a, b)
}

func decodeNumbers(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(v)
}

func asSlice(v any) []any { s, _ := v.([]any); return s }

func loadRawSchema(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("schema", name))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := decodeNumbers(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func schemaAccepts(t *testing.T, s map[string]any, line string) bool {
	t.Helper()
	var v any
	if err := decodeNumbers([]byte(line), &v); err != nil {
		return false
	}
	return validate(s, s, v)
}

// The Go types serialize into lines the schemas accept.
func TestGoTypesMatchSchemas(t *testing.T) {
	cmd := loadRawSchema(t, "command.schema.json")
	keeper := loadRawSchema(t, "keeper.schema.json")
	for _, tc := range []struct {
		schema map[string]any
		v      any
	}{
		{cmd, Command{Type: CmdTurn, TurnID: "t", SessionID: "s", Input: "hi", Model: "m", Instructions: "i"}},
		{cmd, Command{Type: CmdTurn, TurnID: "t", SessionID: "s", Model: "m"}}, // empty input
		{cmd, Command{Type: CmdAbort, TurnID: "t"}},
		{keeper, KeeperLine{Type: KeeperCredential, Credential: json.RawMessage(`{"token":"x"}`), ValidUntil: "2026-11-25T10:00:00Z"}},
		{keeper, KeeperLine{Type: KeeperNeedsLogin, Why: "no login yet"}},
	} {
		b, _ := json.Marshal(tc.v)
		if !schemaAccepts(t, tc.schema, string(b)) {
			t.Errorf("schema rejects %s", b)
		}
	}
	for _, bad := range []Command{
		{Type: CmdTurn, TurnID: "t", Model: "m"},     // no session_id
		{Type: CmdTurn, TurnID: "t", SessionID: "s"}, // no model
	} {
		if b, _ := json.Marshal(bad); schemaAccepts(t, cmd, string(b)) {
			t.Errorf("schema accepts %s", b)
		}
	}
	if schemaAccepts(t, cmd, `{"type":"turn","turn_id":"t","session_id":"s","model":""}`) {
		t.Error("schema accepts a turn with an empty model")
	}
}

// event.schema.json describes exactly the fields of the Event and Usage
// types, and every event the Go types can express passes it.
func TestEventSchemaMatchesGoTypes(t *testing.T) {
	s := loadSchema(t, "event.schema.json")
	var union []string
	for _, name := range oneOfNames(s) {
		union = append(union, sortedKeys(s.Defs[name].Properties)...)
	}
	slices.Sort(union)
	if got, want := slices.Compact(union), jsonTags(Event{}); !slices.Equal(got, want) {
		t.Errorf("schema event fields %v, Event struct %v", got, want)
	}
	if got, want := sortedKeys(s.Defs["usage"].Properties), jsonTags(Usage{}); !slices.Equal(got, want) {
		t.Errorf("schema usage fields %v, Usage struct %v", got, want)
	}
	raw := loadRawSchema(t, "event.schema.json")
	for _, ev := range []Event{
		{Type: EvReady, Protocol: ProtocolVersion},
		{Type: EvContext, TurnID: "t", Model: "m", SystemPrompt: "p", Tools: json.RawMessage(`[{"name":"bash"}]`)},
		{Type: EvStepStart, TurnID: "t", Step: 1},
		{Type: EvDelta, TurnID: "t", Step: 1, Channel: ChannelText, Text: "a"},
		{Type: EvToolStart, TurnID: "t", Step: 1, CallID: "c", ParentCallID: "p", Name: "bash", Args: json.RawMessage(`{"blob_file":"a.png","media_type":"image/png"}`)},
		{Type: EvToolEnd, TurnID: "t", CallID: "c", Result: json.RawMessage(`"ok"`), IsError: true},
		{Type: EvStepEnd, TurnID: "t", Step: 1, Text: "x", Reasoning: "y", Model: "m", Usage: &Usage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, CostUSD: 0.5}},
		{Type: EvNote, TurnID: "t", Kind: NoteCompaction, Detail: "d"},
		{Type: EvTurnEnd, TurnID: "t", Outcome: OutcomeCompleted, FinalText: "done"},
		{Type: EvTurnEnd, TurnID: "t", Outcome: OutcomeFailed, Error: "boom"},
		{Type: EvTurnEnd, TurnID: "t", Outcome: OutcomeLimited, RetryAfterS: 60},
		{Type: EvTurnEnd, TurnID: "t", Outcome: OutcomeAuthRequired},
	} {
		b, _ := json.Marshal(ev)
		if !schemaAccepts(t, raw, string(b)) {
			t.Errorf("schema rejects %s", b)
		}
	}
	for _, bad := range []string{
		`{"type":"step_start","turn_id":"t","step":1,"ts":"x"}`,
		`{"type":"turn_end","turn_id":"t","outcome":"failed"}`,
		`{"type":"turn_end","turn_id":"t","outcome":"completed","retry_after_s":0}`,
	} {
		if schemaAccepts(t, raw, bad) {
			t.Errorf("schema accepts %s", bad)
		}
	}
}

// Every number notation the schema accepts, DecodeEvent reads by value;
// what the schema rejects as a number, DecodeEvent rejects too.
func TestDecodeEventReadsNumbersByValue(t *testing.T) {
	raw := loadRawSchema(t, "event.schema.json")
	one := "1" + strings.Repeat("0", 1001) + "e-1001"
	for _, tc := range []struct {
		line string
		want Event
	}{
		{`{"type":"ready","protocol":1e0}`, Event{Type: EvReady, Protocol: 1}},
		{`{"type":"step_start","turn_id":"t","step":1.0}`, Event{Type: EvStepStart, TurnID: "t", Step: 1}},
		{`{"type":"step_start","turn_id":"t","step":10e-1}`, Event{Type: EvStepStart, TurnID: "t", Step: 1}},
		{`{"type":"step_start","turn_id":"t","step":` + one + `}`, Event{Type: EvStepStart, TurnID: "t", Step: 1}},
		{`{"type":"step_start","turn_id":"t","step":0.02e2}`, Event{Type: EvStepStart, TurnID: "t", Step: 2}},
		{`{"type":"step_start","turn_id":"t","step":2147483648}`, Event{Type: EvStepStart, TurnID: "t", Step: 2147483648}},
		{`{"type":"step_start","turn_id":"t","step":9.223372036854775807e18}`, Event{Type: EvStepStart, TurnID: "t", Step: 9223372036854775807}},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":6e1}`, Event{Type: EvTurnEnd, TurnID: "t", Outcome: OutcomeLimited, RetryAfterS: 60}},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1.0,"output":2e0,"cost_usd":` + MaxCostUSD + `}}`,
			Event{Type: EvStepEnd, TurnID: "t", Step: 1, Usage: &Usage{Input: 1, Output: 2, CostUSD: 1.7976931348623157e308}}},
	} {
		if !schemaAccepts(t, raw, tc.line) {
			t.Errorf("schema rejects %s", clip(tc.line))
		}
		got, err := DecodeEvent([]byte(tc.line))
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("DecodeEvent(%s) = %+v, %v; want %+v", clip(tc.line), got, err, tc.want)
		}
	}
	for _, line := range []string{
		`{"type":"step_start","turn_id":"t","step":1.5}`,
		`{"type":"step_start","turn_id":"t","step":1.00000000000000000001}`,
		`{"type":"step_start","turn_id":"t","step":9223372036854775808}`,
		`{"type":"step_start","turn_id":"t","step":1e19}`,
		`{"type":"step_start","turn_id":"t","step":1e-2000}`,
		`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":1,"cost_usd":-1e-500}}`,
		`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":1,"cost_usd":1.797693134862315705e308}}`,
		`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":1,"cost_usd":1e400}}`,
	} {
		if schemaAccepts(t, raw, line) {
			t.Errorf("schema accepts %s", line)
		}
		if ev, err := DecodeEvent([]byte(line)); err == nil {
			t.Errorf("DecodeEvent(%s) = %+v, want an error", line, ev)
		}
	}
}

// The schema's cost maximum is the same decimal as MaxCostUSD.
func TestMaxCostMatchesSchema(t *testing.T) {
	raw := loadRawSchema(t, "event.schema.json")
	m := raw["$defs"].(map[string]any)["usage"].(map[string]any)["properties"].(map[string]any)["cost_usd"].(map[string]any)["maximum"]
	want, _ := new(big.Rat).SetString(MaxCostUSD)
	if r := rat(m); r == nil || r.Cmp(want) != 0 {
		t.Errorf("schema maximum %v, MaxCostUSD %s", m, MaxCostUSD)
	}
}
