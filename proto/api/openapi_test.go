package api

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// schemaBlocks splits openapi.yaml's components.schemas into one block of
// lines per schema. The file is written by hand in one layout (schemas at
// four spaces, their properties at eight), which this relies on.
func schemaBlocks(t *testing.T) map[string][]string {
	t.Helper()
	b, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(b), "\n  schemas:\n")
	if !ok {
		t.Fatal("no components.schemas")
	}
	blocks := map[string][]string{}
	var name string
	for _, l := range strings.Split(after, "\n") {
		if strings.HasPrefix(l, "    ") && !strings.HasPrefix(l, "     ") {
			name = strings.TrimSuffix(strings.TrimSpace(l), ":")
			continue
		}
		blocks[name] = append(blocks[name], l)
	}
	return blocks
}

// The OpenAPI document and the Go types say the same: every JSON field of a
// wire type is a property of its schema, and nothing else is.
func TestOpenAPISchemasMatchTheTypes(t *testing.T) {
	blocks := schemaBlocks(t)
	for _, v := range []any{Pairing{}, PairRequest{}, Paired{}, DeviceList{}, Device{}, ErrorResponse{}, Error{},
		SpawnRequest{}, AgentPatch{}, AgentList{}, Agent{}, Lifetime{}, Grants{}, SpawnPolicy{},
		SendRequest{}, SessionRef{}, Turn{}, TurnState{}, Principal{}, Record{}, RecordPage{}} {
		typ := reflect.TypeOf(v)
		var want []string
		for f := range typ.Fields() {
			want = append(want, strings.Split(f.Tag.Get("json"), ",")[0])
		}
		var got []string
		inProps := false // the keys at eight spaces under "properties:", not under dependentRequired
		for _, l := range blocks[typ.Name()] {
			if strings.HasPrefix(l, "      ") && !strings.HasPrefix(l, "       ") {
				inProps = strings.TrimSpace(l) == "properties:"
			}
			if inProps && strings.HasPrefix(l, "        ") && !strings.HasPrefix(l, "         ") {
				got = append(got, strings.SplitN(strings.TrimSpace(l), ":", 2)[0])
			}
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("schema %s has %v, the Go type %v", typ.Name(), got, want)
		}
	}
	var enum []ErrorCode
	for _, l := range blocks["ErrorCode"] {
		if c, ok := strings.CutPrefix(strings.TrimSpace(l), "- "); ok {
			enum = append(enum, ErrorCode(c))
		}
	}
	if !slices.Equal(enum, ErrorCodes()) {
		t.Errorf("ErrorCode enum %v, ErrorCodes() %v", enum, ErrorCodes())
	}
}

// Review #67 r1: the Error schema says, as JSON Schema, which field always
// comes with a code (allOf of if code is X then required Y), and a body
// without it does not validate. This reads those rules from openapi.yaml
// (its one layout) and holds bodies to them with the property bounds the
// schema gives (minLength, minimum); a real JSON Schema validator gave the
// same answers (PR text).
func TestErrorSchemaSaysWhatComesWithACode(t *testing.T) {
	block := schemaBlocks(t)["Error"]
	ifThen := regexp.MustCompile(`^- if: \{ properties: \{ code: \{ const: (\w+) \} \}, required: \[code\] \}$`)
	then := regexp.MustCompile(`^then: \{ required: \[(\w+)\] \}$`)
	with := map[ErrorCode]string{}
	for i, l := range block {
		if m := ifThen.FindStringSubmatch(strings.TrimSpace(l)); m != nil && i+1 < len(block) {
			n := then.FindStringSubmatch(strings.TrimSpace(block[i+1]))
			if n == nil {
				t.Fatalf("no then after %q", l)
			}
			with[ErrorCode(m[1])] = n[1]
		}
	}
	if want := map[ErrorCode]string{ErrRefused: "reason", ErrPairingLocked: "retry_after_s"}; !reflect.DeepEqual(with, want) {
		t.Fatalf("the schema has %v, want %v", with, want)
	}
	valid := func(e map[string]any) bool {
		for _, k := range []string{"code", "message"} {
			if _, ok := e[k]; !ok {
				return false
			}
		}
		if f, ok := with[ErrorCode(e["code"].(string))]; ok {
			if _, there := e[f]; !there {
				return false
			}
		}
		if r, ok := e["reason"].(string); ok && r == "" { // minLength: 1
			return false
		}
		if n, ok := e["retry_after_s"].(float64); ok && n < 1 { // minimum: 1
			return false
		}
		return true
	}
	for body, want := range map[string]bool{
		`{"code":"refused","reason":"name_taken","message":"x"}`:     true,
		`{"code":"refused","message":"no"}`:                          false,
		`{"code":"refused","reason":"","message":"no"}`:              false,
		`{"code":"pairing_locked","message":"x","retry_after_s":30}`: true,
		`{"code":"pairing_locked","message":"x"}`:                    false,
		`{"code":"pairing_locked","message":"x","retry_after_s":0}`:  false,
		`{"code":"brand_new","message":"a code this version lacks"}`: true,
		`{"code":"not_found","message":"x"}`:                         true,
	} {
		var e map[string]any
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatal(err)
		}
		if got := valid(e); got != want {
			t.Errorf("%s: valid %v, want %v", body, got, want)
		}
	}
	// What the server sends keeps to it: every refused names a reason.
	for _, l := range block {
		if strings.Contains(l, "reason:") && !strings.Contains(l, "minLength: 1") {
			t.Errorf("reason without minLength 1: %s", l)
		}
	}
}
