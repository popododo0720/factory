// Package archtest checks the dependency rules of docs module-map.md
// ("의존 방향") on every Go file in the repository, so a reviewer never has to.
//
//   - internal/domain and proto/adapter import only the standard library (and
//     their own subtree);
//   - only internal/compute imports a Kubernetes client;
//   - harness/ holds no Go: a harness plugin is built from proto/adapter/SPEC.md
//     and the JSON Schema alone;
//   - no server code branches on a harness name (`if harness == "pi"`).
//
// Test files are exempt from the import and harness-name rules: fixtures name
// harnesses, and tests may use helpers.
package archtest

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/popododo0720/factory"

// stdlibOnly: packages under these directories import only the standard
// library and their own subtree.
var stdlibOnly = []string{"internal/domain", "proto/adapter"}

// kubernetesOnlyIn is the one directory that may import a Kubernetes client.
const kubernetesOnlyIn = "internal/compute"

// noGoIn holds plugins written against the spec, not against Go packages.
const noGoIn = "harness"

func TestDependencyRules(t *testing.T) {
	root := repoRoot(t)
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Skip what the go tool skips: vendor, testdata, "." and "_"
			// directories, and nested modules (docs/design keeps the sketches
			// in a module of their own, so they are never built).
			name := d.Name()
			if path != root && (name == "vendor" || name == "testdata" || name == "node_modules" ||
				strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = src
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no Go files found; repoRoot is wrong")
	}
	for _, v := range check(files) {
		t.Error(v)
	}
}

// check returns one message per broken rule. Each message says how to fix it.
func check(files map[string][]byte) []string {
	var out []string
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		dir := filepath.ToSlash(filepath.Dir(name))
		if under(dir, noGoIn) {
			out = append(out, fmt.Sprintf("%s: Go file under %s/. A harness plugin is built from proto/adapter/SPEC.md and schema/ only (module-map.md); write it in the harness's own language, or move shared Go code to proto/adapter.", name, noGoIn))
			continue
		}
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: does not parse: %v", name, err))
			continue
		}
		for _, im := range f.Imports {
			path, _ := strconv.Unquote(im.Path.Value)
			if v := checkImport(dir, path); v != "" {
				out = append(out, fmt.Sprintf("%s:%d: %s", name, fset.Position(im.Pos()).Line, v))
			}
		}
		for _, v := range harnessBranches(fset, f) {
			out = append(out, name+":"+v)
		}
	}
	return out
}

func checkImport(dir, path string) string {
	for _, p := range stdlibOnly {
		if !under(dir, p) || isStdlib(path) || under(path, module+"/"+p) {
			continue
		}
		return fmt.Sprintf("%s imports %s, but %s may import only the standard library (module-map.md). Move the code that needs it out of %s, or pass the value in from the caller.", dir, path, p, p)
	}
	if isKubernetes(path) && !under(dir, kubernetesOnlyIn) {
		return fmt.Sprintf("%s imports %s, but only %s may import Kubernetes (module-map.md). Put the call behind a function in %s and call that.", dir, path, kubernetesOnlyIn, kubernetesOnlyIn)
	}
	return ""
}

// harnessBranches finds comparisons and switches of a harness value against a
// string literal, and literal HarnessName conversions. Behaviour that differs
// per harness belongs in the chart values or in the adapter, never in a branch.
func harnessBranches(fset *token.FileSet, f *ast.File) []string {
	const fix = "the server must not branch on a harness name (module-map.md). Put what differs in the harness's chart values or in its adapter, and read it from there."
	var out []string
	report := func(n ast.Node, what string) {
		out = append(out, fmt.Sprintf("%d: %s: %s", fset.Position(n.Pos()).Line, what, fix))
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr:
			if n.Op != token.EQL && n.Op != token.NEQ {
				return true
			}
			if (isString(n.X) && mentionsHarness(fset, n.Y)) || (isString(n.Y) && mentionsHarness(fset, n.X)) {
				report(n, "compares a harness with "+text(fset, n))
			}
		case *ast.SwitchStmt:
			if n.Tag == nil || !mentionsHarness(fset, n.Tag) {
				return true
			}
			for _, s := range n.Body.List {
				for _, e := range s.(*ast.CaseClause).List {
					if isString(e) {
						report(e, "switches on "+text(fset, n.Tag)+" with case "+text(fset, e))
					}
				}
			}
		case *ast.CallExpr:
			if len(n.Args) == 1 && isString(n.Args[0]) && strings.HasSuffix(text(fset, n.Fun), "HarnessName") {
				report(n, "names a harness in code: "+text(fset, n))
			}
		}
		return true
	})
	return out
}

// isString: a non-empty string literal. Comparing with "" asks whether a
// harness was given, which names none.
func isString(e ast.Expr) bool {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return false
	}
	v, err := strconv.Unquote(l.Value)
	return err == nil && v != ""
}

func mentionsHarness(fset *token.FileSet, e ast.Expr) bool {
	return strings.Contains(strings.ToLower(text(fset, e)), "harness")
}

func text(fset *token.FileSet, n ast.Node) string {
	var b bytes.Buffer
	printer.Fprint(&b, fset, n)
	return b.String()
}

func under(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

// isStdlib: standard library paths have no dot in their first element.
func isStdlib(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

func isKubernetes(path string) bool {
	return under(path, "k8s.io") || under(path, "sigs.k8s.io")
}

func repoRoot(t *testing.T) string {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above " + dir)
		}
		dir = parent
	}
}
