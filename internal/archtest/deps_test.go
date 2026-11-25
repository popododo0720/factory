// Package archtest checks the dependency rules of module-map.md ("의존 방향")
// on the code the go tool actually builds, so a reviewer never has to:
//
//   - internal/domain and proto/adapter import only the standard library (and
//     their own subtree);
//   - only internal/compute imports a Kubernetes client;
//   - harness/ holds no Go at all, not even as a module of its own: a harness
//     plugin is built from proto/adapter/SPEC.md and the JSON Schema alone;
//   - no code branches on a harness name (`if harness == "pi"`).
//
// What is checked: every package of this module that `go list -deps ./...`
// reaches, with the files the go tool compiles for it (so "_x.go", build
// tags and test files are out, and an "_dir" package is in as soon as
// something imports it). harness/ is checked on disk instead.
package archtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const module = "github.com/popododo0720/factory"

// stdlibOnly: packages under these directories import only the standard
// library and their own subtree.
var stdlibOnly = []string{"internal/domain", "proto/adapter"}

// kubernetesOnlyIn is the one directory that may import a Kubernetes client.
const kubernetesOnlyIn = "internal/compute"

// kubernetesClients are the import paths (and everything below them) that
// count as a Kubernetes client. Helpers such as sigs.k8s.io/yaml are not.
var kubernetesClients = []string{
	"k8s.io/client-go",
	"k8s.io/api",
	"k8s.io/apimachinery",
	"sigs.k8s.io/controller-runtime",
}

// noGoIn holds plugins written against the spec, not against Go packages.
const noGoIn = "harness"

// harnessType is the domain's name for a harness.
const harnessType = module + "/internal/domain.HarnessName"

func TestDependencyRules(t *testing.T) {
	msgs, err := check(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		t.Error(m)
	}
}

type listedPackage struct {
	ImportPath string
	Dir        string
	Standard   bool
	GoFiles    []string
	CgoFiles   []string
	Imports    []string
	Export     string
	Module     *struct{ Path string }
	Error      *struct{ Err string }
}

