// Package openapidoc reads proto/api/openapi.yaml as the YAML document it
// is, for tests: the one way a test reads it (Shared agent-update-cli
// rationale 4-9). Only tests import this package, and only it imports the
// YAML parser (internal/archtest), so neither is in a binary.
package openapidoc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Load parses proto/api/openapi.yaml, found from the test's working
// directory up to the module's go.mod; a mapping is a map[string]any, a
// sequence an []any. It fails the test when the file is not one whole YAML
// document of string keys that all have a value (parse).
func Load(t testing.TB) map[string]any {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("no go.mod above the working directory")
		}
		dir = up
	}
	b, err := os.ReadFile(filepath.Join(dir, "proto", "api", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parse(b)
	if err != nil {
		t.Fatalf("openapi.yaml: %v", err)
	}
	return doc
}

// parse reads exactly one YAML document, then the end of the input, of what
// JSON can say: no anchor or alias (an alias may stand for null, or for
// anything, where the node shows none; review #72 r2), and every mapping
// key, at any depth, a string with a value. In a flow mapping an
// unquoted comma ends the value, so `{ description: English, for logs. }`
// is a description "English" and a key "for logs." with none (review #68,
// rationale 4-9). Tools that read the document read it that way.
func parse(b []byte) (map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var n yaml.Node
	if err := dec.Decode(&n); err != nil {
		return nil, err
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("more than one document (%v)", err)
	}
	if err := keys(&n, ""); err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := n.Decode(&doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func keys(n *yaml.Node, path string) error {
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return fmt.Errorf("line %d: %s: an anchor or alias (&, *), which JSON has none of: write the value out", n.Line, path)
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
				return fmt.Errorf("line %d: %s: key %q is not a string (%s)", k.Line, path, k.Value, k.Tag)
			}
			if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
				return fmt.Errorf("line %d: %s: key %q has no value (an unquoted comma in a flow mapping? quote the text)", k.Line, path, k.Value)
			}
		}
	}
	for i, c := range n.Content {
		p := path
		if n.Kind == yaml.MappingNode && i%2 == 1 {
			p += "." + n.Content[i-1].Value
		}
		if err := keys(c, p); err != nil {
			return err
		}
	}
	return nil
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
