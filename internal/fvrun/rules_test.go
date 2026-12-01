//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The rules of rationale 13-6 (1-5) and module-map rule 4, read from the
// source. A package name is resolved to its import path in each file, so an
// import under another name is the same import (review #95 r3).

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

// sourceRules: what in files (the package's non-test files) breaks a rule.
func sourceRules(fset *token.FileSet, files map[string]*ast.File) []string {
	var out []string
	bad := func(n ast.Node, format string, a ...any) {
		out = append(out, fmt.Sprintf("%v: ", fset.Position(n.Pos()))+fmt.Sprintf(format, a...))
	}
	forks, wait4s := 0, 0
	sigReads, sigUses := map[string]int{}, map[string]int{}
	notRunUses := 0
	terms, sigSends := 0, 0
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := files[name]
		imports := importsOf(f)
		// Where syscall.SIGTERM may be (review #104 r1): what Notify asks
		// for, one side of a comparison, and the signal of the one TERM
		// call: one(...) right in the body of a loop over fresh's result.
		notified, compared, termCall, termArg := map[ast.Node]bool{}, map[ast.Node]bool{}, map[ast.Node]bool{}, map[ast.Node]bool{}
		if _, ok := imports["."]; ok {
			bad(f, "a dot import: every package is named where it is used")
		}
		if name == "decide.go" {
			// 13-6 1: syscall's types, nothing else; no package variable.
			for n, path := range imports {
				if path != "syscall" {
					bad(f, "decide.go imports %s (as %s): it imports syscall only, for its types", path, n)
				}
			}
			for _, d := range f.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.VAR {
					bad(g, "decide.go has a package variable: its functions are pure")
				}
			}
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			in := ""
			if ok {
				in = funcName(fn)
			}
			opensHandle, closes := false, false
			// The calls that are statements of the function's own body, not
			// in a loop or a branch: one's send of its sig is one of them
			// (review #104 r2: in a loop of two it was counted once).
			direct := map[ast.Node]bool{}
			if ok && fn.Body != nil {
				for _, st := range fn.Body.List {
					if e, isExpr := st.(*ast.ExprStmt); isExpr {
						direct[e.X] = true
					}
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BlockStmt:
					for i, s := range x.List {
						if !forkStmt(imports, s) {
							continue
						}
						// 13-6 2: the statement before the fork is the
						// verdict's if, and the one before that the verdict.
						if i < 2 || !gate(x.List[i-2], x.List[i-1]) {
							bad(s, "syscall.ForkExec: the two statements before it must be `start, ... := verdict(...)` and `if !start { ...; return ... }`")
						}
						// Nothing runs in the fork's own statement either:
						// its arguments are fields of the plan prep made
						// (review #104 r1: a call in an argument could wait).
						if !plainFork(imports, s) {
							bad(s, "syscall.ForkExec: its statement is `pid, err := syscall.ForkExec(p.path, p.argv, p.attr)`: ForkExec's arguments are fields read, nothing called")
						}
						if i+1 < len(x.List) {
							if ifs, ok := x.List[i+1].(*ast.IfStmt); ok {
								ast.Inspect(ifs, func(n ast.Node) bool {
									if id, ok := n.(*ast.Ident); ok && id.Name == "exitNotRun" && name != "decide.go" {
										notRunUses-- // the one allowed: the fork failed
									}
									return true
								})
							}
						}
					}
				case *ast.BranchStmt:
					// A statement runs as often as its place says: a goto
					// back runs the one TERM, or the fork's gate, again
					// (review #104 r3).
					if x.Tok == token.GOTO {
						bad(x, "goto in %s: fvrun has none, so that each statement that signals or forks runs where it stands", in)
					}
				case *ast.UnaryExpr:
					if s, ok := x.X.(*ast.SelectorExpr); ok && x.Op == token.ARROW && s.Sel.Name == "sigs" {
						sigReads[in]++
					}
				case *ast.BinaryExpr:
					if x.Op == token.EQL || x.Op == token.NEQ {
						compared[x.X], compared[x.Y] = true, true
					}
				case *ast.RangeStmt:
					if c, ok := x.X.(*ast.CallExpr); ok && isIdent(c.Fun, "fresh") {
						for _, st := range x.Body.List {
							if e, ok := st.(*ast.ExprStmt); ok {
								if c, ok := e.X.(*ast.CallExpr); ok && isIdent(c.Fun, "one") {
									termCall[c] = true
								}
							}
						}
					}
				case *ast.SelectorExpr:
					pkg, sel := pkgOf(imports, x.X), x.Sel.Name
					if name == "decide.go" && pkg == "syscall" && sel != "WaitStatus" {
						bad(x, "decide.go uses syscall.%s: of syscall, it uses the type WaitStatus only (13-6 1)", sel)
					}
					if pkg == "syscall" && sel == "SIGTERM" {
						switch {
						case notified[x], compared[x]:
						case termArg[x]:
							terms++
						default:
							bad(x, "syscall.SIGTERM in %s: TERM goes in one place, `for _, p := range fresh(told, ...) { one(..., syscall.SIGTERM) }` (13-6 4)", in)
						}
					}
					switch {
					case sel == "sigs" && pkg == "":
						sigUses[in]++
					case pkg == "syscall" && sel == "ForkExec":
						forks++
					case pkg == "syscall" && sel == "Wait4":
						wait4s++
						if in != "reap" {
							bad(x, "syscall.Wait4 in %s: reap's is the only wait", in)
						}
					case pkg == "syscall" && slices.Contains([]string{"StartProcess", "Exec", "SYS_CLONE", "SYS_CLONE3", "SYS_FORK", "SYS_VFORK", "Kill", "Tgkill", "Waitid"}, sel):
						bad(x, "syscall.%s: one fork (ForkExec), one wait (Wait4), signals through a handle", sel)
					case pkg == "os/exec" && sel != "LookPath":
						bad(x, "exec.%s: from os/exec, LookPath only (os/exec starts a probe child, review #95 r3)", sel)
					case pkg == "os" && slices.Contains([]string{"StartProcess", "FindProcess", "Process", "ProcAttr", "Getenv", "LookupEnv"}, sel):
						bad(x, "os.%s: fvrun makes and finds no process through os, and reads no environment variable of its own", sel)
					case pkg == "os" && sel == "Environ" && in != "prep":
						bad(x, "os.Environ in %s: only prep reads the environment, to hand it to CMD", in)
					case pkg == "syscall" && sel == "Close":
						closes = true
					}
				case *ast.CallExpr:
					if s, ok := x.Fun.(*ast.SelectorExpr); ok && pkgOf(imports, s.X) == "os/signal" && s.Sel.Name == "Notify" {
						for _, a := range x.Args {
							notified[a] = true
						}
					}
					if termCall[x] {
						termArg[x.Args[len(x.Args)-1]] = true
					}
					// one and send get a signal named in the call, but for
					// the one send of one's own sig: no TERM by a variable.
					for fn, at := range map[string]int{"one": -1, "send": 1} {
						if !isIdent(x.Fun, fn) || len(x.Args) == 0 {
							continue
						}
						if at < 0 {
							at = len(x.Args) - 1
						}
						if at >= len(x.Args) {
							continue
						}
						switch a := x.Args[at].(type) {
						case *ast.SelectorExpr:
							if pkgOf(imports, a.X) == "syscall" && strings.HasPrefix(a.Sel.Name, "SIG") {
								continue
							}
						case *ast.Ident:
							if fn == "send" && a.Name == "sig" && in == "one" && direct[x] {
								sigSends++
								continue
							}
						}
						bad(x, "%s in %s with a signal that is not syscall.SIG...: the signal is named where it is sent (one's send of its own sig aside)", fn, in)
					}
					if s, ok := x.Fun.(*ast.SelectorExpr); ok && pkgOf(imports, s.X) == "syscall" && strings.HasPrefix(s.Sel.Name, "RawSyscall") && len(x.Args) > 0 {
						if id, ok := x.Args[0].(*ast.Ident); ok && id.Name == "sysPidfdOpen" {
							opensHandle = true
						}
					}
					// 13-6 4: the group flag goes with KILL only.
					hasKill, hasGroup := false, false
					for _, a := range x.Args {
						if s, ok := a.(*ast.SelectorExpr); ok && pkgOf(imports, s.X) == "syscall" && s.Sel.Name == "SIGKILL" {
							hasKill = true
						}
						if id, ok := a.(*ast.Ident); ok && id.Name == "groupFlag" {
							hasGroup = true
						}
					}
					if hasGroup && !hasKill {
						bad(x, "groupFlag in a call without syscall.SIGKILL: the group signal is for KILL only (TERM goes to each process once)")
					}
				case *ast.Ident:
					if x.Name == "groupFlag" && in != "" {
						groupUse(fset, f, x, imports, bad)
					}
					if x.Name == "told" && in != "" && in != "fresh" && !toldAllowed(f, x) {
						bad(x, "told in %s: fresh is its only writer; elsewhere it is made, and handed to fresh", in)
					}
					if name != "decide.go" && slices.Contains([]string{"exitLeft", "exitLimit", "exitStopped"}, x.Name) {
						bad(x, "%s outside decide.go: the exit codes are exitCode's and verdict's", x.Name)
					}
					if name != "decide.go" && x.Name == "exitNotRun" {
						notRunUses++
					}
				case *ast.BasicLit:
					if x.Kind == token.INT && slices.Contains([]string{"123", "124", "125", "130"}, x.Value) && name != "decide.go" {
						bad(x, "%s outside decide.go: the exit codes are decide.go's", x.Value)
					}
				}
				return true
			})
			if opensHandle && !closes {
				bad(d, "%s opens a process handle and closes none: a handle is closed in the function that opened it (13-6 5)", in)
			}
		}
	}
	if forks != 1 {
		out = append(out, fmt.Sprintf("%d calls of syscall.ForkExec, want 1 (13-6 2)", forks))
	}
	if wait4s != 1 {
		out = append(out, fmt.Sprintf("%d calls of syscall.Wait4, want 1 (module-map rule 4)", wait4s))
	}
	for _, in := range slices.Sorted(maps.Keys(sigUses)) {
		if sigUses[in] != sigReads[in] || in != "ends.cause" && in != "run" {
			out = append(out, fmt.Sprintf("the signal channel in %s: %d uses, %d of them reads; it is read in ends.cause and in run's wait, once each, and used nowhere else (13-6 3)", in, sigUses[in], sigReads[in]))
		}
	}
	if sigReads["ends.cause"] != 1 || sigReads["run"] != 1 {
		out = append(out, fmt.Sprintf("the signal channel is read %d times in ends.cause and %d in run, want once each (13-6 3)", sigReads["ends.cause"], sigReads["run"]))
	}
	if terms != 1 {
		out = append(out, fmt.Sprintf("%d TERM calls in the loop over fresh's result, want 1 (13-6 4)", terms))
	}
	if sigSends > 1 {
		out = append(out, fmt.Sprintf("one sends its own sig %d times, want once", sigSends))
	}
	if notRunUses != 0 {
		out = append(out, fmt.Sprintf("exitNotRun outside decide.go %d times more than the one after a failed fork (13-6 3)", notRunUses))
	}
	return out
}

