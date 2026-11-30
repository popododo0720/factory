package openapidoc

import (
	"strings"
	"testing"
)

// openapi.yaml is one whole document of string keys that all have a value.
func TestTheDocumentIsWhole(t *testing.T) {
	Load(t)
}

// What parse refuses, at any depth (review #68 r1, #72 r1).
func TestParse(t *testing.T) {
	for doc, want := range map[string]string{
		"a: { b: c }\n":                                "",
		"a: { description: English, for logs. }":       `key "for logs." has no value`,
		"a:\n  b:\n    c:\n":                           `key "c" has no value`,
		"a: [ { x: 1, y } ]\n":                         `key "y" has no value`,
		"a: 1\n---\nb: [\n":                            "more than one document",
		"a: 1\n---\nb: 2\n":                            "more than one document",
		"a:\n  x-ext:\n    1: v\n":                     `key "1" is not a string`,
		"a:\n  x-ext:\n    1:\n":                       `key "1" is not a string`,
		"a: { true: v }\n":                             `key "true" is not a string`,
		"a: [ { ? [k] : v } ]\n":                       "is not a string",
		"a: b: c\n":                                    "mapping values are not allowed",
		"x-test-values: [&n null]\nx-test-alias: *n\n": "anchor or alias", // review #72 r2: a null through an alias
		"a: &x { b: 1 }\nc: *x\n":                      "anchor or alias",
		"a: { <<: *x }\n":                              "unknown anchor",
	} {
		_, err := parse([]byte(doc))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: %v, want %q", doc, err, want)
		}
	}
}
