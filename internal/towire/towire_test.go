package towire

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/openapidoc"
	wire "github.com/popododo0720/factory/proto/api"
)

var t0 = time.Date(2026, 11, 25, 10, 0, 0, 123456789, time.FixedZone("KST", 9*3600))

func js(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTurnState(t *testing.T) {
	for _, c := range []struct {
		s    domain.TurnState
		want string
	}{
		{domain.Queued{}, `{"type":"queued","reason":""}`},
		{domain.Queued{Reason: domain.WaitCapacity}, `{"type":"queued","reason":"capacity"}`},
		{domain.Running{StartedAt: t0}, `{"type":"running","started_at":"2026-11-25T01:00:00.123456789Z"}`},
		{domain.Done{Outcome: domain.Completed, EndedAt: t0}, `{"type":"done","outcome":"completed","final_text":"","error":"","ended_at":"2026-11-25T01:00:00.123456789Z"}`},
		{domain.Done{Outcome: domain.Failed, FinalText: "half", Error: "pod stopped", EndedAt: t0}, `{"type":"done","outcome":"failed","final_text":"half","error":"pod stopped","ended_at":"2026-11-25T01:00:00.123456789Z"}`},
	} {
		w, err := TurnState(c.s)
		if got := js(t, w); err != nil || got != c.want {
			t.Errorf("%#v: %s, %v", c.s, got, err)
		}
	}
	for _, bad := range []domain.TurnState{nil, &domain.Queued{}, &domain.Done{}} {
		if _, err := TurnState(bad); err == nil {
			t.Errorf("%#v converted", bad)
		}
	}
}

// The CLI reads a done turn's outcome by proto/api's names: they are the
// domain's.
func TestOutcomesAreTheWires(t *testing.T) {
	for d, w := range map[domain.Outcome]string{domain.Completed: wire.OutcomeCompleted, domain.Aborted: wire.OutcomeAborted, domain.Failed: wire.OutcomeFailed} {
		if s, err := TurnState(domain.Done{Outcome: d}); err != nil || s.Outcome != w {
			t.Errorf("%s goes out as %q, %v; proto/api says %q", d, s.Outcome, err, w)
		}
	}
}

func TestPrincipal(t *testing.T) {
	for _, c := range []struct {
		p    domain.Principal
		want string
	}{
		{domain.UserPrincipal("dv_1"), `{"type":"user","device":"dv_1"}`},
		{domain.AgentPrincipal("ag_1"), `{"type":"agent","agent":"ag_1"}`},
		{domain.SystemPrincipal(), `{"type":"system"}`},
		{domain.Principal{}, `{"type":""}`},
	} {
		if got := js(t, Principal(c.p)); got != c.want {
			t.Errorf("%+v: %s", c.p, got)
		}
	}
}

func TestTurnAndInput(t *testing.T) {
	parent := domain.TurnID("tu_0")
	tu := domain.Turn{ID: "tu_1", Session: "se_1", Agent: "ag_2", From: domain.AgentPrincipal("ag_1"), ParentTurn: &parent,
		Input: "go", State: domain.Queued{}, CreatedAt: t0}
	w, err := Turn(tu)
	if got := js(t, w); err != nil || got != `{"id":"tu_1","session":"se_1","agent":"ag_2","from":{"type":"agent","agent":"ag_1"},"parent_turn":"tu_0","input":"go",`+
		`"state":{"type":"queued","reason":""},"created_at":"2026-11-25T01:00:00.123456789Z"}` {
		t.Errorf("turn: %s, %v", got, err)
	}
	if got := js(t, TurnInput(tu)); got != `{"from":{"type":"agent","agent":"ag_1"},"parent_turn":"tu_0","session":"se_1","input":"go"}` {
		t.Errorf("input: %s", got)
	}
	tu.ParentTurn, tu.From = nil, domain.UserPrincipal("dv_1")
	if got := js(t, TurnInput(tu)); got != `{"from":{"type":"user","device":"dv_1"},"session":"se_1","input":"go"}` {
		t.Errorf("input of a user: %s", got)
	}
	tu.State = nil
	if _, err := Turn(tu); err == nil {
		t.Error("a turn of no state")
	}
}

// openapi.yaml's TurnState says, for each type, which fields it requires and
// which it forbids. Read that way, it holds exactly what TurnState writes for
// a state of that type, and refuses a state mixed with another's fields.
func TestOpenAPITurnStateIsWhatIsWritten(t *testing.T) {
	schema := openapidoc.Schema(t, openapidoc.Load(t), "TurnState")
	openapidoc.Only(t, "TurnState", schema, "type", "required", "description", "properties", "allOf")
	if schema["type"] != "object" || !slices.Equal(openapidoc.Strings(t, schema["required"]), []string{"type"}) {
		t.Fatalf("TurnState: type %v, required %v; this test judges objects that require type", schema["type"], schema["required"])
	}
	rules := map[string][2][]string{} // type -> required, forbidden
	all, _ := schema["allOf"].([]any)
	for _, item := range all {
		m, _ := item.(map[string]any)
		openapidoc.Only(t, "TurnState allOf item", m, "if", "then")
		typ, _ := openapidoc.At(m, "if", "properties", "type", "const").(string)
		if want := map[string]any{"properties": map[string]any{"type": map[string]any{"const": typ}}}; !reflect.DeepEqual(m["if"], want) {
			t.Fatalf("if %v: want the form %v", m["if"], want)
		}
		then, _ := m["then"].(map[string]any)
		openapidoc.Only(t, "TurnState then", then, "required", "not")
		not, _ := then["not"].(map[string]any)
		openapidoc.Only(t, "TurnState not", not, "anyOf")
		var forbid []string
		anyOf, _ := not["anyOf"].([]any)
		for _, a := range anyOf {
			r, _ := a.(map[string]any)
			openapidoc.Only(t, "TurnState anyOf item", r, "required")
			if f := openapidoc.Strings(t, r["required"]); len(f) == 1 {
				forbid = append(forbid, f[0])
			} else {
				t.Fatalf("anyOf item %v: want one required field", r)
			}
		}
		rules[typ] = [2][]string{openapidoc.Strings(t, then["required"]), forbid}
	}
	valid := func(typ string, keys map[string]any) bool {
		r, ok := rules[typ]
		if !ok {
			return false
		}
		for _, k := range r[0] {
			if _, ok := keys[k]; !ok {
				return false
			}
		}
		for _, k := range r[1] {
			if _, ok := keys[k]; ok {
				return false
			}
		}
		return true
	}
	samples := []domain.TurnState{domain.Queued{}, domain.Running{StartedAt: t0}, domain.Done{Outcome: domain.Completed, EndedAt: t0}}
	written := map[string]map[string]any{} // type -> the keys TurnState writes, type left out
	fields := map[string]bool{}
	for _, st := range samples {
		w, _ := TurnState(st)
		var keys map[string]any
		json.Unmarshal([]byte(js(t, w)), &keys)
		if !valid(w.Type, keys) {
			t.Errorf("%s as written %v is not valid by %v", w.Type, keys, rules[w.Type])
		}
		delete(keys, "type")
		written[w.Type] = keys
		for k := range keys {
			fields[k] = true
		}
	}
	for typ, keys := range written {
		// Required is exactly what is written; forbidden is exactly every
		// other state's field.
		var want, other []string
		for k := range fields {
			if _, ok := keys[k]; ok {
				want = append(want, k)
			} else {
				other = append(other, k)
			}
		}
		r := rules[typ]
		if !sameSet(r[0], want) || !sameSet(r[1], other) {
			t.Errorf("%s: required %v forbidden %v; written %v, others %v", typ, r[0], r[1], want, other)
		}
		// Each field of another state, added alone, is refused.
		for _, k := range other {
			mixed := maps.Clone(keys)
			mixed[k] = "x"
			if valid(typ, mixed) {
				t.Errorf("%s with %s is valid", typ, k)
			}
		}
	}
	if len(rules) != 3 {
		t.Errorf("rules %v", rules)
	}
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestContextChange(t *testing.T) {
	got := ContextChange(domain.ContextChange{SystemPromptChanged: true, ToolsAdded: []string{"a"}, ToolsRemoved: []string{"b"}, ModelFrom: "m1", ModelTo: "m2"})
	if b, _ := json.Marshal(got); string(b) != `{"system_prompt_changed":true,"tools_added":["a"],"tools_removed":["b"],"model_from":"m1","model_to":"m2"}` {
		t.Errorf("%s", b)
	}
}