// forkStmt: s calls syscall.ForkExec.
func forkStmt(imports map[string]string, s ast.Stmt) bool {
	found := false
	ast.Inspect(s, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "ForkExec" && pkgOf(imports, sel.X) == "syscall" {
				found = true
			}
		}
		return !found
	})
	return found
}

// plainFork: s is `x, y := syscall.ForkExec(a.b, c.d, e.f)`, two names on
// the left and every argument a field of a variable: nothing on either side
// is evaluated before the fork but reads (review #104 r2: a call in an index
// on the left ran first).
func plainFork(imports map[string]string, s ast.Stmt) bool {
	a, ok := s.(*ast.AssignStmt)
	if !ok || a.Tok != token.DEFINE || len(a.Lhs) != 2 || len(a.Rhs) != 1 {
		return false
	}
	for _, l := range a.Lhs {
		if _, ok := l.(*ast.Ident); !ok {
			return false
		}
	}
	c, ok := a.Rhs[0].(*ast.CallExpr)
	if !ok || len(c.Args) != 3 {
		return false
	}
	if sel, ok := c.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "ForkExec" || pkgOf(imports, sel.X) != "syscall" {
		return false
	}
	for _, arg := range c.Args {
		f, ok := arg.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if v, ok := f.X.(*ast.Ident); !ok || pkgOf(imports, v) != "" {
			return false
		}
	}
	return true
}

