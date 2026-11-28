package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

// Both ends of a line run adapter.CheckLine (Shared 2026-11-26-runner,
// decision 4): a line the runner sends is stored, one it refuses is refused
// here too. testdata/fakeadapter_turn_lines.txt is one turn of the
// reference adapter (proto/adapter/fakeadapter), as it prints it.

// throughRunner sends raw as the runner does (internal/runner encodes with
// HTML escaping off) and records it.
func throughRunner(t *testing.T, raw []byte, seq int64) error {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(runnerwire.FromRunner{PodRun: string(pod.Run), Seq: seq, At: t0, Event: raw}); err != nil {
		return err
	}
	data := bytes.TrimSuffix(b.Bytes(), []byte("\n"))
	if len(data) > readLimit {
		t.Errorf("a message of %d bytes is over the read limit %d", len(data), readLimit)
	}
	m, err := decode(data)
	if err != nil {
		return err
	}
	_, _, err = record(pod, m)
	return err
}

func TestRunnerValidIsGatewayValid(t *testing.T) {
	f, err := os.Open("testdata/fakeadapter_turn_lines.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines [][]byte
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, append([]byte(nil), sc.Bytes()...))
	}
	if err := sc.Err(); err != nil || len(lines) < 10 {
		t.Fatalf("%d lines, %v", len(lines), err)
	}
	pre, post := `{"type":"tool_end","turn_id":"tu_1","call_id":"c","result":"`, `"}`
	lines = append(lines,
		[]byte(" \t"+`{"type":"note","turn_id":"tu_1","kind":"retry","detail":"padded"}`+" \r"),
		[]byte(`{"type":"note","turn_id":"tu_1","kind":"retry","detail":"half \ud83d pair <raw&>"}`),
		[]byte(`{ "type" : "step_start" , "turn_id" : "tu_1" , "step" : 1 }`),
		[]byte(pre+strings.Repeat("<", adapter.MaxLineBytes-len(pre)-len(post))+post), // exactly the longest line
	)
	for _, raw := range lines {
		ev, vs := adapter.CheckLine(raw)
		if len(vs) > 0 {
			t.Fatalf("fixture not valid: %v", vs)
		}
		if ev.Type == adapter.EvReady {
			continue // never crosses the wire
		}
		seq := int64(1)
		if ev.Type == adapter.EvDelta {
			seq = 0
		}
		if err := throughRunner(t, raw, seq); err != nil {
			t.Errorf("the runner sends it, the gateway refuses: %.80s: %v", raw, err)
		}
	}
}

func TestRunnerInvalidIsGatewayInvalid(t *testing.T) {
	for name, raw := range map[string]string{
		"key twice":     `{"type":"note","turn_id":"tu_1","kind":"retry","detail":"a","detail":"b"}`,
		"not utf-8":     "{\"type\":\"note\",\"turn_id\":\"tu_1\",\"kind\":\"retry\",\"detail\":\"\xff\"}",
		"step string":   `{"type":"step_start","turn_id":"tu_1","step":"1"}`,
		"unknown field": `{"type":"note","turn_id":"tu_1","kind":"retry","future":1}`,
		"missing field": `{"type":"step_start","turn_id":"tu_1"}`,
		"bad outcome":   `{"type":"turn_end","turn_id":"tu_1","outcome":"done"}`,
		"failed no err": `{"type":"turn_end","turn_id":"tu_1","outcome":"failed"}`,
		"delta":         `{"type":"delta","turn_id":"tu_1","step":1,"text":"x"}`,
	} {
		if _, vs := adapter.CheckLine([]byte(raw)); len(vs) == 0 {
			t.Fatalf("%s: fixture is valid", name)
		}
		seq := int64(1)
		if strings.Contains(raw, `"delta"`) {
			seq = 0
		}
		if err := throughRunner(t, []byte(raw), seq); err == nil {
			t.Errorf("%s: the runner refuses it, the gateway stores it", name)
		}
	}
}

// What CheckLine adds to the longest line: go test -bench Record -run ^$
func BenchmarkRecordLongestLine(b *testing.B) {
	pre, post := `{"type":"tool_end","turn_id":"tu_1","call_id":"c","result":"`, `"}`
	raw := []byte(pre + strings.Repeat("a", adapter.MaxLineBytes-len(pre)-len(post)) + post)
	m := runnerwire.FromRunner{PodRun: string(pod.Run), Seq: 1, At: t0, Event: raw}
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		if _, _, err := record(pod, m); err != nil {
			b.Fatal(err)
		}
	}
}

// A stored payload has exactly the fields SPEC gives its type, less type and
// turn_id (they are columns): with every field of each stored type in the
// line, the payload's keys are the schema's properties of that type, no more
// (a field it does not know is refused above) and no fewer (nothing dropped).
func TestPayloadKeysAreTheSpecFields(t *testing.T) {
	b, err := os.ReadFile("../../proto/adapter/schema/event.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	full := map[string]string{
		adapter.EvStepStart: `{"type":"step_start","turn_id":"tu_1","step":1}`,
		adapter.EvToolStart: `{"type":"tool_start","turn_id":"tu_1","step":1,"call_id":"c2","parent_call_id":"c1","name":"echo","args":{"text":"<hi>"}}`,
		adapter.EvToolEnd:   `{"type":"tool_end","turn_id":"tu_1","call_id":"c2","result":[1.50,"x"],"is_error":false}`,
		adapter.EvStepEnd:   `{"type":"step_end","turn_id":"tu_1","step":1,"text":"t","reasoning":"r","usage":{"input":1,"output":2},"model":"m1"}`,
		adapter.EvContext:   `{"type":"context","turn_id":"tu_1","system_prompt":"s","tools":[],"model":"m1"}`,
		adapter.EvNote:      `{"type":"note","turn_id":"tu_1","kind":"retry","detail":"d"}`,
		adapter.EvTurnEnd:   `{"type":"turn_end","turn_id":"tu_1","outcome":"limited","final_text":"f","error":"e","retry_after_s":30}`,
	}
	for typ := range stored {
		raw, ok := full[typ]
		if !ok {
			t.Errorf("stored type %q has no line here", typ)
			continue
		}
		var want []string
		for k := range schema.Defs[typ].Properties {
			if k != "type" && k != "turn_id" {
				want = append(want, k)
			}
		}
		if len(want) == 0 {
			t.Fatalf("%s: the schema has no properties", typ)
		}
		e, _, err := record(pod, runnerwire.FromRunner{PodRun: string(pod.Run), Seq: 1, At: t0, Event: json.RawMessage(raw)})
		if err != nil {
			t.Errorf("%s: %v", typ, err)
			continue
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		got := slices.Sorted(maps.Keys(payload))
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: payload keys %q, the schema's fields %q", typ, got, want)
		}
	}
}
