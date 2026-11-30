package main

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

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
	if readAnswer([]byte(`{"agents":[`+good+`,null]}`), &wire.AgentList{}) {
		t.Error("a null agent in a list")
	}
	if !readAnswer([]byte(`{"agents":[`+good+`,`+good+`]}`), &wire.AgentList{}) {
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
		refusal, _ := fake(t, http.StatusConflict, "application/json", `{"error":{"code":"refused","message":`+bad+`}}`)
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
