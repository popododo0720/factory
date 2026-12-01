package main

import (
	"strings"
	"testing"
)

func TestAgents(t *testing.T) {
	const good = `{"harnesses":{},"cluster":{"namespace":"tenant-agents","workspace":{"size":"1Gi"}}}`
	for _, c := range []struct {
		name, in, want string // want: the namespace, or a part of the error
	}{
		{"one object", good, "tenant-agents"},
		{"after the object, whitespace", good + "\n", "tenant-agents"},
		// review #103 r2: what jq took
		{"a second object", `{"cluster":{"namespace":"factory"}}` + good, "data after the object"},
		{"namespace twice", `{"cluster":{"namespace":"factory","namespace":"tenant-agents"}}`, "a key twice"},
		{"cluster twice", `{"cluster":{"namespace":"a"},"cluster":{"namespace":"tenant-agents"}}`, "a key twice"},
		{"a key twice deeper", `{"cluster":{"namespace":"tenant-agents","workspace":{"size":"1","size":"2"}}}`, "a key twice"},
		{"Namespace", `{"cluster":{"Namespace":"tenant-agents"}}`, "want a string"},
		// review #103 r1: what the shell dropped
		{"a newline", `{"cluster":{"namespace":"\n"}}`, "want a namespace name"},
		{"a name and a newline", `{"cluster":{"namespace":"tenant\n"}}`, "want a namespace name"},
		{"empty", `{"cluster":{"namespace":""}}`, "want a namespace name"},
		{"capitals", `{"cluster":{"namespace":"Tenant"}}`, "want a namespace name"},
		{"64 letters", `{"cluster":{"namespace":"` + strings.Repeat("a", 64) + `"}}`, "want a namespace name"},
		{"63 letters", `{"cluster":{"namespace":"` + strings.Repeat("a", 63) + `"}}`, strings.Repeat("a", 63)},
		{"the server's", `{"cluster":{"namespace":"factory"}}`, "the server's own namespace"},
		{"a number", `{"cluster":{"namespace":3}}`, "want a string"},
		// review #103 r3: a raw NUL, which the shell drops from a variable
		{"a raw NUL", "{\"cluster\":{\"namespace\":\"tenant\x00-agents\"}}", "want one JSON object: malformed"},
		{"no cluster", `{"harnesses":{}}`, "no cluster"},
		{"cluster not an object", `{"cluster":"tenant-agents"}`, "cluster: want an object"},
		{"a lone surrogate", `{"cluster":{"namespace":"tenant-agents","x":"\ud800"}}`, "want one JSON object"},
		{"not UTF-8", "{\"cluster\":{\"namespace\":\"tenant-agents\",\"x\":\"\xff\"}}", "not valid UTF-8"},
		{"not an object", `["tenant-agents"]`, "want one JSON object"},
	} {
		got, err := agents([]byte(c.in), "factory")
		ok := label.MatchString(c.want) // a namespace is wanted, not an error
		switch {
		case ok && (err != nil || got != c.want):
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		case !ok && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %q, %v; want an error with %q", c.name, got, err, c.want)
		}
	}
}

func TestHarness(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"the first by name", `{"harnesses":{"pi":{},"fake":{}}}`, "fake"},
		{"none", `{"harnesses":{}}`, "at least one harness"},
		{"not an object", `{"harnesses":["fake"]}`, "at least one harness"},
		{"a name twice", `{"harnesses":{"pi":{},"pi":{}}}`, "a key twice"},
		{"harnesses twice", `{"harnesses":{"pi":{}},"harnesses":{"fake":{}}}`, "a key twice"},
		{"a second object", `{"harnesses":{"pi":{}}}{"harnesses":{"fake":{}}}`, "data after the object"},
		{"an empty name", `{"harnesses":{"":{}}}`, "without a name"},
		// review #103 r3: kept whole, or refused
		{"a newline at the end", `{"harnesses":{"a\n":{}}}`, "a\n"},
		{"a NUL", `{"harnesses":{"a\u0000":{}}}`, "with a NUL"},
		{"a raw NUL", "{\"harnesses\":{\"a\x00\":{}}}", "malformed"},
		{"4096 bytes", `{"harnesses":{"` + strings.Repeat("h", 4096) + `":{}}}`, strings.Repeat("h", 4096)},
		{"4097 bytes", `{"harnesses":{"` + strings.Repeat("h", 4097) + `":{}}}`, "longer than 4096 bytes"},
	} {
		got, err := harness([]byte(c.in))
		ok := !strings.Contains(c.want, " ") && c.want != "malformed"
		switch {
		case ok && (err != nil || got != c.want):
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		case !ok && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %q, %v; want an error with %q", c.name, got, err, c.want)
		}
	}
}
