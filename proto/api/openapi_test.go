package api

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/popododo0720/factory/internal/openapidoc"
)

// The OpenAPI document and the Go types say the same: every JSON field of a
// wire type is a property of its schema, and nothing else is.
func TestOpenAPISchemasMatchTheTypes(t *testing.T) {
	doc := openapidoc.Load(t)
	for _, v := range []any{Pairing{}, PairRequest{}, Paired{}, DeviceList{}, Device{}, ErrorResponse{}, Error{},
		SpawnRequest{}, AgentPatch{}, AgentList{}, Agent{}, Lifetime{}, Grants{}, SpawnPolicy{},
		SendRequest{}, ReportRequest{}, SessionRef{}, Turn{}, TurnState{}, Principal{}, Record{}, RecordPage{},
		RecordSearchHit{}, RecordSearchPage{}, HandoffTurn{}, SessionHandoff{},
		CreateWatchRequest{}, Watch{}, WatchList{},
		CreateLoginRequest{}, SetCredentialRequest{}, LoginState{}, Login{}, LoginList{}} {
		typ := reflect.TypeOf(v)
		var want []string
		for f := range typ.Fields() {
			want = append(want, strings.Split(f.Tag.Get("json"), ",")[0])
		}
		props, _ := openapidoc.Schema(t, doc, typ.Name())["properties"].(map[string]any)
		var got []string
		for k := range props {
			got = append(got, k)
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("schema %s has %v, the Go type %v", typ.Name(), got, want)
		}
	}
	var enum []ErrorCode
	for _, c := range openapidoc.Strings(t, openapidoc.Schema(t, doc, "ErrorCode")["enum"]) {
		enum = append(enum, ErrorCode(c))
	}
	if !slices.Equal(enum, ErrorCodes()) {
		t.Errorf("ErrorCode enum %v, ErrorCodes() %v", enum, ErrorCodes())
	}
}

// errorValid holds a body to the Error schema as parsed: required; for each
// allOf item "if code is const X then required [...]"; type (string or
// integer), minLength and minimum of the properties. A keyword it does not know in those places
// fails the test (rationale 4-9): a rule it cannot apply is never passed
// over in silence.
func errorValid(t *testing.T, schema, body map[string]any) bool {
	t.Helper()
	has := func(names []string) bool {
		for _, n := range names {
			if _, ok := body[n]; !ok {
				return false
			}
		}
		return true
	}
	openapidoc.Only(t, "Error", schema, "type", "required", "properties", "allOf", "description")
	if schema["type"] != "object" { // every keyword it allows, it applies (review #72 r2): a body is an object
		t.Fatalf("Error has type %v; this test judges objects", schema["type"])
	}
	if !has(openapidoc.Strings(t, schema["required"])) {
		return false
	}
	all, _ := schema["allOf"].([]any)
	for _, item := range all {
		m, _ := item.(map[string]any)
		openapidoc.Only(t, "Error allOf item", m, "if", "then")
		code := openapidoc.At(m, "if", "properties", "code", "const")
		want := map[string]any{"properties": map[string]any{"code": map[string]any{"const": code}}, "required": []any{"code"}}
		if !reflect.DeepEqual(m["if"], want) {
			t.Fatalf("if %v: want the form %v", m["if"], want)
		}
		then, _ := m["then"].(map[string]any)
		openapidoc.Only(t, "Error then", then, "required")
		if body["code"] == code && !has(openapidoc.Strings(t, then["required"])) {
			return false
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for name, p := range props {
		v, ok := body[name]
		if !ok {
			continue
		}
		rules, _ := p.(map[string]any)
		openapidoc.Only(t, "Error."+name, rules, "type", "description", "minLength", "minimum")
		switch rules["type"] {
		case "string":
			if _, ok := v.(string); !ok {
				return false
			}
		case "integer":
			if n, ok := v.(float64); !ok || n != math.Trunc(n) {
				return false
			}
		default:
			t.Fatalf("Error.%s has type %v, which this test does not apply", name, rules["type"])
		}
		if s, ok := v.(string); ok && rules["minLength"] != nil && len(s) < rules["minLength"].(int) {
			return false
		}
		if n, ok := v.(float64); ok && rules["minimum"] != nil && n < float64(rules["minimum"].(int)) {
			return false
		}
	}
	return true
}

// Review #67 r1, #68 r1: the Error schema says, as JSON Schema, which field
// always comes with a code (allOf of if code is X then required Y), with
// the bounds of its properties. Read from the parsed document, it refuses
// a refused without a reason, a pairing_locked without retry_after_s, and
// one of either below its bound; a real JSON Schema validator gave the same
// answers (#68).
func TestErrorSchemaSaysWhatComesWithACode(t *testing.T) {
	schema := openapidoc.Schema(t, openapidoc.Load(t), "Error")
	for body, want := range map[string]bool{
		`{"code":"refused","reason":"name_taken","message":"x"}`:     true,
		`{"code":"refused","message":"no"}`:                          false,
		`{"code":"refused","reason":"","message":"no"}`:              false,
		`{"code":"pairing_locked","message":"x","retry_after_s":30}`: true,
		`{"code":"pairing_locked","message":"x"}`:                    false,
		`{"code":"pairing_locked","message":"x","retry_after_s":0}`:  false,
		`{"code":"brand_new","message":"a code this version lacks"}`: true,
		`{"code":"not_found","message":"x"}`:                         true,
		`{"code":"not_found"}`:                                       false,
		// Review #72 r1: each field of its type, null is none of them.
		`{"code":"pairing_locked","message":"x","retry_after_s":"30"}`: false,
		`{"code":"pairing_locked","message":"x","retry_after_s":null}`: false,
		`{"code":"pairing_locked","message":"x","retry_after_s":1.5}`:  false,
		`{"code":"refused","reason":7,"message":"no"}`:                 false,
		`{"code":"refused","reason":null,"message":"no"}`:              false,
		`{"code":"not_found","message":null}`:                          false,
		`{"code":null,"message":"x"}`:                                  false,
		`{"code":3,"message":"x"}`:                                     false,
	} {
		var e map[string]any
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatal(err)
		}
		if got := errorValid(t, schema, e); got != want {
			t.Errorf("%s: valid %v, want %v", body, got, want)
		}
	}
}