func isIdent(x ast.Expr, name string) bool {
	id, ok := x.(*ast.Ident)
	return ok && id.Name == name
}

// gate: decide is `start, ... := verdict(...)` and check `if !start { ...;
// return ... }`.
func gate(decide, check ast.Stmt) bool {
	a, ok := decide.(*ast.AssignStmt)
	if !ok || len(a.Lhs) == 0 || len(a.Rhs) != 1 {
		return false
	}
	call, ok := a.Rhs[0].(*ast.CallExpr)
	if !ok {
		return false
	}
	if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "verdict" {
		return false
	}
	start, ok := a.Lhs[0].(*ast.Ident)
	if !ok {
		return false
	}
	ifs, ok := check.(*ast.IfStmt)
	if !ok || ifs.Init != nil || ifs.Else != nil || len(ifs.Body.List) == 0 {
		return false
	}
	not, ok := ifs.Cond.(*ast.UnaryExpr)
	if !ok || not.Op != token.NOT {
		return false
	}
	if id, ok := not.X.(*ast.Ident); !ok || id.Name != start.Name {
		return false
	}
	_, ok = ifs.Body.List[len(ifs.Body.List)-1].(*ast.ReturnStmt)
	return ok
}

// groupUse: groupFlag is used as an argument of a call (that call is
// checked for KILL), or set by the tests; nothing else.
func groupUse(fset *token.FileSet, f *ast.File, id *ast.Ident, imports map[string]string, bad func(ast.Node, string, ...any)) {
	ok := false
	ast.Inspect(f, func(n ast.Node) bool {
		if c, isCall := n.(*ast.CallExpr); isCall {
			for _, a := range c.Args {
				if a == id {
					ok = true
				}
			}
		}
		return !ok
	})
	if !ok {
		bad(id, "groupFlag outside a call's arguments: it goes into the call with syscall.SIGKILL, and nowhere else")
	}
}

