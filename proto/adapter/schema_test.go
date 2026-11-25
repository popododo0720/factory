package adapter

import (
	"encoding/json"
	"go/parser"
	"go/token"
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
func TestEventSchemaMatchesChecker(t *testing.T) {
	s := loadSchema(t, "event.schema.json")
	if got, want := oneOfNames(s), sortedKeys(eventFields); !slices.Equal(got, want) {
		t.Fatalf("schema event types %v, checker %v", got, want)
	}
	var union []string
	for typ, fields := range eventFields {
		d := s.Defs[typ]
		if got, want := sortedKeys(d.Properties), sortedKeys(fields); !slices.Equal(got, want) {
			t.Errorf("%s: schema fields %v, checker %v", typ, got, want)
		}
		if got, want := without(d.Required, "type"), slices.Sorted(slices.Values(eventRequired[typ])); !slices.Equal(got, want) {
			t.Errorf("%s: schema required %v, checker %v", typ, got, want)
		}
		union = append(union, sortedKeys(fields)...)
	}
	slices.Sort(union)
	if got, want := slices.Compact(union), jsonTags(Event{}); !slices.Equal(got, want) {
		t.Errorf("fields of all event types %v, Event struct %v", got, want)
	}
}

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
	if c, ok := s["const"]; ok && !reflect.DeepEqual(c, v) {
		return false
	}
	if e, ok := s["enum"].([]any); ok && !slices.ContainsFunc(e, func(x any) bool { return reflect.DeepEqual(x, v) }) {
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
		if f, ok := v.(float64); !ok || f != float64(int64(f)) {
			return false
		}
	case "number":
		if _, ok := v.(float64); !ok {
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
	if n, ok := s["minLength"].(float64); ok {
		if str, isStr := v.(string); isStr && float64(len(str)) < n {
			return false
		}
	}
	if n, ok := s["minimum"].(float64); ok {
		if f, isNum := v.(float64); isNum && f < n {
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

func asSlice(v any) []any { s, _ := v.([]any); return s }

func loadRawSchema(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("schema", name))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func schemaAccepts(t *testing.T, s map[string]any, line string) bool {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(line), &v); err != nil {
		return false
	}
	return validate(s, s, v)
}

func TestSchemaAndCheckerAgreeOnLines(t *testing.T) {
	s := loadRawSchema(t, "event.schema.json")
	for _, tc := range []struct {
		line  string
		valid bool
	}{
		{`{"type":"ready","protocol":1}`, true},
		{`{"type":"ready","protocol":2}`, false},
		{`{"type":"ready"}`, false},
		{`{"type":"ready","protocol":1,"turn_id":"t"}`, false},
		{`{"type":"context","turn_id":"t","model":"m","system_prompt":"p","tools":[]}`, true},
		{`{"type":"context","turn_id":"t","model":""}`, false},
		{`{"type":"context","turn_id":"t","model":"m","tools":{}}`, false},
		{`{"type":"context","turn_id":"t"}`, false},
		{`{"type":"step_start","turn_id":"t","step":1}`, true},
		{` {"type":"step_start","turn_id":"t","step":1}` + "\t", true},
		{`{"type":"step_start","turn_id":"t","step":1.0}`, true},
		{`{"type":"step_start","turn_id":"t","step":1e0}`, true},
		{`{"type":"step_start","turn_id":"t","step":1.5}`, false},
		{`{"type":"step_start","turn_id":"t","step":true}`, false},
		{`{"type":"step_start","turn_id":"t","step":0}`, false},
		{`{"type":"step_start","turn_id":"","step":1}`, false},
		{`{"type":"step_start","turn_id":"t","step":"1"}`, false},
		{`{"type":"step_start","turn_id":"t","step":1,"ts":"x"}`, false},
		{`{"type":"delta","turn_id":"t","step":1,"channel":"text","text":"a"}`, true},
		{`{"type":"delta","turn_id":"t","step":1,"channel":"voice","text":"a"}`, false},
		{`{"type":"delta","turn_id":"t","step":1,"channel":"text","text":""}`, false},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c","name":"bash","args":{"x":[1,null]}}`, true},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c","name":"bash","args":null}`, true},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c","name":"bash","parent_call_id":""}`, false},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c"}`, false},
		{`{"type":"tool_end","turn_id":"t","call_id":"c","result":"ok","is_error":true}`, true},
		{`{"type":"tool_end","turn_id":"t","call_id":"c","is_error":"yes"}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cache_read":0,"cost_usd":0.5}}`, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":null}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":"1"}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1.0,"output":2e0,"cost_usd":0}}`, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":null,"output":2}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":-1}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":1,"tokens":3}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":null}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"model":null}`, false},
		{`{"type":"note","turn_id":"t","kind":"retry","detail":"429"}`, true},
		{`{"type":"note","turn_id":"t","kind":"other"}`, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"completed","final_text":"done"}`, true},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":60}`, true},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":6e1}`, true},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":-1}`, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"completed","retry_after_s":0}`, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":null}`, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"failed","error":"boom"}`, true},
		{`{"type":"turn_end","turn_id":"t","outcome":"failed"}`, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"failed","error":""}`, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"done"}`, false},
		{`{"type":"turn_end","turn_id":"t"}`, false},
		{`{"type":"wat","turn_id":"t"}`, false},
		{`{"turn_id":"t"}`, false},
		{`[1]`, false},
		{`not json`, false},
	} {
		_, _, vs := parseLine([]byte(tc.line))
		checker := len(vs) == 0
		schema := schemaAccepts(t, s, tc.line)
		if checker != tc.valid || schema != tc.valid {
			t.Errorf("%s: want valid=%v, checker %v (%v), schema %v", tc.line, tc.valid, checker, vs, schema)
		}
	}
}

