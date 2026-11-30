// Package openapidoc reads proto/api/openapi.yaml as the YAML document it
// is, for tests: the one way a test reads it (Shared agent-update-cli
// rationale 4-9). Only tests import this package, and only it imports the
// YAML parser (internal/archtest), so neither is in a binary.
package openapidoc

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Load parses proto/api/openapi.yaml; a mapping is a map[string]any, a
// sequence an []any. It fails the test when the file does not parse.
func Load(t testing.TB) map[string]any {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(here), "..", "..", "proto", "api", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("openapi.yaml: %v", err)
	}
	return doc
}

// At walks down mappings by key: nil when a key is missing or a value on
// the way is not a mapping.
func At(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// Schema is components.schemas.<name>; it fails the test when there is none.
func Schema(t testing.TB, doc map[string]any, name string) map[string]any {
	t.Helper()
	s, ok := At(doc, "components", "schemas", name).(map[string]any)
	if !ok {
		t.Fatalf("openapi.yaml has no schema %s", name)
	}
	return s
}

// Strings is a sequence of strings (a required list, an enum); it fails the
// test on anything else.
func Strings(t testing.TB, v any) []string {
	t.Helper()
	seq, ok := v.([]any)
	if !ok {
		t.Fatalf("%v: not a sequence", v)
	}
	out := make([]string, 0, len(seq))
	for _, e := range seq {
		s, ok := e.(string)
		if !ok {
			t.Fatalf("%v: not a string in %v", e, v)
		}
		out = append(out, s)
	}
	return out
}

// Only fails the test when m has a key not in known: a rule the test does
// not know how to apply is never passed over in silence.
func Only(t testing.TB, where string, m map[string]any, known ...string) {
	t.Helper()
	for k := range m {
		found := false
		for _, n := range known {
			found = found || k == n
		}
		if !found {
			t.Fatalf("%s has %q, which this test does not apply", where, k)
		}
	}
}
