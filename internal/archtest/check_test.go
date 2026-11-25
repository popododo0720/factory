package archtest

import (
	"strings"
	"testing"
)

// Each rule fails on the mistake it exists for, and passes the allowed form.
func TestCheckCatchesEachRule(t *testing.T) {
	cases := []struct {
		name  string
		file  string
		src   string
		wants string // "" = allowed
	}{
		{"domain imports another package", "internal/domain/x.go",
			"package domain\nimport _ \"github.com/popododo0720/factory/proto/adapter\"\n", "may import only the standard library"},
		{"domain imports a module", "internal/domain/x.go",
			"package domain\nimport _ \"gopkg.in/yaml.v3\"\n", "may import only the standard library"},
		{"domain imports stdlib", "internal/domain/x.go",
			"package domain\nimport _ \"encoding/json\"\n", ""},
		{"proto/adapter imports internal", "proto/adapter/x.go",
			"package adapter\nimport _ \"github.com/popododo0720/factory/internal/domain\"\n", "may import only the standard library"},
		{"fakeadapter imports its own subtree", "proto/adapter/fakeadapter/main.go",
			"package main\nimport _ \"github.com/popododo0720/factory/proto/adapter\"\n", ""},
		{"store imports kubernetes", "internal/store/x.go",
			"package store\nimport _ \"k8s.io/client-go/kubernetes\"\n", "only internal/compute may import Kubernetes"},
		{"controller-runtime outside compute", "cmd/factoryd/main.go",
			"package main\nimport _ \"sigs.k8s.io/controller-runtime\"\n", "only internal/compute may import Kubernetes"},
		{"compute imports kubernetes", "internal/compute/x.go",
			"package compute\nimport _ \"k8s.io/client-go/kubernetes\"\n", ""},
		{"go under harness", "harness/pi/keeper.go",
			"package pi\n", "Go file under harness/"},
		{"if harness == pi", "internal/runner/x.go",
			"package runner\nfunc f(harness string) bool { if harness == \"pi\" { return true }; return false }\n", "must not branch on a harness name"},
		{"field compared reversed", "internal/api/x.go",
			"package api\ntype A struct{ Harness string }\nfunc f(a A) bool { return \"claude-code\" != a.Harness }\n", "must not branch on a harness name"},
		{"switch on harness", "internal/compute/x.go",
			"package compute\nfunc f(h struct{ Harness string }) { switch h.Harness { case \"pi\": } }\n", "must not branch on a harness name"},
		{"literal HarnessName", "internal/gateway/x.go",
			"package gateway\ntype HarnessName string\nvar x = HarnessName(\"pi\")\n", "must not branch on a harness name"},
		{"harness compared with a variable", "internal/api/x.go",
			"package api\nfunc f(a, b string) bool { harness := a; return harness == b }\n", ""},
		{"harness compared with empty", "internal/domain/x.go",
			"package domain\nfunc f(harness string) bool { return harness == \"\" }\n", ""},
		{"test fixtures may name harnesses", "internal/domain/x_test.go",
			"package domain\nfunc f(harness string) bool { return harness == \"pi\" }\n", ""},
	}
	for _, c := range cases {
		got := check(map[string][]byte{c.file: []byte(c.src)})
		switch {
		case c.wants == "" && len(got) != 0:
			t.Errorf("%s: flagged %v", c.name, got)
		case c.wants != "" && (len(got) != 1 || !strings.Contains(got[0], c.wants)):
			t.Errorf("%s: got %v, want one message with %q", c.name, got, c.wants)
		}
	}
}
