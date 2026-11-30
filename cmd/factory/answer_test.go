package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	wire "github.com/popododo0720/factory/proto/api"
)

// Shared agent-update-cli rationale 4-7 (E2b), reviews #63 r2–r4: what
// readAnswer takes. Each refused case is one the Go decoder alone reads as
// another answer than the bytes say, or one without a field the API always
// sends. repeat:encode: client.call reads every answer with readAnswer and
// nothing else, so a new command gets all of this.
func TestReadAnswer(t *testing.T) {
	const good = `{"id":"ag_1","name":"n","harness":"pi","model":"m","instructions":"","lifetime":{"type":"standing","pod":"always"},` +
		`"grants":{"secret_refs":[]},"spawn":{"disposable":"no","standing":"no"},"created_at":"2026-01-01T00:00:00Z"}`
	in := func(old, new string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("%q is not in the answer", old)
		}
		return strings.Replace(good, old, new, 1)
	}
	for name, c := range map[string]struct {
		raw  string
		take bool
	}{
		"good":                     {good, true},
		"an unknown field":         {in(`"id":`, `"later":{"a":[1,null,{"b":null}]},"id":`), true},
		"missing":                  {in(`"instructions":"",`, ``), false},
		"null":                     {in(`"instructions":""`, `"instructions":null`), false},
		"another case alone":       {in(`"instructions":""`, `"Instructions":""`), false},
		"another case beside":      {in(`"instructions":""`, `"instructions":"old","Instructions":""`), false},
		"a long s":                 {in(`"instructions":""`, `"instructions":"old","inſtructions":""`), false},
		"a key twice":              {in(`"instructions":""`, `"instructions":"old","instructions":""`), false},
		"a key twice, nested":      {in(`"pod":"always"`, `"pod":"always","pod":"on_demand"`), false},
		"a key twice, unknown":     {in(`"id":`, `"later":{"a":1,"a":2},"id":`), false},
		"a key twice, escaped":     {in(`"instructions":""`, `"instructions":"old","instructions":""`), false},
		"nested missing":           {in(`"type":"standing",`, ``), false},
		"nested null":              {in(`{"type":"standing","pod":"always"}`, `null`), false},
		"invalid UTF-8":            {in(`"instructions":""`, "\"instructions\":\"\xff\""), false},
		"half a pair":              {in(`"instructions":""`, `"instructions":"\ud83d"`), false},
		"a lone low half":          {in(`"instructions":""`, `"instructions":"\ude00x"`), false},
		"a whole pair, escaped":    {in(`"instructions":""`, `"instructions":"😀"`), true},
		"a whole pair":             {in(`"instructions":""`, `"instructions":"😀"`), true},
		"a real U+FFFD":            {in(`"instructions":""`, `"instructions":"�"`), true},
		"a real U+FFFD, escaped":   {in(`"instructions":""`, `"instructions":"�"`), true},
		"data after":               {good + `{}`, false},
		"not an object":            {`[` + good + `]`, false},
		"omitempty null":           {in(`"id":`, `"parent":null,"id":`), true},
		"omitempty there":          {in(`"id":`, `"parent":"ag_0","id":`), true},
		"a time that is not one":   {in(`"2026-01-01T00:00:00Z"`, `"yesterday"`), false},
		"a list item null":         {in(`"secret_refs":[]`, `"secret_refs":["a",null]`), false},
		"a field of another type":  {in(`"name":"n"`, `"name":7`), false},
		"an empty value that is":   {in(`"model":"m"`, `"model":""`), true}, // whole; the command's own check decides
		"a nested key twice, list": {`{"agents":[` + in(`"pod":"always"`, `"pod":"always","pod":"x"`) + `]}`, false},
	} {
		var out any = &wire.Agent{}
		if strings.HasPrefix(c.raw, `{"agents"`) {
			out = &wire.AgentList{}
		}
		if got := readAnswer([]byte(c.raw), out); got != c.take {
			t.Errorf("%s: took %v, want %v", name, got, c.take)
		}
	}
	if readAnswer([]byte(`{"agents":[`+good+`,null],"after":"","name":"","next":"ag_1","end":true}`), &wire.AgentList{}) {
		t.Error("a null agent in a list")
	}
	if !readAnswer([]byte(`{"agents":[`+good+`,`+good+`],"after":"","name":"","next":"ag_1","end":true}`), &wire.AgentList{}) {
		t.Error("a list of two")
	}
	type inner struct {
		A string `json:"a"`
	}
	type embeds struct {
		inner
		B string `json:"b"`
	}
	if readAnswer([]byte(`{"a":"x","b":"y"}`), &embeds{}) {
		t.Error("a type with an embedded field: the walk does not know its fields")
	}
}

// Rationale 4-7: an answer of each command that writes, with a byte that is
// not UTF-8 or half a surrogate pair where the value goes, is 4 and saves
// nothing. Before E2b the decoder read U+FFFD and the command ended 0.
func TestEveryWriteRefusesAnAnswerThatIsNotText(t *testing.T) {
	const dev = `{"id":"dv_9","name":%s,"created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z"}`
	for _, bad := range []string{"\"x\xff\"", `"x\ud800"`} {
		pair, _ := fake(t, http.StatusCreated, "application/json", `{"device":`+fmt.Sprintf(dev, bad)+`,"token":"t0k"}`)
		code := strings.Replace(bad, "x", "K7QD-2M9X", 1)
		pairing, _ := fake(t, http.StatusCreated, "application/json", `{"code":`+code+`,"expires_at":"2026-11-30T00:10:00Z"}`)
		list, _ := fake(t, http.StatusOK, "application/json", `{"devices":[`+fmt.Sprintf(dev, bad)+`]}`)
		refusal, _ := fake(t, http.StatusConflict, "application/json", `{"error":{"code":"refused","reason":"x","message":`+bad+`}}`)
		for _, c := range []struct {
			p    *testProc
			args []string
		}{
			{testEnv(t), []string{"connect", pair, "--code", "C"}},
			{connected(t, pairing), []string{"device", "pair"}},
			{connected(t, list), []string{"device", "ls"}},
			{connected(t, refusal), []string{"device", "revoke", "dv_2"}}, // 204 has no body: its error answer
		} {
			code, out, errs := cli(t, c.p, c.args...)
			if code != exitNoAnswer || out != "" {
				t.Errorf("%v with %q: exit %d, stdout %q, stderr %q; want 4", c.args, bad, code, out, errs)
			}
			if _, err := os.Stat(c.p.configFile()); c.args[0] == "connect" && err == nil {
				t.Errorf("%q: connect saved a connection", bad)
			}
		}
	}
}

