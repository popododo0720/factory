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
			"internal/control imports neither internal/gateway nor internal/api"},
		{"control imports the api", map[string]string{
			"internal/api/a.go":     "package api\n",
			"internal/control/c.go": "package control\n\nimport _ \"" + module + "/internal/api\"\n"},
			"internal/control imports neither internal/gateway nor internal/api"},
		// allowed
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
		{"tags of test files do not count", map[string]string{
			"internal/runner/a_test.go": "//go:build t1\n\npackage runner\n",
			"internal/runner/b_test.go": "//go:build t2\n\npackage runner\n",
			"internal/runner/c_test.go": "//go:build t3\n\npackage runner\n",
			"internal/runner/d_test.go": "//go:build t4\n\npackage runner\n",
			"internal/runner/e_test.go": "//go:build t5\n\npackage runner\n",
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

// The Kubernetes and WebSocket rules read import paths only, so it is checked without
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
	} {
		if got := checkImport(c.dir, c.path, false) != ""; got != c.bad {
			t.Errorf("%s importing %s: flagged=%v", c.dir, c.path, got)
		}
	}
}

// The connection-work rule: each mistake it exists for fails, the allowed
// forms pass. The fixture's websocket is a stub module with the real path.
func TestConnWorkRule(t *testing.T) {
	const head = "package gateway\n\nimport (\n\t\"context\"\n\n\t\"github.com/coder/websocket\"\n)\n\n" +
		"type Records interface{ Store(ctx context.Context) error }\n\n" +
		"type conn struct{ ws *websocket.Conn }\n\n" +
		"func (c *conn) do(f func()) bool { f(); return true }\n\n" +
		"type Gateway struct {\n\tst    Records\n\tconns map[string]*conn\n}\n\n"
	gomod := "module " + module + "\n\ngo 1.27.4\n\nrequire github.com/coder/websocket v0.0.0\n\nreplace github.com/coder/websocket => ./wsstub\n"
	stub := map[string]string{
		"go.mod":               gomod,
		"wsstub/go.mod":        "module github.com/coder/websocket\n\ngo 1.27.4\n",
		"wsstub/ws.go":         "package websocket\n\nimport \"context\"\n\ntype Conn struct{}\n\nfunc (*Conn) Write(context.Context, []byte) error { return nil }\n\nfunc (*Conn) Close() error { return nil }\n",
		"cmd/factoryd/main.go": "package main\n\nimport _ \"" + module + "/internal/gateway\"\n\nfunc main() {}\n",
	}
	for _, c := range []struct {
		name, body, wants string // wants "" = allowed
	}{
		{"store in the read loop, outside do (35-r1)",
			"func (g *Gateway) serve(ctx context.Context, c *conn) { _ = g.st.Store(ctx) }\n",
			"stores (Records.Store) outside conn.do, in serve"},
		{"hello before the connection is active (35-r2)",
			"func (g *Gateway) serve(ctx context.Context, c *conn) {\n\tg.write(ctx, c.ws)\n\tc.do(func() { _ = g.st.Store(ctx) })\n}\n\nfunc (g *Gateway) write(ctx context.Context, ws *websocket.Conn) { _ = ws.Write(ctx, nil) }\n",
			"writes to a runner (websocket.Conn.Write) outside conn.do, in write"},
		{"a helper called inside and outside do",
			"func (g *Gateway) a(ctx context.Context, c *conn) { c.do(func() { g.h(ctx) }); g.h(ctx) }\n\nfunc (g *Gateway) h(ctx context.Context) { _ = g.st.Store(ctx) }\n",
			"outside conn.do, in h"},
		{"a helper passed as a value",
			"func (g *Gateway) a(ctx context.Context, c *conn) { f := g.h; c.do(func() { f(ctx) }) }\n\nfunc (g *Gateway) h(ctx context.Context) { _ = g.st.Store(ctx) }\n",
			"outside conn.do, in h"},
		{"work inside do, and in helpers only called there", // allowed
			"func (g *Gateway) a(ctx context.Context, c *conn) {\n\tc.do(func() { _ = g.st.Store(ctx); g.h(ctx, c) })\n}\n\nfunc (g *Gateway) h(ctx context.Context, c *conn) { g.k(ctx, c) }\n\nfunc (g *Gateway) k(ctx context.Context, c *conn) { _ = c.ws.Write(ctx, nil) }\n",
			""},
		// Review #36 r1: only an inline literal that do calls runs under the turn.
		{"a goroutine started inside do",
			"func (g *Gateway) a(ctx context.Context, c *conn) {\n\tc.do(func() { go func() { _ = c.ws.Write(ctx, nil) }() })\n}\n",
			"writes to a runner (websocket.Conn.Write) outside conn.do, in a"},
		{"a do argument evaluated before the turn",
			"func (g *Gateway) a(ctx context.Context, c *conn) { c.do(g.mk(ctx)) }\n\nfunc (g *Gateway) mk(ctx context.Context) func() { _ = g.st.Store(ctx); return func() {} }\n",
			"stores (Records.Store) outside conn.do, in mk"},
		{"a callback made inside do and called after",
			"func (g *Gateway) a(ctx context.Context, c *conn) {\n\tvar f func()\n\tc.do(func() { f = func() { _ = g.st.Store(ctx) } })\n\tf()\n}\n",
			"stores (Records.Store) outside conn.do, in a"},
		{"a method value of Write",
			"func (g *Gateway) a(ctx context.Context, c *conn) {\n\tw := c.ws.Write\n\tc.do(func() { _ = w(ctx, nil) })\n}\n",
			"as a value, so where it runs is not known"},
		{"a method expression outside do",
			"func (g *Gateway) a(ctx context.Context, c *conn) { _ = (*websocket.Conn).Write(c.ws, ctx, nil) }\n",
			"writes to a runner (websocket.Conn.Write) outside conn.do, in a"},
		// Review #38 r1: connections are read only through listedConn.
		{"Tell reads the map itself",
			"func (g *Gateway) Tell(run string) { _ = g.conns[run] }\n",
			"Tell reads Gateway.conns"},
		{"a defer, an immediate call and a method expression inside do", // allowed
			"func (g *Gateway) a(ctx context.Context, c *conn) {\n\tc.do(func() {\n\t\tdefer func() { _ = g.st.Store(ctx) }()\n\t\tfunc() { _ = (*websocket.Conn).Write(c.ws, ctx, nil) }()\n\t})\n}\n",
			""},
		{"the map owners", // allowed
			"func (g *Gateway) listedConn(run string) *conn { return g.conns[run] }\n\nfunc (g *Gateway) add(run string, c *conn) { g.conns[run] = c }\n",
			""},
		{"closing outside do", // allowed
			"func (g *Gateway) a(c *conn) { _ = c.ws.Close() }\n",
			""},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]string{"internal/gateway/g.go": head + c.body}
			for k, v := range stub {
				files[k] = v
			}
			got, err := check(fixture(t, files))
			if err != nil {
				t.Fatal(err)
			}
			all := strings.Join(got, "\n")
			switch {
			case c.wants == "" && len(got) != 0:
				t.Errorf("flagged %v", got)
			case c.wants != "" && !strings.Contains(all, c.wants):
				t.Errorf("got %v, want a message with %q", got, c.wants)
			}
		})
	}
}
