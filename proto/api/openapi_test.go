package api

import (
	"os"
	"reflect"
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