// check returns one message per broken rule in the module at root. Each
// message says how to fix it.
func check(root string) ([]string, error) {
	var out []string

	// harness/: no Go file and no Go module anywhere below it.
	hdir := filepath.Join(root, noGoIn)
	if _, err := os.Stat(hdir); err == nil {
		err := filepath.WalkDir(hdir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && (strings.HasSuffix(path, ".go") || d.Name() == "go.mod") {
				rel, _ := filepath.Rel(root, path)
				out = append(out, fmt.Sprintf("%s: Go under %s/. A harness plugin is built from proto/adapter/SPEC.md and schema/ only (module-map.md); write it in the harness's own language, or move shared Go code to proto/adapter.", filepath.ToSlash(rel), noGoIn))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	pkgs, err := goList(root)
	if err != nil {
		return nil, err
	}
	byPath := map[string]listedPackage{}
	for _, p := range pkgs {
		byPath[p.ImportPath] = p
	}
	lookup := func(path string) (io.ReadCloser, error) {
		p, ok := byPath[path]
		if !ok || p.Export == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(p.Export)
	}

	for _, p := range pkgs {
		if p.Module == nil || p.Module.Path != module {
			continue
		}
		if p.Error != nil {
			out = append(out, fmt.Sprintf("%s: %s", p.ImportPath, p.Error.Err))
			continue
		}
		dir := strings.TrimPrefix(strings.TrimPrefix(p.ImportPath, module), "/")
		for _, im := range p.Imports {
			if v := checkImport(dir, im, byPath[im].Standard); v != "" {
				out = append(out, v)
			}
		}
		msgs, err := harnessBranches(p, lookup)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: cannot type-check, so the harness-name rule was not checked: %v. Make the package build.", dir, err))
			continue
		}
		out = append(out, msgs...)
	}
	sort.Strings(out)
	return out, nil
}

func goList(root string) ([]listedPackage, error) {
	cmd := exec.Command("go", "list", "-e", "-export", "-deps", "-json", "./...")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v: %s", err, stderr.String())
	}
	var pkgs []listedPackage
	dec := json.NewDecoder(bytes.NewReader(raw))
	for dec.More() {
		var p listedPackage
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

// checkImport: standard is what `go list` says about the imported package,
// not a guess from its path.
func checkImport(dir, path string, standard bool) string {
	for _, p := range stdlibOnly {
		if !under(dir, p) || standard || under(path, module+"/"+p) {
			continue
		}
		return fmt.Sprintf("%s imports %s, but %s may import only the standard library (module-map.md). Move the code that needs it out of %s, or pass the value in from the caller.", dir, path, p, p)
	}
	for _, k := range kubernetesClients {
		if under(path, k) && !under(dir, kubernetesOnlyIn) {
			return fmt.Sprintf("%s imports %s, but only %s may import a Kubernetes client (module-map.md). Put the call behind a function in %s and call that.", dir, path, kubernetesOnlyIn, kubernetesOnlyIn)
		}
	}
	return ""
}

// harnessBranches type-checks the package and finds code that decides on a
// particular harness: a harness value compared with, or switched on, a string
// constant (literal or named, in parentheses or not), passed with one to a
// strings function (strings.EqualFold, HasPrefix, …), or a constant converted
// to domain.HarnessName. A harness value is anything of type
// domain.HarnessName, or a string variable or field named exactly "harness".
// Comparing with "" asks whether a harness was given and names none.
func harnessBranches(p listedPackage, lookup importer.Lookup) ([]string, error) {
	const fix = "code must not branch on a harness name (module-map.md). Put what differs in the harness's chart values or in its adapter, and read it from there."
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range append(append([]string(nil), p.GoFiles...), p.CgoFiles...) {
		f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "gc", lookup)}
	if _, err := conf.Check(p.ImportPath, fset, files, info); err != nil {
		return nil, fmt.Errorf("type-check %s: %w", p.ImportPath, err)
	}

	var out []string
	rel := strings.TrimPrefix(strings.TrimPrefix(p.ImportPath, module), "/")
	report := func(n ast.Node, what string) {
		pos := fset.Position(n.Pos())
		out = append(out, fmt.Sprintf("%s/%s:%d: %s: %s", rel, filepath.Base(pos.Filename), pos.Line, what, fix))
	}
	isConst := func(e ast.Expr) bool {
		tv := info.Types[e]
		return tv.Value != nil && tv.Value.Kind() == constant.String && constant.StringVal(tv.Value) != ""
	}
	isHarness := func(e ast.Expr) bool { return harnessValue(info, e) }

	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BinaryExpr:
				if (n.Op == token.EQL || n.Op == token.NEQ) &&
					((isHarness(n.X) && isConst(n.Y)) || (isHarness(n.Y) && isConst(n.X))) {
					report(n, "compares a harness with a name")
				}
			case *ast.SwitchStmt:
				if n.Tag == nil || !isHarness(n.Tag) {
					return true
				}
				for _, s := range n.Body.List {
					for _, e := range s.(*ast.CaseClause).List {
						if isConst(e) {
							report(e, "switches on a harness with a named case")
						}
					}
				}
			case *ast.CallExpr:
				if tv := info.Types[n.Fun]; tv.IsType() {
					if len(n.Args) == 1 && isConst(n.Args[0]) && types.TypeString(tv.Type, nil) == harnessType {
						report(n, "names a harness in code")
					}
					return true
				}
				if fn := calledFunc(info, n.Fun); fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "strings" {
					h, c := false, false
					for _, a := range n.Args {
						h = h || isHarness(a)
						c = c || isConst(a)
					}
					if h && c {
						report(n, "compares a harness with a name using strings."+fn.Name())
					}
				}
			}
			return true
		})
	}
	return out, nil
}

// harnessValue: e, without parentheses and type conversions, has type
// domain.HarnessName, or is a string variable or field named "harness".
func harnessValue(info *types.Info, e ast.Expr) bool {
	for {
		if x, ok := e.(*ast.ParenExpr); ok {
			e = x.X
			continue
		}
		if x, ok := e.(*ast.CallExpr); ok && len(x.Args) == 1 && info.Types[x.Fun].IsType() {
			if types.TypeString(info.Types[x].Type, nil) == harnessType {
				return true
			}
			e = x.Args[0]
			continue
		}
		break
	}
	tv, ok := info.Types[e]
	if !ok || tv.Type == nil || tv.Value != nil {
		return false
	}
	if types.TypeString(tv.Type, nil) == harnessType {
		return true
	}
	if b, ok := tv.Type.Underlying().(*types.Basic); !ok || b.Kind() != types.String {
		return false
	}
	var name string
	switch x := e.(type) {
	case *ast.Ident:
		name = x.Name
	case *ast.SelectorExpr:
		name = x.Sel.Name
	}
	return strings.EqualFold(name, "harness")
}

func calledFunc(info *types.Info, fun ast.Expr) *types.Func {
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	}
	if id == nil {
		return nil
	}
	fn, _ := info.Uses[id].(*types.Func)
	return fn
}

func under(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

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