func TestIntegersInAnyNotation(t *testing.T) {
	ev, ok, vs := parseLine([]byte(`{"type":"step_end","turn_id":"t","step":2e0,"usage":{"input":1.0,"output":3}}`))
	if !ok || len(vs) != 0 || ev.Step != 2 || ev.Usage == nil || ev.Usage.Input != 1 || ev.Usage.Output != 3 {
		t.Errorf("got %+v %v %v", ev, ok, vs)
	}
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
		{cmd, Command{Type: CmdTurn, TurnID: "t", SessionID: "s"}}, // empty input
		{cmd, Command{Type: CmdAbort, TurnID: "t"}},
		{keeper, KeeperLine{Type: KeeperCredential, Credential: json.RawMessage(`{"token":"x"}`), ValidUntil: "2026-11-25T10:00:00Z"}},
		{keeper, KeeperLine{Type: KeeperNeedsLogin, Why: "no login yet"}},
	} {
		b, _ := json.Marshal(tc.v)
		if !schemaAccepts(t, tc.schema, string(b)) {
			t.Errorf("schema rejects %s", b)
		}
	}
	if b, _ := json.Marshal(Command{Type: CmdTurn, TurnID: "t"}); schemaAccepts(t, cmd, string(b)) {
		t.Errorf("schema accepts a turn without session_id: %s", b)
	}
}

func TestAdapterEnv(t *testing.T) {
	own := map[string]string{EnvAgentID: "a", EnvAgentName: "n", EnvWorkspace: "/w", EnvSessionDir: "/s", EnvBlobDir: "/b"}
	parent := []string{"PATH=/bin", "FACTORY_TOKEN=leak", "FACTORY_SERVER_URL=http://x", "FACTORY_SESSION_DIR=/wrong"}
	env, err := adapterEnv(parent, own, []string{"API_KEY=k", EnvCredentialFile + "=/c"}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"PATH=/bin", "FACTORY_AGENT_ID=a", "FACTORY_AGENT_NAME=n", "FACTORY_WORKSPACE=/w",
		"FACTORY_SESSION_DIR=/s", "FACTORY_BLOB_DIR=/b", "API_KEY=k", "FACTORY_CREDENTIAL_FILE=/c"}
	if !slices.Equal(env, want) {
		t.Errorf("env %v\nwant %v", env, want)
	}
	for _, bad := range []string{"FACTORY_BLOB_DIR=/x", "FACTORY_TOKEN=x", "=x", "NOEQUALS"} {
		if _, err := adapterEnv(nil, own, []string{bad}, false); err == nil {
			t.Errorf("extra env %q accepted", bad)
		}
	}
	// Windows compares names without case.
	env, err = adapterEnv([]string{"Path=C:\\", "factory_token=leak"}, own, []string{"factory_credential_file=/c"}, true)
	if err != nil || slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "factory_token") }) {
		t.Errorf("fold case: env %v, err %v", env, err)
	}
	if _, err := adapterEnv(nil, own, []string{"Factory_Session_Dir=/x"}, true); err == nil {
		t.Error("fold case: mixed-case FACTORY_SESSION_DIR accepted")
	}
	if _, err := adapterEnv(nil, own, []string{"factory_session_dir=/x"}, false); err != nil {
		t.Errorf("case-sensitive OS: lower-case name is another variable, got %v", err)
	}
}
