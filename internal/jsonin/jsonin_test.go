package jsonin

import (
	"slices"
	"strings"
	"testing"
)

var goodObjects = []string{
	`{}`, ` {"a":1} `, `{"a":{"b":[{"c":1},{"c":2}]},"B":"x"}`, `{"a":"😀 é \\u0041"}`, `{"a":"é😀"}`,
	`{"a":"\"\\"}`, `{"A":1,"a":2}`,
	`{"a":{"b":[1e1000,-1e-1000,123456789012345678901234567890]}}`,
}

var badObjects = map[string]string{
	"{\"a\":\"\xff\"}":                "UTF-8",
	"{\"\xc3\":1}":                    "UTF-8",
	`{"a":"\ud800"}`:                  "surrogate",
	`{"a":"\udc00"}`:                  "surrogate",
	`{"a":"\ud800A"}`:                 "surrogate",
	`{"a":"\ud800\u0041"}`:            "surrogate",
	`{"a":"\ud800\ud800"}`:            "surrogate",
	`{"a":"\ud800\\udc00"}`:           "surrogate",
	`{"a":"\ud800xudc00"}`:            "surrogate",
	`{"a":"\ud800x"}`:                 "surrogate",
	`{"\ud800":1}`:                    "surrogate",
	`{"a":1,"a":2}`:                   "twice",
	`{"a":{"b":1,"b":2}}`:             "twice",
	`{"x":[{"b":1,"b":2}]}`:           "twice",
	`{"x":{"y":{"z":{"q":1,"q":1}}}}`: "twice",
	`[]`:                              "object",
	`{"a":1} {}`:                      "after",
	`{"a":}`:                          "malformed",
	``:                                "object",
}

func TestObject(t *testing.T) {
	for _, ok := range goodObjects {
		if f, err := Object([]byte(ok)); err != nil || f == nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for bad, want := range badObjects {
		_, err := Object([]byte(bad))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %s", bad, err, want)
		}
	}
	f, _ := Object([]byte(`{"Name":1,"name":2}`))
	if string(f["name"]) != "2" || string(f["Name"]) != "1" || len(f) != 2 {
		t.Errorf("keys are exact: %v", f)
	}
}

// Check refuses what Object refuses (but "not an object"), for any value,
// and takes any well-formed value.
func TestCheck(t *testing.T) {
	for _, ok := range append(slices.Clone(goodObjects), `[]`, ` 1 `, `"x"`, `null`, `[{"a":1},{"a":1}]`, `"\ud83d\ude00"`) {
		if err := Check([]byte(ok)); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	bads := map[string]string{`[{"a":1,"a":2}]`: "twice", `1 2`: "after", `[1,]`: "malformed", ``: "malformed", "[\"\xff\"]": "UTF-8", `["\udc00"]`: "surrogate"}
	for bad, want := range badObjects {
		if want != "object" {
			bads[bad] = want
		}
	}
	for bad, want := range bads {
		if err := Check([]byte(bad)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", bad, err, want)
		}
		if err := Check([]byte(bad)); err != nil && strings.Contains(err.Error(), "\xff") {
			t.Errorf("%q: the error repeats the data", bad)
		}
	}
}