// toldAllowed: id is told being made (told := ...) or handed to fresh as
// its first argument.
func toldAllowed(f *ast.File, id *ast.Ident) bool {
	ok := false
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE && len(x.Lhs) == 1 && x.Lhs[0] == id {
				ok = true
			}
		case *ast.CallExpr:
			if fn, isIdent := x.Fun.(*ast.Ident); isIdent && fn.Name == "fresh" && len(x.Args) > 0 && x.Args[0] == id {
				ok = true
			}
		}
		return !ok
	})
	return ok
}

func TestTheSourceKeepsItsRules(t *testing.T) {
	fset, files := parsed(t, "*.go")
	for _, p := range sourceRules(fset, files) {
		t.Error(p)
	}
	// 13-6 1: decide.go type-checks alone, with syscall only: it reads
	// nothing of the rest of the package.
	conf := types.Config{Importer: importer.Default()}
	if _, err := conf.Check("decide", fset, []*ast.File{files["decide.go"]}, nil); err != nil {
		t.Errorf("decide.go does not type-check alone: %v (it uses nothing outside itself and syscall)", err)
	}
}

// The rules catch what they are for, also under another import name
// (review #95 r3).
func TestTheSourceRulesCatch(t *testing.T) {
	ok := map[string]string{
		"decide.go": "package main\n\nimport \"syscall\"\n\nconst exitNotRun = 125\n\nfunc verdict() (bool, int, string) { return true, 0, \"\" }\n\nfunc exitCode(st syscall.WaitStatus) int { return st.ExitStatus() }\n",
		"main.go": `package main

import (
	"os"
	"syscall"
)

type ends struct{ sigs chan os.Signal }

type plan struct {
	path string
	argv []string
	attr *syscall.ProcAttr
}

func (e *ends) cause() { <-e.sigs }

func reap() { syscall.Wait4(-1, nil, 0, nil) }

func end() {
	told := map[int]bool{}
	for _, p := range fresh(told, nil) {
		one(0, p, syscall.SIGTERM)
	}
	one(0, 0, syscall.SIGKILL)
}

func one(_, _ int, sig syscall.Signal) {
	send(0, sig, 0)
	if sig == syscall.SIGTERM {
		send(0, syscall.SIGCONT, 0)
	}
}

func run(e *ends, p *plan) int {
	start, code, _ := verdict()
	if !start {
		return code
	}
	_, err := syscall.ForkExec(p.path, p.argv, p.attr)
	if err != nil {
		return exitNotRun
	}
	<-e.sigs
	return 0
}
`,
	}
	for _, c := range []struct {
		name, file, from, to, want string
	}{
		{"as it is", "", "", "", ""},
		{"os/exec under another name", "main.go", "\t\"syscall\"\n)\n", "\t\"syscall\"\n\tx \"os/exec\"\n)\n\nvar _ = x.Command\n", "exec.Command"},
		{"syscall under another name", "main.go", "\"syscall\"\n)", "\"syscall\"\n\tsc \"syscall\"\n)\n\nfunc g() { sc.Kill(1, 9) }", "syscall.Kill"},
		{"a second fork", "main.go", "func reap()", "func g() { syscall.ForkExec(\"\", nil, nil) }\n\nfunc reap()", "2 calls of syscall.ForkExec"},
		{"a call in the fork's arguments", "main.go", "ForkExec(p.path,", "ForkExec(again(p).path,", "ForkExec's arguments"},
		{"a literal in the fork's arguments", "main.go", "ForkExec(p.path,", "ForkExec(\"/bin/sh\",", "ForkExec's arguments"},
		{"a second TERM in the loop", "main.go", "\t\tone(0, p, syscall.SIGTERM)\n", "\t\tone(0, p, syscall.SIGTERM)\n\t\tone(0, p, syscall.SIGTERM)\n", "2 TERM calls"},
		{"a TERM outside the loop", "main.go", "func reap()", "func g() { one(0, 0, syscall.SIGTERM) }\n\nfunc reap()", "syscall.SIGTERM in g"},
		{"a TERM by a variable", "main.go", "func reap()", "func g() { s := syscall.SIGTERM; one(0, 0, s) }\n\nfunc reap()", "one in g with a signal"},
		{"a TERM sent directly", "main.go", "func reap()", "func g() { send(0, syscall.SIGTERM, 0) }\n\nfunc reap()", "syscall.SIGTERM in g"},
		{"one sends its sig twice", "main.go", "\tsend(0, sig, 0)\n", "\tsend(0, sig, 0)\n\tsend(0, sig, 0)\n", "sends its own sig 2 times"},
		{"one sends its sig in a loop", "main.go", "\tsend(0, sig, 0)\n", "\tfor range 2 {\n\t\tsend(0, sig, 0)\n\t}\n", "send in one with a signal"},
		{"one sends its sig again by a goto", "main.go", "\tsend(0, sig, 0)\n", "\tn := 0\nagain:\n\tn++\n\tsend(0, sig, 0)\n\tif n < 2 {\n\t\tgoto again\n\t}\n", "goto in one"},
		{"one sends its sig in a branch", "main.go", "\tsend(0, sig, 0)\n", "\tif sig != 0 {\n\t\tsend(0, sig, 0)\n\t}\n", "send in one with a signal"},
		{"a call on the fork's left", "main.go", "\t_, err := syscall.ForkExec(p.path, p.argv, p.attr)", "\tvar pids [1]int\n\tvar err error\n\tpids[again()], err = syscall.ForkExec(p.path, p.argv, p.attr)", "ForkExec's arguments are fields read"},
		{"the fork's results assigned, not declared", "main.go", "\t_, err := syscall.ForkExec(p.path, p.argv, p.attr)", "\tvar err error\n\t_, err = syscall.ForkExec(p.path, p.argv, p.attr)", "ForkExec's arguments are fields read"},
		{"decide.go calls syscall", "decide.go", "return st.ExitStatus()", "return st.ExitStatus() + syscall.Getpid()", "decide.go uses syscall.Getpid"},
		{"a statement before the fork", "main.go", "\t_, err := syscall.ForkExec", "\tcode++\n\t_, err := syscall.ForkExec", "the two statements before it"},
		{"a third read of the signals", "main.go", "func reap()", "func g(e *ends) { <-e.sigs }\n\nfunc reap()", "the signal channel in g"},
		{"a group TERM", "main.go", "func reap()", "func g() { send(0, syscall.SIGTERM, groupFlag) }\n\nfunc reap()", "without syscall.SIGKILL"},
		{"told written outside fresh", "main.go", "func reap()", "func g() { told := map[int]bool{}; told[1] = true; fresh(told) }\n\nfunc reap()", "told in g"},
		{"an exit code outside decide.go", "main.go", "return 0\n}", "return 124\n}", "124 outside decide.go"},
		{"decide.go imports os", "decide.go", "import \"syscall\"", "import (\n\t\"syscall\"\n\t_ \"os\"\n)", "decide.go imports os"},
		{"a handle not closed", "main.go", "func reap()", "func g() { syscall.RawSyscall(sysPidfdOpen, 1, 0, 0) }\n\nfunc reap()", "g opens a process handle"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fset, files := token.NewFileSet(), map[string]*ast.File{}
			for name, src := range ok {
				if name == c.file {
					if !strings.Contains(src, c.from) {
						t.Fatalf("%q is not in %s", c.from, name)
					}
					src = strings.Replace(src, c.from, c.to, 1)
				}
				f, err := parser.ParseFile(fset, name, src, 0)
				if err != nil {
					t.Fatal(err)
				}
				files[name] = f
			}
			got := sourceRules(fset, files)
			if c.want == "" {
				if len(got) != 0 {
					t.Errorf("the good source breaks rules: %q", got)
				}
				return
			}
			if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Errorf("got %q, want one with %q", got, c.want)
			}
		})
	}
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
