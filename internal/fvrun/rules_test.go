//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// What the test files may reach a process with (testRules, below). The rules
// of rationale 13-6 on the shipped files are not here: they come with
// U1a-rules (rationale 13-9). A package name is resolved to its import path
// in each file, so an import under another name is the same import (review
// #95 r3).

// parsed: the files of the package that match pattern, by name.
func parsed(t *testing.T, pattern string) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	names, err := filepath.Glob(pattern)
	if err != nil || len(names) == 0 {
		t.Fatalf("no files %s: %v", pattern, err)
	}
	fset, files := token.NewFileSet(), map[string]*ast.File{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") != strings.HasSuffix(pattern, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	return fset, files
}

// importsOf: each name a file uses for a package, and the package's path.
// A dot import has the name ".".
func importsOf(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, s := range f.Imports {
		path, _ := strconv.Unquote(s.Path.Value)
		name := path[strings.LastIndexByte(path, '/')+1:]
		if s.Name != nil {
			name = s.Name.Name
		}
		out[name] = path
	}
	return out
}

// pkgOf: the import path x names in a file with these imports, or "" if x
// is not a package name there (a local of that name is not).
func pkgOf(imports map[string]string, x ast.Expr) string {
	id, ok := x.(*ast.Ident)
	if !ok || id.Obj != nil {
		return ""
	}
	return imports[id.Name]
}

// funcName: "run", or "ends.cause" for a method.
func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	typ := fn.Recv.List[0].Type
	if s, ok := typ.(*ast.StarExpr); ok {
		typ = s.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// testRules: in the test files, a process is reached by a number only
// through own, which makes sure it is a fixture of theirs first (review #95
// r1; #86 r3: a cleanup by number reached another run's process). Allowed:
// pidfd_open in own and in groupSignalWorks (on the test itself), kill(2) in
// the Ctrl-C test (to the group of fvrun, a child not yet waited for).
// Processes the tests started themselves (exec.Cmd) are signaled through
// os.Process. Every declaration of every test file, a package named by its
// path (review #95 r2, r3).
func testRules(fset *token.FileSet, files map[string]*ast.File) []string {
	allowed := map[string][]string{
		"sysPidfdOpen":       {"fv.own", "groupSignalWorks"},
		"syscall.Kill":       {"TestCtrlCReachesFvrunAndCMDGetsOneTERM"},
		"syscall.Tgkill":     nil,
		"os.FindProcess":     nil,
		"syscall.SYS_KILL":   nil,
		"syscall.SYS_TGKILL": nil,
		"syscall.SYS_TKILL":  nil,
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := files[name]
		imports := importsOf(f)
		if _, ok := imports["."]; ok {
			out = append(out, fmt.Sprintf("%s: a dot import: every package is named where it is used (review #104 r1)", name))
		}
		for _, d := range f.Decls {
			in := ""
			if fn, ok := d.(*ast.FuncDecl); ok {
				in = funcName(fn)
			}
			ast.Inspect(d, func(n ast.Node) bool {
				var what string
				switch x := n.(type) {
				case *ast.Ident:
					if x.Name == "sysPidfdOpen" {
						what = x.Name
					}
				case *ast.SelectorExpr:
					if pkg := pkgOf(imports, x.X); pkg == "syscall" || pkg == "os" {
						what = pkg + "." + x.Sel.Name
					}
				}
				if may, ok := allowed[what]; ok && !slices.Contains(may, in) {
					out = append(out, fmt.Sprintf("%v: %s in %q: reach a fixture through f.own's handles (f.signal, f.gone, f.waitGone)", fset.Position(n.Pos()), what, in))
				}
				return true
			})
		}
	}
	return out
}

func TestTheTestsSignalWhatTheyOwn(t *testing.T) {
	fset, files := parsed(t, "*_test.go")
	for _, p := range testRules(fset, files) {
		t.Error(p)
	}
	// The same rule under another import name, and outside a function.
	for _, src := range []string{
		"package main\n\nimport sc \"syscall\"\n\nfunc f() { sc.Kill(1, 9) }\n",
		"package main\n\nimport \"syscall\"\n\nvar k = syscall.Kill\n",
		"package main\n\nimport o \"os\"\n\nfunc f() { o.FindProcess(1) }\n",
		"package main\n\nimport . \"syscall\"\n\nfunc f() { Kill(1, 9) }\n",
	} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "x_test.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(testRules(fset, map[string]*ast.File{"x_test.go": f})) == 0 {
			t.Errorf("not caught:\n%s", src)
		}
	}
}
