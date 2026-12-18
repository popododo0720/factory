package archtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// domainTypes is the part of internal/domain the fixtures need.
const domainTypes = "package domain\n\ntype HarnessName string\n"

// fixture writes a throwaway module with this module's path, internal/domain
// included, plus the given files, and returns its root.
func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	all := map[string]string{
		"go.mod":                  "module " + module + "\n\ngo 1.27.4\n",
		"internal/domain/d.go":    domainTypes,
		"cmd/factoryd/main.go":    "package main\n\nfunc main() {}\n",
		"proto/adapter/a.go":      "package adapter\n",
		"proto/adapter/fake/f.go": "package fake\n\nimport _ \"" + module + "/proto/adapter\"\n",
	}
	for k, v := range files {
		all[k] = v
	}
	for name, src := range all {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// Each rule fails on the mistake it exists for, and passes the allowed form.
func TestCheckCatchesEachRule(t *testing.T) {
	const runner = "internal/runner/r.go"
	const useRunner = "package main\n\nimport _ \"" + module + "/internal/runner\"\n\nfunc main() {}\n"
	cases := []struct {
		name  string
		files map[string]string
		wants string // "" = allowed
	}{
		{"domain imports another package", map[string]string{
			"internal/domain/x.go": "package domain\n\nimport _ \"" + module + "/proto/adapter\"\n"},
			"may import only the standard library"},
		{"domain imports a local module that looks like stdlib", map[string]string{
			"go.mod":               "module " + module + "\n\ngo 1.27.4\n\nrequire localmod v0.0.0\n\nreplace localmod => ./localmod\n",
			"localmod/go.mod":      "module localmod\n\ngo 1.27.4\n",
			"localmod/lib/lib.go":  "package lib\n",
			"internal/domain/x.go": "package domain\n\nimport _ \"localmod/lib\"\n"},
			"may import only the standard library"},
		{"domain imports stdlib", map[string]string{
			"internal/domain/x.go": "package domain\n\nimport _ \"encoding/json\"\n"}, ""},
		{"proto/adapter imports internal", map[string]string{
			"proto/adapter/x.go": "package adapter\n\nimport _ \"" + module + "/internal/domain\"\n"},
			"may import only the standard library"},
		{"go file under harness", map[string]string{
			"harness/pi/keeper.go": "package pi\n"}, "Go under harness/"},
		{"go module under harness", map[string]string{
			"harness/example/go.mod":  "module example\n\ngo 1.27.4\n",
			"harness/example/main.go": "package main\n\nfunc main() {}\n"}, "Go under harness/"},
		{"if harness == pi", map[string]string{
			runner: "package runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n"},
			"must not branch on a harness name"},
		{"HarnessName against a named constant", map[string]string{
			runner: "package runner\n\nimport \"" + module + "/internal/domain\"\n\nconst pi = \"pi\"\n\ntype C struct{ Harness domain.HarnessName }\n\nfunc F(c C) bool { return c.Harness == pi }\n"},
			"must not branch on a harness name"},
		{"switch with a named case", map[string]string{
			runner: "package runner\n\nimport \"" + module + "/internal/domain\"\n\nconst pi domain.HarnessName = \"pi\"\n\nfunc F(h domain.HarnessName) int {\n\tswitch h {\n\tcase pi:\n\t\treturn 1\n\t}\n\treturn 0\n}\n"},
			"switches on a harness"},
		{"parenthesised literal, reversed", map[string]string{
			runner: "package runner\n\ntype A struct{ Harness string }\n\nfunc F(a A) bool { return (\"claude-code\") != a.Harness }\n"},
			"must not branch on a harness name"},
		{"strings.EqualFold", map[string]string{
			runner: "package runner\n\nimport (\n\t\"strings\"\n\n\t\"" + module + "/internal/domain\"\n)\n\nfunc F(h domain.HarnessName) bool { return strings.EqualFold(string(h), \"PI\") }\n"},
			"strings.EqualFold"},
		{"literal HarnessName", map[string]string{
			runner: "package runner\n\nimport \"" + module + "/internal/domain\"\n\nvar X = domain.HarnessName(\"pi\")\n"},
			"names a harness in code"},
		{"underscore package imported by the server", map[string]string{
			"internal/_adapter/a.go": "package adapter\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			"cmd/factoryd/main.go":   "package main\n\nimport _ \"" + module + "/internal/_adapter\"\n\nfunc main() {}\n"},
			"must not branch on a harness name"},
		{"alias of HarnessName", map[string]string{
			runner: "package runner\n\nimport \"" + module + "/internal/domain\"\n\ntype Name = domain.HarnessName\n\nfunc F(n Name) bool { return n == \"pi\" }\n"},
			"compares a harness with a name"},
		{"alias conversion", map[string]string{
			runner: "package runner\n\nimport \"" + module + "/internal/domain\"\n\ntype Name = domain.HarnessName\n\nvar X = Name(\"pi\")\n"},
			"names a harness in code"},
		{"file behind a build tag, with the caller's -tags", map[string]string{
			"internal/runner/desktop.go": "//go:build desktop\n\npackage runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			runner:                       "package runner\n"},
			"must not branch on a harness name"},
		{"windows-only file, with the caller's GOOS", map[string]string{
			"internal/runner/r_windows.go": "package runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			runner:                         "package runner\n"},
			"must not branch on a harness name"},
		{"a GOOS and a tag together", map[string]string{
			"internal/runner/desktop_windows.go": "//go:build desktop\n\npackage runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			runner:                               "package runner\n"},
			"GOOS=windows GOARCH=amd64 -tags desktop"},
		{"two tags together", map[string]string{
			"internal/runner/combined.go":    "//go:build desktop && integration\n\npackage runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			"internal/runner/integration.go": "//go:build integration\n\npackage runner\n",
			runner:                           "package runner\n"},
			"-tags desktop,integration"},
		{"purego is a tag too", map[string]string{
			"internal/runner/fast_windows.go": "//go:build purego\n\npackage runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			runner:                            "package runner\n"},
			"GOOS=windows GOARCH=amd64 -tags purego"},
		{"legacy +build line", map[string]string{
			"internal/runner/legacy.go": "// +build legacydesktop\n\npackage runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			runner:                      "package runner\n"},
			"-tags legacydesktop"},
		{"a file no checked platform builds", map[string]string{
			"internal/runner/r_plan9.go": "package runner\n",
			runner:                       "package runner\n"},
			"internal/runner/r_plan9.go: built under none of the settings"},
		{"not ignore and a tag", map[string]string{
			"internal/runner/d.go": "//go:build !ignore && desktop\n\npackage runner\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			runner:                 "package runner\n"},
			"-tags desktop"},
		{"tagged file in an imported underscore package", map[string]string{
			"internal/_adapter/a.go": "package adapter\n",
			"internal/_adapter/d.go": "//go:build desktop\n\npackage adapter\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			"cmd/factoryd/main.go":   "package main\n\nimport _ \"" + module + "/internal/_adapter\"\n\nfunc main() {}\n"},
			"internal/_adapter/d.go:5: compares a harness with a name"},
		{"normalised before comparing", map[string]string{
			runner: "package runner\n\nimport \"strings\"\n\nfunc F(harness string) bool { return strings.ToLower(harness) == \"pi\" }\n"},
			"compares a harness with a name"},
		{"parenthesised strings.EqualFold", map[string]string{
			runner: "package runner\n\nimport \"strings\"\n\nfunc F(harness string) bool { return (strings.EqualFold)(harness, \"pi\") }\n"},
			"strings.EqualFold"},
		{"towire imports the store", map[string]string{
			"internal/store/s.go":  "package store\n",
			"internal/towire/t.go": "package towire\n\nimport _ \"" + module + "/internal/store\"\n"},
			"internal/towire may import only the standard library and internal/domain, proto/api"},
		{"towire imports domain, proto/api and stdlib", map[string]string{
			"proto/api/a.go":       "package api\n",
			"internal/towire/t.go": "package towire\n\nimport (\n\t_ \"fmt\"\n\n\t_ \"" + module + "/internal/domain\"\n\t_ \"" + module + "/proto/api\"\n)\n"}, ""},
		{"compute imports the store", map[string]string{
			"internal/store/s.go":   "package store\n",
			"internal/compute/c.go": "package compute\n\nimport _ \"" + module + "/internal/store\"\n"},
			"internal/compute imports only the standard library, a Kubernetes client"},
		{"compute imports the public api", map[string]string{
			"proto/api/a.go":        "package api\n",
			"internal/compute/c.go": "package compute\n\nimport _ \"" + module + "/proto/api\"\n"},
			"internal/compute imports only the standard library, a Kubernetes client"},
		{"compute imports another module", map[string]string{
			"internal/compute/c.go": "package compute\n\nimport _ \"github.com/google/uuid\"\n"},
			"internal/compute imports only the standard library, a Kubernetes client"},
		{"compute names the runtime", map[string]string{
			"internal/compute/c.go": "package compute\n\nconst RuntimeClass = \"Kata\"\n"},
			"internal/compute/c.go: names \"kata\""},
		{"compute's test names the runtime", map[string]string{
			"internal/compute/c.go":      "package compute\n",
			"internal/compute/c_test.go": "package compute\n\n// kata-qemu\n"},
			"internal/compute/c_test.go: names \"kata\""},
		// stage 3 module-map rule 4: claims are only created.
		{"compute creates a claim", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nfunc F(c R) error { return c.Post().Namespace(\"ns\").Resource(\"persistentvolumeclaims\").Body(1).Do().Error() }\n"}, ""},
		{"compute creates a claim inside a call", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nfunc F(c R) error { return g(c.Post().Namespace(\"ns\").Resource(\"persistentvolumeclaims\").Body(1).Do().Error()) }\n\nfunc g(err error) error { return err }\n"}, ""},
		{"compute deletes a claim", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nfunc F(c R) error { return c.Delete().Namespace(\"ns\").Resource(\"persistentvolumeclaims\").Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute reads a claim", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nfunc F(c R) error { return c.Get().Namespace(\"ns\").Resource(\"persistentvolumeclaims\").Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute posts to a named claim", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nfunc F(c R) error { return c.Post().Namespace(\"ns\").Resource(\"persistentvolumeclaims\").Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute keeps a claim request", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nfunc F(c R) error {\n\tr := c.Post().Namespace(\"ns\").Resource(\"persistentvolumeclaims\")\n\treturn r.Name(\"x\").Do().Error()\n}\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute passes a claim request on", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nfunc F(c R) error { return g(c.Post().Namespace(\"ns\").Resource(\"persistentvolumeclaims\")) }\n\nfunc g(r R) error { return r.Delete().Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute names the claims resource", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error }\n\nconst r = \"persistentvolumeclaims\"\n\nfunc F(c R) error { return c.Post().Namespace(\"ns\").Resource(r).Body(1).Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute deletes a claim named by an escape", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R }\n\nfunc F(c R) error { return c.Delete().Namespace(\"ns\").Resource(\"persistent\\x76olumeclaims\").Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute deletes a claim named by a sum of constants", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R }\n\nconst a, b = \"persistent\", \"volumeclaims\"\n\nfunc F(c R) error { return c.Delete().Namespace(\"ns\").Resource(a + b).Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute makes a claim kind of constants", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R }\n\ntype kind string\n\nfunc F(c R) error { return c.Delete().Namespace(\"ns\").Resource(string(kind(\"persistent\" + \"volumeclaims\"))).Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: names the resource persistentvolumeclaims outside a create"},
		{"compute asks for a resource by a variable", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R }\n\nfunc F(c R, r string) error { return c.Delete().Namespace(\"ns\").Resource(r).Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: asks for a resource that is not a constant"},
		{"compute builds a path", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R }\n\nfunc F(c R, r string) error { return c.Delete().AbsPath(\"/api/v1/namespaces/ns/\", r).Do().Error() }\n"},
			"internal/compute/c.go: builds a request path by hand (AbsPath)"},
		{"compute deletes pods named by a constant", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R; Prefix(...string) R }\n\nfunc F(c R) error { return c.Delete().Namespace(\"ns\").Resource(\"pods\").Name(\"x\").Do().Error() }\n"}, ""},
		{"compute takes Resource as a value", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R; Prefix(...string) R }\n\nfunc F(c R, r string) error { res := c.Delete().Namespace(\"ns\").Resource; return res(r).Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: takes Resource other than to call it with one resource"},
		{"compute asks for a resource made of variables", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R; Prefix(...string) R }\n\ntype kind string\n\nvar a, b kind = \"persistent\", \"volumeclaims\"\n\nfunc F(c R) error { return c.Delete().Namespace(\"ns\").Resource(string(a + b)).Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: asks for a resource that is not a constant of [pods secrets persistentvolumeclaims nodes]"},
		{"compute asks for a resource the Role does not give", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R; Prefix(...string) R }\n\nfunc F(c R) error { return c.Delete().Namespace(\"ns\").Resource(\"configmaps\").Name(\"x\").Do().Error() }\n"},
			"internal/compute/c.go: asks for a resource that is not a constant of"},
		{"compute builds a path by a prefix", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype R interface{ Post() R; Get() R; Delete() R; Namespace(string) R; Resource(string) R; Name(string) R; Body(any) R; Do() R; Error() error; AbsPath(...string) R; Prefix(...string) R }\n\nfunc F(c R) error { return c.Delete().Prefix(\"namespaces\", \"ns\").Do().Error() }\n"},
			"internal/compute/c.go: builds a request path by hand (Prefix)"},
		{"compute uses a typed claim client", map[string]string{
			"internal/compute/c.go": "package compute\n\ntype C interface{ PersistentVolumeClaims(string) P }\ntype P interface{ Create() error }\n\nfunc F(c C) error { return c.PersistentVolumeClaims(\"ns\").Create() }\n"},
			"internal/compute/c.go: uses a typed claim client"},
		{"compute's test reads a claim", map[string]string{
			"internal/compute/c.go":      "package compute\n",
			"internal/compute/c_test.go": "package compute\n\ntype C interface{ PersistentVolumeClaims(string) P }\ntype P interface{ Get() error }\n\nfunc f(c C) error { return c.PersistentVolumeClaims(\"ns\").Get() }\n"}, ""},
		{"control imports compute", map[string]string{
			"internal/compute/c.go": "package compute\n",
			"internal/control/c.go": "package control\n\nimport _ \"" + module + "/internal/compute\"\n"},
			"internal/control imports none of internal/gateway, internal/api, internal/compute"},
		{"compute imports domain and its own subtree", map[string]string{
			"internal/compute/sub/s.go": "package sub\n",
			"internal/compute/c.go":     "package compute\n\nimport (\n\t_ \"" + module + "/internal/compute/sub\"\n\t_ \"" + module + "/internal/domain\"\n)\n"}, ""},
		// Test builds (review #94 r1-r3, #95 r1): each of these went past a
		// check of the build alone.
		{"a test of compute imports another package of the module", map[string]string{
			"internal/compute/c.go":      "package compute\n",
			"internal/compute/c_test.go": "package compute\n\nimport _ \"" + module + "/proto/adapter\"\n"},
			"internal/compute imports only the standard library, a Kubernetes client"},
		{"a test behind a tag only tests use", map[string]string{
			"internal/compute/c.go":      "package compute\n",
			"internal/compute/c_test.go": "//go:build stage3reviewonly\n\npackage compute\n\nimport _ \"" + module + "/proto/adapter\"\n"},
			"internal/compute imports only the standard library, a Kubernetes client"},
		{"a package only a test imports", map[string]string{
			"internal/control/c.go":       "package control\n",
			"internal/control/c_test.go":  "package control\n\nimport _ \"" + module + "/internal/_reviewhelper\"\n",
			"internal/_reviewhelper/h.go": "package reviewhelper\n\nimport _ \"k8s.io/utils/ptr\"\n"},
			"internal/_reviewhelper imports k8s.io/utils/ptr, but only internal/compute may import a Kubernetes client"},
		{"a testdata package a test imports", map[string]string{
			"internal/control/c.go":                 "package control\n",
			"internal/control/c_test.go":            "package control\n\nimport _ \"" + module + "/internal/control/testdata/helper\"\n",
			"internal/control/testdata/helper/h.go": "package helper\n\nimport _ \"k8s.io/utils/ptr\"\n"},
			"internal/control/testdata/helper imports k8s.io/utils/ptr, but only internal/compute may import a Kubernetes client"},
		{"a go:build line in a block comment is not the constraint", map[string]string{
			"internal/compute/c.go":      "package compute\n",
			"internal/compute/c_test.go": "/*\n//go:build ignore\n*/\n//go:build stage3reviewonly\n\npackage compute\n\nimport _ \"" + module + "/proto/adapter\"\n"},
			"internal/compute imports only the standard library, a Kubernetes client"},
		{"a file behind a block comment's go:build ignore is still a file", map[string]string{
			"internal/store/s.go":       "package store\n",
			"internal/store/s_plan9.go": "/*\n//go:build ignore\n*/\n//go:build plan9\n\npackage store\n"},
			"internal/store/s_plan9.go: built under none of the settings"},
		{"an escaped import path in a tagged test", map[string]string{
			"internal/compute/c.go":      "package compute\n",
			"internal/compute/c_test.go": "//go:build stage3reviewonly\n\npackage compute\n\nimport _ \"\\x67" + module[1:] + "/proto/adapter\"\n"},
			"internal/compute imports only the standard library, a Kubernetes client"},
		{"a test of control imports compute", map[string]string{
			"internal/compute/c.go":      "package compute\n",
			"internal/control/c.go":      "package control\n",
			"internal/control/c_test.go": "package control_test\n\nimport _ \"" + module + "/internal/compute\"\n"},
			"internal/control imports none of internal/gateway, internal/api, internal/compute"},
		{"fvrun imports a package below it", map[string]string{
			"internal/fvrun/main.go":  "package main\n\nimport _ \"" + module + "/internal/fvrun/sub\"\n\nfunc main() {}\n",
			"internal/fvrun/sub/s.go": "package sub\n"},
			"internal/fvrun imports only the standard library, not even a package below it"},
		{"fvrun's test imports the domain", map[string]string{
			"internal/fvrun/main.go":      "package main\n\nfunc main() {}\n",
			"internal/fvrun/main_test.go": "package main\n\nimport _ \"" + module + "/internal/domain\"\n"},
			"internal/fvrun imports only the standard library, not even a package below it"},
		{"a test of factoryd imports a package below fvrun", map[string]string{
			"internal/fvrun/sub/s.go":   "package sub\n",
			"cmd/factoryd/main_test.go": "package main\n\nimport _ \"" + module + "/internal/fvrun/sub\"\n"},
			"but nothing imports internal/fvrun"},
		// database/sql: the store only, and the tests of sqlTestsIn (S3b2).
		{"the loop imports database/sql", map[string]string{
			"internal/control/c.go": "package control\n\nimport _ \"database/sql\"\n"},
			"internal/control imports database/sql, but only internal/store may import database/sql"},
		{"a test of the loop imports database/sql/driver", map[string]string{
			"internal/control/c.go":      "package control\n",
			"internal/control/c_test.go": "package control_test\n\nimport _ \"database/sql/driver\"\n"},
			"internal/control imports database/sql/driver, but only internal/store may import database/sql, tests too"},
		{"the API (not its tests) imports database/sql", map[string]string{
			"internal/api/a.go": "package api\n\nimport _ \"database/sql\"\n"},
			"internal/api imports database/sql, but only internal/store may import database/sql"},
		{"a test of a package below the API imports database/sql", map[string]string{
			"internal/api/sub/s.go":      "package sub\n",
			"internal/api/sub/s_test.go": "package sub\n\nimport _ \"database/sql\"\n"},
			"internal/api/sub imports database/sql, but only internal/store may import database/sql, tests too"},
		{"a package below the store imports database/sql (review #123 r1)", map[string]string{
			"internal/store/helper/h.go": "package helper\n\nimport _ \"database/sql\"\n"},
			"internal/store/helper imports database/sql, but only internal/store may import database/sql"},
		{"a test of a package below the store imports database/sql (review #123 r1)", map[string]string{
			"internal/store/helper/h.go":      "package helper\n",
			"internal/store/helper/h_test.go": "package helper\n\nimport _ \"database/sql\"\n"},
			"internal/store/helper imports database/sql, but only internal/store may import database/sql, tests too"},
		{"the store and the tests of the API, the gateway and the CLI import database/sql", map[string]string{
			"internal/store/s.go":        "package store\n\nimport _ \"database/sql\"\n",
			"internal/store/s_test.go":   "package store\n\nimport _ \"database/sql/driver\"\n",
			"internal/api/a.go":          "package api\n",
			"internal/api/a_test.go":     "package api_test\n\nimport _ \"database/sql\"\n",
			"internal/gateway/g.go":      "package gateway\n",
			"internal/gateway/g_test.go": "package gateway\n\nimport _ \"database/sql\"\n",
			"cmd/factory/main.go":        "package main\n\nfunc main() {}\n",
			"cmd/factory/main_test.go":   "package main\n\nimport _ \"database/sql\"\n"}, ""},
		// Review #98 r1.
		{"a helper go lists only rebuilt for a test", map[string]string{
			"internal/control/c.go":                 "package control\n",
			"internal/control/c_test.go":            "package control_test\n\nimport _ \"" + module + "/internal/control/testdata/helper\"\n",
			"internal/control/in_test.go":           "package control\n", // so go rebuilds control, and the helper with it
			"internal/control/testdata/helper/h.go": "package helper\n\nimport (\n\t_ \"" + module + "/internal/control\"\n\t_ \"k8s.io/utils/ptr\"\n)\n"},
			"internal/control/testdata/helper imports k8s.io/utils/ptr, but only internal/compute may import a Kubernetes client"},
		{"a package of ours whose path ends in .test", map[string]string{
			"internal/control/c.go":                      "package control\n",
			"internal/control/c_test.go":                 "package control\n\nimport _ \"" + module + "/internal/control/testdata/helper.test\"\n",
			"internal/control/testdata/helper.test/h.go": "package helper\n\nimport _ \"k8s.io/utils/ptr\"\n"},
			"internal/control/testdata/helper.test imports k8s.io/utils/ptr, but only internal/compute may import a Kubernetes client"},
		{"a helper only a test builds branches on a harness", map[string]string{
			"internal/control/c.go":      "package control\n",
			"internal/control/c_test.go": "package control\n\nimport _ \"" + module + "/internal/_reviewh\"\n",
			"internal/_reviewh/h.go":     "package reviewh\n\nimport \"" + module + "/internal/domain\"\n\nfunc F(h domain.HarnessName) bool { return h == \"pi\" }\n"},
			"must not branch on a harness name"},
		// Review #98 r2: a helper is checked in the test build it is part of.
		{"a helper uses what a test file of its package exports", map[string]string{
			"internal/control/c.go":                 "package control\n\nfunc hook() int { return 1 }\n",
			"internal/control/export_test.go":       "package control\n\nvar ReviewHook = hook\n",
			"internal/control/c_test.go":            "package control_test\n\nimport \"" + module + "/internal/control/testdata/helper\"\n\nvar _ = helper.Call\n",
			"internal/control/testdata/helper/h.go": "package helper\n\nimport \"" + module + "/internal/control\"\n\nfunc Call() int { return control.ReviewHook() }\n"}, ""},
		{"such a helper branches on a harness", map[string]string{
			"internal/control/c.go":                 "package control\n\nfunc hook() int { return 1 }\n",
			"internal/control/export_test.go":       "package control\n\nvar ReviewHook = hook\n",
			"internal/control/c_test.go":            "package control_test\n\nimport \"" + module + "/internal/control/testdata/helper\"\n\nvar _ = helper.Call\n",
			"internal/control/testdata/helper/h.go": "package helper\n\nimport (\n\t\"" + module + "/internal/control\"\n\t\"" + module + "/internal/domain\"\n)\n\nfunc Call(h domain.HarnessName) int {\n\tif h == \"pi\" {\n\t\treturn 0\n\t}\n\treturn control.ReviewHook()\n}\n"},
			"must not branch on a harness name"},
		{"a BOM before go:build ignore: never built, not reported", map[string]string{
			"internal/store/s.go": "package store\n",
			"internal/store/x.go": "\uFEFF//go:build ignore\n\npackage store\n\nimport _ \"k8s.io/utils/ptr\"\n"}, ""},
		{"a BOM before a tag: the tag counts", map[string]string{
			"internal/store/s.go": "package store\n",
			"internal/store/x.go": "\uFEFF//go:build t9\n\npackage store\n\nimport _ \"k8s.io/utils/ptr\"\n"},
			"internal/store imports k8s.io/utils/ptr, but only internal/compute may import a Kubernetes client"},
		{"a test may import what its package may, and the YAML reader", map[string]string{
			"internal/compute/c.go":       "package compute\n",
			"internal/compute/c_test.go":  "package compute\n\nimport (\n\t_ \"fmt\"\n\n\t_ \"" + module + "/internal/domain\"\n)\n",
			"internal/openapidoc/o.go":    "package openapidoc\n",
			"internal/control/c.go":       "package control\n",
			"internal/control/c_test.go":  "package control\n\nimport _ \"" + module + "/internal/openapidoc\"\n",
			"internal/fvrun/main.go":      "package main\n\nfunc main() {}\n",
			"internal/fvrun/main_test.go": "package main\n\nimport _ \"os\"\n"}, ""},
		{"klog outside compute", map[string]string{
			"internal/store/s.go": "package store\n\nimport _ \"k8s.io/klog/v2\"\n"},
			"only internal/compute may import a Kubernetes client"},
		{"k8s.io/utils outside compute", map[string]string{
			"internal/store/s.go": "package store\n\nimport _ \"k8s.io/utils/ptr\"\n"},
			"only internal/compute may import a Kubernetes client"},
		{"kubernetes client outside compute", map[string]string{
			"internal/store/s.go": "package store\n\nimport _ \"k8s.io/client-go/kubernetes\"\n"},
			"only internal/compute may import a Kubernetes client"},
		{"runner imports the store", map[string]string{
			"internal/store/s.go": "package store\n",
			runner:                "package runner\n\nimport _ \"" + module + "/internal/store\"\n"},
			"the runner imports none of the server's packages"},
		{"runner main imports the gateway", map[string]string{
			"internal/gateway/g.go":      "package gateway\n",
			"cmd/factory-runner/main.go": "package main\n\nimport _ \"" + module + "/internal/gateway\"\n\nfunc main() {}\n"},
			"the runner imports none of the server's packages"},
		{"control imports the gateway", map[string]string{
			"internal/gateway/g.go": "package gateway\n",
			"internal/control/c.go": "package control\n\nimport _ \"" + module + "/internal/gateway\"\n"},
			"internal/control imports none of internal/gateway, internal/api, internal/compute"},
		{"control imports the api", map[string]string{
			"internal/api/a.go":     "package api\n",
			"internal/control/c.go": "package control\n\nimport _ \"" + module + "/internal/api\"\n"},
			"internal/control imports none of internal/gateway, internal/api, internal/compute"},
		{"the CLI imports an internal package", map[string]string{
			"internal/towire/t.go": "package towire\n",
			"cmd/factory/main.go":  "package main\n\nimport _ \"" + module + "/internal/towire\"\n\nfunc main() {}\n"},
			"the CLI imports only proto/api, proto/adapter, internal/jsonin"},
		{"the CLI imports cmd/factoryd's neighbour", map[string]string{
			"cmd/factory/x/x.go":  "package x\n\nimport _ \"" + module + "/internal/domain\"\n",
			"cmd/factory/main.go": "package main\n\nimport _ \"" + module + "/cmd/factory/x\"\n\nfunc main() {}\n"},
			"the CLI imports only proto/api, proto/adapter, internal/jsonin"},
		{"the runner mints a pod run", map[string]string{
			runner: "package runner\n\ntype S interface{ NewPodRun(string) }\n\nfunc F(s S) { s.NewPodRun(\"a\") }\n", "cmd/factoryd/main.go": useRunner},
			"uses NewPodRun, but only internal/control, internal/api may"},
		{"the gateway writes a pod run to the store", map[string]string{
			"internal/gateway/g.go": "package gateway\n\ntype S interface{ StartPodRun() }\n\nfunc F(s S) { s.StartPodRun() }\n",
			"cmd/factoryd/main.go":  "package main\n\nimport _ \"" + module + "/internal/gateway\"\n\nfunc main() {}\n"},
			"uses StartPodRun, but only internal/api may"},
		{"the gateway hands on a method value that mints", map[string]string{
			"internal/gateway/g.go": "package gateway\n\ntype S interface{ ReplacePodRun() }\n\nfunc F(s S) func() { return s.ReplacePodRun }\n",
			"cmd/factoryd/main.go":  "package main\n\nimport _ \"" + module + "/internal/gateway\"\n\nfunc main() {}\n"},
			"uses ReplacePodRun, but only"},
		{"the loop records a connection", map[string]string{
			"internal/control/c.go": "package control\n\ntype S interface{ RunConnected() }\n\nfunc F(s S) { s.RunConnected() }\n",
			"cmd/factoryd/main.go":  "package main\n\nimport _ \"" + module + "/internal/control\"\n\nfunc main() {}\n"},
			"internal/control/c.go uses RunConnected, but only internal/gateway may (stage 3 module-map rule 12"},
		{"the api hands on a method value that records a connection", map[string]string{
			"internal/api/a.go":    "package api\n\ntype S interface{ RunConnected() }\n\nfunc F(s S) func() { return s.RunConnected }\n",
			"cmd/factoryd/main.go": "package main\n\nimport _ \"" + module + "/internal/api\"\n\nfunc main() {}\n"},
			"internal/api/a.go uses RunConnected, but only internal/gateway may"},
		{"a package below the gateway records a connection", map[string]string{
			"internal/gateway/worker/w.go": "package worker\n\ntype S interface{ RunConnected() }\n\nfunc F(s S) { s.RunConnected() }\n",
			"cmd/factoryd/main.go":         "package main\n\nimport _ \"" + module + "/internal/gateway/worker\"\n\nfunc main() {}\n"},
			"internal/gateway/worker/w.go uses RunConnected, but only internal/gateway may"},
		{"a package below the gateway hands on the method value", map[string]string{
			"internal/gateway/worker/w.go": "package worker\n\ntype S interface{ RunConnected() }\n\nfunc F(s S) func() { return s.RunConnected }\n",
			"cmd/factoryd/main.go":         "package main\n\nimport _ \"" + module + "/internal/gateway/worker\"\n\nfunc main() {}\n"},
			"internal/gateway/worker/w.go uses RunConnected, but only internal/gateway may"},
		{"a package below the loop mints a pod run", map[string]string{
			"internal/control/start/s.go": "package start\n\ntype P interface{ NewPodRun() }\n\nfunc F(p P) { p.NewPodRun() }\n",
			"cmd/factoryd/main.go":        "package main\n\nimport _ \"" + module + "/internal/control/start\"\n\nfunc main() {}\n"},
			"internal/control/start/s.go uses NewPodRun, but only internal/control, internal/api may"},
		// allowed
		{"the gateway records a connection", map[string]string{
			"internal/gateway/g.go": "package gateway\n\ntype R interface{ RunConnected() error }\n\nfunc F(r R) error { return r.RunConnected() }\n",
			"cmd/factoryd/main.go":  "package main\n\nimport _ \"" + module + "/internal/gateway\"\n\nfunc main() {}\n"}, ""},
		{"the loop mints a pod run, factoryd replaces one", map[string]string{
			"internal/control/c.go": "package control\n\ntype P interface{ NewPodRun() }\n\nfunc F(p P) { p.NewPodRun() }\n",
			"cmd/factoryd/main.go":  "package main\n\nimport _ \"" + module + "/internal/control\"\n\ntype S interface{ ReplacePodRun() }\n\nfunc G(s S) { s.ReplacePodRun() }\n\nfunc main() {}\n"}, ""},
		{"the CLI imports the public packages and jsonin", map[string]string{
			"proto/api/a.go":       "package api\n",
			"internal/jsonin/j.go": "package jsonin\n",
			"cmd/factory/main.go":  "package main\n\nimport (\n\t_ \"" + module + "/internal/jsonin\"\n\t_ \"" + module + "/proto/adapter\"\n\t_ \"" + module + "/proto/api\"\n)\n\nfunc main() {}\n"}, ""},
		{"control imports the store and the wire types", map[string]string{
			"internal/store/s.go":      "package store\n",
			"internal/runnerwire/w.go": "package runnerwire\n",
			"internal/control/c.go":    "package control\n\nimport (\n\t_ \"" + module + "/internal/runnerwire\"\n\t_ \"" + module + "/internal/store\"\n)\n"}, ""},
		{"runner imports the wire types", map[string]string{
			"internal/runnerwire/w.go": "package runnerwire\n",
			runner:                     "package runner\n\nimport _ \"" + module + "/internal/runnerwire\"\n", "cmd/factoryd/main.go": useRunner}, ""},
		{"fake adapter imports its own subtree", map[string]string{}, ""},
		{"harness compared with a variable", map[string]string{
			runner: "package runner\n\nfunc F(harness, other string) bool { return harness == other }\n", "cmd/factoryd/main.go": useRunner}, ""},
		{"harness compared with empty", map[string]string{
			runner: "package runner\n\nimport \"" + module + "/internal/domain\"\n\nfunc F(h domain.HarnessName) bool { return h == \"\" }\n"}, ""},
		{"a field that only contains the word", map[string]string{
			runner: "package runner\n\ntype C struct{ HarnessImage string }\n\nfunc F(c C) bool { return c.HarnessImage == \"default\" }\n"}, ""},
		{"a function call that is no conversion", map[string]string{
			runner: "package runner\n\nfunc normalizeHarnessName(s string) string { return s }\n\nvar X = normalizeHarnessName(\"pi\")\n"}, ""},
		{"reshaping a harness for display", map[string]string{
			runner: "package runner\n\nimport \"strings\"\n\nfunc F(harness string) string { return strings.ReplaceAll(harness, \"-\", \" \") }\n"}, ""},
		{"386 sizes, with the caller's GOARCH", map[string]string{
			"internal/runner/r_386.go": "package runner\n\nimport \"unsafe\"\n\nvar pad [4 - unsafe.Sizeof(uintptr(0))]byte\n",
			runner:                     "package runner\n"}, ""},
		// Tags of test files count (S2b): a test behind one is checked too.
		// "ignore" is no tag: nothing builds those files.
		{"tags of test files count; ignore does not", map[string]string{
			"internal/runner/a_test.go": "//go:build t1\n\npackage runner\n",
			"internal/runner/b_test.go": "//go:build t2\n\npackage runner\n",
			"internal/runner/c_test.go": "//go:build t3\n\npackage runner\n",
			"internal/runner/d_test.go": "//go:build t4\n\npackage runner\n",
			"internal/runner/e_test.go": "//go:build ignore\n\npackage runner\n",
			"tools/gen.go":              "//go:build ignore\n\npackage main\n",
			runner:                      "package runner\n"}, ""},
		{"many tags in an underscore package nobody imports", map[string]string{
			"internal/_old/a.go": "//go:build t1\n\npackage old\n",
			"internal/_old/b.go": "//go:build t2\n\npackage old\n",
			"internal/_old/c.go": "//go:build t3\n\npackage old\n",
			"internal/_old/d.go": "//go:build t4\n\npackage old\n",
			"internal/_old/e.go": "//go:build t5\n\npackage old\n",
			runner:               "package runner\n"}, ""},
		{"an underscore package imported only under a tag", map[string]string{
			"internal/_adapter/a.go": "package adapter\n",
			"internal/_adapter/d.go": "//go:build extra\n\npackage adapter\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			"internal/runner/use.go": "//go:build desktop\n\npackage runner\n\nimport _ \"" + module + "/internal/_adapter\"\n",
			runner:                   "package runner\n",
			"cmd/factoryd/main.go":   useRunner},
			"-tags desktop,extra"},
		{"an underscore package nobody imports", map[string]string{
			"internal/_old/o.go": "//go:build desktop\n\npackage old\n\nfunc F(harness string) bool { return harness == \"pi\" }\n",
			runner:               "package runner\n"}, ""},
		{"test files and ignored files may name harnesses", map[string]string{
			"internal/runner/r_test.go":   "package runner\n\nfunc g(harness string) bool { return harness == \"pi\" }\n",
			"internal/runner/_ignored.go": "package runner\n\nfunc h(harness string) bool { return harness == \"pi\" }\n",
			runner:                        "package runner\n"}, ""},
	}
	// The caller's build settings, by case.
	envs := map[string]map[string]string{
		"file behind a build tag, with the caller's -tags": {"GOFLAGS": "-tags=desktop"},
		"windows-only file, with the caller's GOOS":        {"GOOS": "windows", "GOARCH": "amd64"},
		"386 sizes, with the caller's GOARCH":              {"GOARCH": "386"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range envs[c.name] {
				t.Setenv(k, v)
			}
			got, err := check(fixture(t, c.files))
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case c.wants == "" && len(got) != 0:
				t.Errorf("flagged %v", got)
			case c.wants != "" && (len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), c.wants)):
				t.Errorf("got %v, want a message with %q", got, c.wants)
			}
		})
	}
}

// The Kubernetes, WebSocket and YAML rules read import paths only, so it is checked without
// downloading a client.
func TestKubernetesImportRule(t *testing.T) {
	for _, c := range []struct {
		dir, path string
		bad       bool
	}{
		{"internal/store", "k8s.io/client-go/kubernetes", true},
		{"cmd/factoryd", "sigs.k8s.io/controller-runtime/pkg/client", true},
		{"internal/api", "k8s.io/apimachinery/pkg/types", true},
		{"internal/compute", "k8s.io/client-go/kubernetes", false},
		{"internal/compute/apply", "k8s.io/api/core/v1", false},
		{"internal/store", "sigs.k8s.io/yaml", false},
		{"internal/api", "github.com/coder/websocket", true},
		{"internal/runner", "github.com/coder/websocket/wsjson", false},
		{"internal/runnerwire", "github.com/coder/websocket", true},
		{"internal/gateway", "github.com/coder/websocket", false},
		{"internal/gateway/x", "github.com/coder/websocket/wsjson", false},
		{"internal/api", "github.com/coder/websocketx", false},
		{"internal/api", "go.yaml.in/yaml/v3", true},
		{"cmd/factoryd", "go.yaml.in/yaml/v3", true},
		{"internal/openapidoc", "go.yaml.in/yaml/v3", false},
		{"internal/api", "github.com/popododo0720/factory/internal/openapidoc", true},
		{"proto/api", "github.com/popododo0720/factory/internal/openapidoc", true},
	} {
		if got := checkImport(c.dir, c.path, false) != ""; got != c.bad {
			t.Errorf("%s importing %s: flagged=%v", c.dir, c.path, got)
		}
	}
	// A command's whole dependency list, not only its imports (review #72 r1).
	for _, c := range []struct {
		deps []string
		bad  bool
	}{
		{[]string{"fmt", "example.com/other", "go.yaml.in/yaml/v3"}, true},
		{[]string{"github.com/popododo0720/factory/internal/openapidoc"}, true},
		{[]string{"fmt", "sigs.k8s.io/yaml", "github.com/popododo0720/factory/proto/api"}, false},
	} {
		if got := checkBinary("cmd/factoryd", c.deps) != ""; got != c.bad {
			t.Errorf("cmd/factoryd with %v: flagged=%v", c.deps, got)
		}
	}
}
