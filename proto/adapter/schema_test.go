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