// Review #65 r1: a record's payload is the adapter's line as the server
// stored it (proto/adapter/SPEC.md): a key twice or half a surrogate pair
// in it is passed on as written, page after page, while the same in a
// field the CLI reads is refused.
func TestARawPayloadPassesAsStored(t *testing.T) {
	const payload = `{"type":"tool_end","args":{"a":1,"a":2},"note":"x\ud800y","A":3}`
	rec := func(id int64, p string) wire.Record {
		return wire.Record{ID: id, Agent: "ag_1", Turn: "tu_1", Source: "adapter", At: time.Unix(1, 0).UTC(), Type: "tool_end", Payload: json.RawMessage(p)}
	}
	pages := []wire.RecordPage{
		{Records: []wire.Record{rec(1, payload)}, Next: 1},
		{Records: []wire.Record{rec(2, `{"ok":true}`)}, Next: 2, End: true},
	}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := 0
		if r.URL.Query().Get("after") == "1" {
			i = 1
		}
		json.NewEncoder(w).Encode(pages[i]) // as the server writes it
	}))
	t.Cleanup(hs.Close)
	cl := &client{c: conn{Server: hs.URL, Token: "t"}, http: http.DefaultClient}
	for i, after := range []string{"0", "1"} {
		var p wire.RecordPage
		if err := cl.call(context.Background(), "GET", "/api/v1/records?after="+after, nil, http.StatusOK, &p, nil); err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
		if got, want := string(p.Records[0].Payload), string(pages[i].Records[0].Payload); got != want {
			t.Errorf("page %d payload %s, want %s as stored", i, got, want)
		}
	}
	b, _ := json.Marshal(pages[0])
	for name, bad := range map[string]string{
		"half a pair in a read field": strings.Replace(string(b), `"type":"tool_end","payload"`, `"type":"tool_end\ud800","payload"`, 1),
		"a read key twice":            strings.Replace(string(b), `"type":"tool_end","payload"`, `"type":"tool_end","type":"note","payload"`, 1),
		"invalid UTF-8 in a payload":  strings.Replace(string(b), `"note":"x`, "\"note\":\"\xff", 1),
	} {
		if bad == string(b) {
			t.Fatalf("%s: nothing replaced", name)
		}
		if readAnswer([]byte(bad), &wire.RecordPage{}) {
			t.Errorf("%s: taken", name)
		}
	}
}

// Review #65 r1: pairing_locked always has retry_after_s of 1 or more
// (openapi.yaml); without it the answer is not the server's (4), with it the
// lock is 1 and says how long.
func TestPairingLockedNeedsItsWait(t *testing.T) {
	for body, want := range map[string]int{
		`{"error":{"code":"pairing_locked","message":"locked","retry_after_s":30}}`: exitNo,
		`{"error":{"code":"pairing_locked","message":"locked"}}`:                    exitNoAnswer,
		`{"error":{"code":"pairing_locked","message":"locked","retry_after_s":0}}`:  exitNoAnswer,
		`{"error":{"code":"pairing_locked","message":"locked","retry_after_s":-5}}`: exitNoAnswer,
	} {
		srv, _ := fake(t, http.StatusTooManyRequests, "application/json", body)
		code, _, errs := cli(t, testEnv(t), "connect", srv, "--code", "C")
		if code != want || (want == exitNo && !strings.Contains(errs, "try again in 30s")) {
			t.Errorf("%s: exit %d, %q; want %d", body, code, errs, want)
		}
	}
}

// Review #65 r2: refused always has a reason (openapi.yaml). Without it,
// or with "", the answer is not the server's (4); with it, 1 and the API's
// words. A code this CLI does not know keeps its reading: 1 under 500.
func TestRefusedNeedsItsReason(t *testing.T) {
	for body, want := range map[string]struct {
		code   int
		stderr string
	}{
		`{"error":{"code":"refused","reason":"agent_deleted","message":"the agent is deleted"}}`: {exitNo, "factory: refused/agent_deleted: the agent is deleted"},
		`{"error":{"code":"refused","message":"no"}}`:                                            {exitNoAnswer, "not factoryd"},
		`{"error":{"code":"refused","reason":"","message":"no"}}`:                                {exitNoAnswer, "not factoryd"},
		`{"error":{"code":"refused","reason":null,"message":"no"}}`:                              {exitNoAnswer, "not factoryd"},
		`{"error":{"code":"brand_new","message":"no"}}`:                                          {exitNo, "factory: brand_new: no"},
	} {
		srv, _ := fake(t, http.StatusConflict, "application/json", body)
		code, _, errs := cli(t, connected(t, srv), "device", "revoke", "dv_2")
		if code != want.code || !strings.Contains(errs, want.stderr) {
			t.Errorf("%s: exit %d, %q; want %d, %q", body, code, errs, want.code, want.stderr)
		}
	}
}
