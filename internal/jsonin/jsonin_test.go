package jsonin

import (
	"strings"
	"testing"
)

func TestObject(t *testing.T) {
	for _, ok := range []string{
		`{}`, ` {"a":1} `, `{"a":{"b":[{"c":1},{"c":2}]},"B":"x"}`, `{"a":"😀 é \\u0041"}`, `{"a":"é😀"}`,
		`{"a":"\"\\"}`, `{"A":1,"a":2}`,
		`{"a":{"b":[1e1000,-1e-1000,123456789012345678901234567890]}}`,
	} {
		if f, err := Object([]byte(ok)); err != nil || f == nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for bad, want := range map[string]string{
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
	} {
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
