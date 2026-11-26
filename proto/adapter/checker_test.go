package adapter

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A padded cost literal whose decimal value is 1 is read as 0 by the
// reference reader; that 0 is what the checker returns and what is recorded
// (SPEC.md section 2).
func TestLongCostLiteralReadsAsReferenceReaderDoes(t *testing.T) {
	line := `{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":0.` + strings.Repeat("0", 99999) + `1e100000}}`
	ev, ok, vs := parseLine([]byte(line))
	if !ok || len(vs) != 0 || ev.Usage == nil || ev.Usage.CostUSD != 0 {
		t.Errorf("got %+v %v %v, want cost 0", ev.Usage, ok, vs)
	}
}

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

func TestSchemaAndCheckerAgreeOnLines(t *testing.T) {
	s := loadRawSchema(t, "event.schema.json")
	for _, tc := range []struct {
		line       string
		valid      bool // per SPEC.md
		schemaOnly bool // the schema accepts it although SPEC.md does not (number notation)
	}{
		{`{"type":"ready","protocol":1}`, true, false},
		{`{"type":"ready","protocol":2}`, false, false},
		{`{"type":"ready"}`, false, false},
		{`{"type":"ready","protocol":1,"turn_id":"t"}`, false, false},
		{`{"type":"context","turn_id":"t","model":"m","system_prompt":"p","tools":[]}`, true, false},
		{`{"type":"context","turn_id":"t","model":""}`, false, false},
		{`{"type":"context","turn_id":"t","model":"m","tools":{}}`, false, false},
		{`{"type":"context","turn_id":"t"}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":1}`, true, false},
		{` {"type":"step_start","turn_id":"t","step":1}` + "\t", true, false},
		{`{"type":"step_start","turn_id":"t","step":1.0}`, false, true},
		{`{"type":"step_start","turn_id":"t","step":1e0}`, false, true},
		{`{"type":"step_start","turn_id":"t","step":1.5}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":9007199254740991}`, true, false},
		{`{"type":"step_start","turn_id":"t","step":9007199254740992}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":-1}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":10e-1}`, false, true},
		{`{"type":"ready","protocol":"1"}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":1` + strings.Repeat("0", 1001) + `e-1001}`, false, true},
		{`{"type":"step_start","turn_id":"t","step":0.` + strings.Repeat("0", 1001) + `2e1003}`, false, true},
		{`{"type":"step_start","turn_id":"t","step":1` + strings.Repeat("0", 1001) + `1e-1002}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":1.00000000000000000001}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":2.00000000000000000001}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":9223372036854775807}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":9223372036854775808}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":9.223372036854775807e18}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":1e19}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":1e-2000}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":0e999999999}`, false, false},
		{`{"type":"ready","protocol":1.0}`, false, true},
		{`{"type":"step_start","turn_id":"t","step":true}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":0}`, false, false},
		{`{"type":"step_start","turn_id":"","step":1}`, false, false},
		{`{"type":"step_start","turn_id":"` + strings.Repeat("a", MaxIDLen) + `","step":1}`, true, false},
		{`{"type":"step_start","turn_id":"` + strings.Repeat("a", MaxIDLen+1) + `","step":1}`, false, false},
		{`{"type":"step_start","turn_id":"tu_01.A-z","step":1}`, true, false},
		{`{"type":"step_start","turn_id":".t","step":1}`, false, false},
		{`{"type":"step_start","turn_id":"-t","step":1}`, false, false},
		{`{"type":"step_start","turn_id":"a/b","step":1}`, false, false},
		{`{"type":"step_start","turn_id":"a b","step":1}`, false, false},
		{`{"type":"step_start","turn_id":"t\n","step":1}`, false, false},
		{`{"type":"step_start","turn_id":"é","step":1}`, false, false},
		{`{"type":"turn_end","turn_id":"` + strings.Repeat("a", MaxIDLen+1) + `","outcome":"completed"}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":"1"}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":1,"ts":"x"}`, false, false},
		{`{"type":"delta","turn_id":"t","step":1,"channel":"text","text":"a"}`, true, false},
		{`{"type":"delta","turn_id":"t","step":1,"channel":"voice","text":"a"}`, false, false},
		{`{"type":"delta","turn_id":"t","step":1,"channel":"text","text":""}`, false, false},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c","name":"bash","args":{"x":[1,null]}}`, true, false},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c","name":"bash","args":null}`, true, false},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c","name":"bash","parent_call_id":""}`, false, false},
		{`{"type":"tool_start","turn_id":"t","step":1,"call_id":"c"}`, false, false},
		{`{"type":"tool_end","turn_id":"t","call_id":"c","result":"ok","is_error":true}`, true, false},
		{`{"type":"tool_end","turn_id":"t","call_id":"c","is_error":"yes"}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cache_read":0,"cost_usd":0.5}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":null}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":-1e-500}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":-0.0}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1` + strings.Repeat("0", 100001) + `e-100001}}`, false, true}, // Go's float parser rejects this exact 1: see SPEC.md on cost_usd
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":0.` + strings.Repeat("0", 99999) + `1e100000}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":-1e-2000}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1e-2000}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":-0}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.7976931348623157e308}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.79769313486231575e308}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1e400}}`, false, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.797693134862315705e308}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.7976931348623157e308}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.79769313486231570000000000000000000000000001e308}}`, true, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":"1"}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1.0,"output":2e0,"cost_usd":0}}`, false, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":null,"output":2}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":-1}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":1,"tokens":3}}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":null}`, false, false},
		{`{"type":"step_end","turn_id":"t","step":1,"model":null}`, false, false},
		{`{"type":"note","turn_id":"t","kind":"retry","detail":"429"}`, true, false},
		{`{"type":"note","turn_id":"t","kind":"other"}`, false, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"completed","final_text":"done"}`, true, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":60}`, true, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":6e1}`, false, true},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":-1}`, false, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"completed","retry_after_s":0}`, false, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"limited","retry_after_s":null}`, false, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"failed","error":"boom"}`, true, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"failed"}`, false, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"failed","error":""}`, false, false},
		{`{"type":"turn_end","turn_id":"t","outcome":"done"}`, false, false},
		{`{"type":"turn_end","turn_id":"t"}`, false, false},
		{`{"type":"wat","turn_id":"t"}`, false, false},
		{`{"turn_id":"t"}`, false, false},
		{`{"type":"step_start","turn_id":"t","step":1,"step":1}`, false, true},
		{`{"type":"step_start","type":"note","turn_id":"t","step":1}`, false, false},
		{`{"type":"tool_end","turn_id":"t","call_id":"c","result":{"a":1,"a":2}}`, true, false}, // args and result are not looked into
		{"{\"type\":\"note\",\"turn_id\":\"t\",\"kind\":\"retry\",\"detail\":\"\xff\"}", false, true},
		{`{"type":"note","turn_id":"t","kind":"retry","detail":"\ud83d"}`, true, false}, // JSON.stringify of a string cut inside a pair
		{`[1]`, false, false},
		{`not json`, false, false},
	} {
		_, _, vs := parseLine([]byte(tc.line))
		checker := len(vs) == 0
		schema := schemaAccepts(t, s, tc.line)
		switch {
		case checker != tc.valid:
			t.Errorf("%s: want valid=%v, checker %v (%v)", clip(tc.line), tc.valid, checker, vs)
		case tc.schemaOnly && (tc.valid || !schema):
			t.Errorf("%s: listed as schema-only, but valid=%v schema=%v", clip(tc.line), tc.valid, schema)
		case !tc.schemaOnly && schema != tc.valid:
			t.Errorf("%s: checker and schema disagree (schema %v) and the line is not listed as schema-only", clip(tc.line), schema)
		}
		// A valid line is read by the standard decoder, to the same event
		// the checker returns.
		var ev Event
		if tc.valid {
			got, _, _ := parseLine([]byte(tc.line))
			if err := json.Unmarshal([]byte(tc.line), &ev); err != nil {
				t.Errorf("%s: valid, but json.Unmarshal into Event fails: %v", clip(tc.line), err)
			} else if !reflect.DeepEqual(got, ev) {
				t.Errorf("%s: checker read %+v, json.Unmarshal %+v", clip(tc.line), got, ev)
			}
		}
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

// CheckLine is parseLine plus the length a reader enforces.
func TestCheckLine(t *testing.T) {
	ev, vs := CheckLine([]byte(`{"type":"step_start","turn_id":"t","step":2}`))
	if len(vs) != 0 || ev.Type != EvStepStart || ev.Step != 2 {
		t.Fatalf("valid line: %+v %v", ev, vs)
	}
	if _, vs := CheckLine([]byte(`{"type":"step_start","turn_id":"t","step":1,"step":1}`)); len(vs) != 1 || vs[0].Rule != RuleLineJSON {
		t.Fatalf("key twice: %v", vs)
	}
	long := `{"type":"note","turn_id":"t","kind":"retry","detail":"` + strings.Repeat("x", MaxLineBytes) + `"}`
	if _, vs := CheckLine([]byte(long)); len(vs) != 1 || vs[0].Rule != RuleLineJSON || !strings.Contains(vs[0].Detail, "longer than") {
		t.Fatalf("long line: %v", vs)
	}
}
