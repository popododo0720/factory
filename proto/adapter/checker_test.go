package adapter

import (
	"slices"
	"strings"
	"testing"
)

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
		{`{"type":"step_start","turn_id":"t","step":1` + strings.Repeat("0", 1001) + `e-1001}`, true},
		{`{"type":"step_start","turn_id":"t","step":0.` + strings.Repeat("0", 1001) + `2e1003}`, true},
		{`{"type":"step_start","turn_id":"t","step":1` + strings.Repeat("0", 1001) + `1e-1002}`, false},
		{`{"type":"step_start","turn_id":"t","step":1.00000000000000000001}`, false},
		{`{"type":"step_start","turn_id":"t","step":2.00000000000000000001}`, false},
		{`{"type":"step_start","turn_id":"t","step":9223372036854775807}`, true},
		{`{"type":"step_start","turn_id":"t","step":9223372036854775808}`, false},
		{`{"type":"step_start","turn_id":"t","step":9.223372036854775807e18}`, true},
		{`{"type":"step_start","turn_id":"t","step":1e19}`, false},
		{`{"type":"step_start","turn_id":"t","step":1e-2000}`, false},
		{`{"type":"step_start","turn_id":"t","step":0e999999999}`, false},
		{`{"type":"ready","protocol":1.0}`, true},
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
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":-1e-500}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":-1e-2000}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1e-2000}}`, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":-0}}`, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.7976931348623157e308}}`, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.79769313486231575e308}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1e400}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.797693134862315705e308}}`, false},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.7976931348623157e308}}`, true},
		{`{"type":"step_end","turn_id":"t","step":1,"usage":{"input":1,"output":2,"cost_usd":1.79769313486231570000000000000000000000000001e308}}`, false},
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
