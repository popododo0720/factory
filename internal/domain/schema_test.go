package domain

import (
	"encoding/json"
	"os"
	"testing"
)

// Review #59 r1 (and #42 r1 before it): a reader of adapter lines must take
// every line the adapter schema allows, not only the shape of its example.
// adapterLine decodes, for every property of every line type, each kind of
// value the schema lets that property hold. A field typed narrower than the
// schema (tools as a slice of objects, when the schema says only "array")
// fails here.
func TestAdapterLineTakesWhatTheSchemaAllows(t *testing.T) {
	raw, err := os.ReadFile("../../proto/adapter/schema/event.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	type prop struct {
		Type  string          `json:"type"`
		Const any             `json:"const"`
		Enum  []any           `json:"enum"`
		Ref   string          `json:"$ref"`
		Items json.RawMessage `json:"items"`
		Props map[string]any  `json:"properties"`
	}
	var schema struct {
		Defs map[string]struct {
			Properties map[string]prop `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	anything := []any{nil, 1, 2.5, "x", true, []any{1, "x", nil, map[string]any{}}, map[string]any{"name": 1}}
	values := func(p prop) []any {
		switch {
		case p.Const != nil:
			return []any{p.Const}
		case p.Enum != nil:
			return p.Enum
		case p.Ref == "#/$defs/id":
			return []any{"t_1"}
		case p.Ref == "#/$defs/usage":
			return []any{map[string]any{"input": 1, "output": 2, "cost_usd": 0.5}}
		case p.Ref != "":
			t.Fatalf("a $ref this test does not know: %s", p.Ref)
		case p.Type == "integer":
			return []any{1}
		case p.Type == "number":
			return []any{1.5}
		case p.Type == "string":
			return []any{"s"}
		case p.Type == "boolean":
			return []any{true}
		case p.Type == "array" && p.Items == nil:
			return []any{[]any{}, anything, []any{"echo"}, []any{map[string]any{"name": "bash"}}}
		case p.Type == "" && p.Items == nil && p.Props == nil:
			return anything
		}
		t.Fatalf("a property kind this test does not know: %+v", p)
		return nil
	}
	n := 0
	for name, def := range schema.Defs {
		if name == "usage" || name == "id" {
			continue
		}
		for field, p := range def.Properties {
			for _, v := range values(p) {
				line, _ := json.Marshal(map[string]any{"type": name, field: v})
				var l adapterLine
				if err := json.Unmarshal(line, &l); err != nil {
					t.Errorf("%s: %v", line, err)
				}
				n++
			}
		}
	}
	if n < 40 {
		t.Fatalf("only %d lines tried: the schema did not read as expected", n)
	}
}

// Review #59 r2: a tool's name is its "name" key spelled exactly; another
// spelling in a free-form item ("Name", "NAME") names nothing and changes
// nothing.
func TestToolNamesReadTheExactKey(t *testing.T) {
	a := json.RawMessage(`{"type":"context","turn_id":"t","model":"m","system_prompt":"p","tools":[{"name":"echo"},{"NAME":"x"}]}`)
	for _, b := range []string{
		`{"type":"context","turn_id":"t","model":"m","system_prompt":"p","tools":[{"name":"echo","Name":123},{"NAME":"y"}]}`,
		`{"type":"context","turn_id":"t","model":"m","system_prompt":"p","tools":[{"name":"echo","Name":"Echo text"}]}`,
	} {
		if c := DiffContext(a, json.RawMessage(b)); c != nil {
			t.Errorf("%s: %+v", b, c)
		}
	}
}

// Review #59 r1: tools whose items are not objects do not hide a change of
// the prompt or the model.
func TestDiffContextWithToolsOfAnyShape(t *testing.T) {
	a := json.RawMessage(`{"type":"context","turn_id":"t","model":"m1","system_prompt":"be brief","tools":["echo",1,null]}`)
	b := json.RawMessage(`{"type":"context","turn_id":"t","model":"m2","system_prompt":"be long","tools":["echo",{"name":"bash"}]}`)
	c := DiffContext(a, b)
	if c == nil || !c.SystemPromptChanged || c.ModelFrom != "m1" || c.ModelTo != "m2" || len(c.ToolsAdded) != 1 || c.ToolsAdded[0] != "bash" || c.ToolsRemoved != nil {
		t.Errorf("%+v", c)
	}
}
