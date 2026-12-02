//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The rules of rationale 13-6 and module-map rules 4 and 5, as rationale
// 13-12 keeps them: not by a list of forbidden shapes (three review rounds
// of PR #104 found a shape the list did not have, each time), but by three
// zones and what each may use.
//
//	main.go     everything from the verdict on, and everything that can fork,
//	            signal, wait for, find or exit a process or read the signal
//	            channel. Pinned: its bytes are the reviewed bytes.
//	decide.go   the pure decisions. Of all that is outside it, it uses
//	            decideUses. Its behaviour is decide_test.go's, over every input.
//	the rest    before the verdict (prep.go: the arguments, prep). Of all
//	            that is outside these files, it uses restUses.
//
// "Uses" is what the type checker resolved, not what the text looks like:
// another name for an import or for a function, a method value, a closure, a
// goto reach the same object and get the same answer.
//
// What this does NOT say: that the pinned text is right. That is 13-3 read
// against main.go, and the behaviour tests (TestFreshEverySequence,
// TestEachProcessGetsOneTERM, TestEveryDescriptorLimit, TestNotRun, ...).
// Nor that prep's plan is right: main.go forks what the plan says.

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

// mainPin: sha256 of main.go. A change of main.go is a change of what was
// reviewed: the PR says so, its reviewer reads main.go's diff against
// rationale 13-3 and 13-6, and this line changes with it.
const mainPin = "3bc6e54282fc43d72838b0dcf7e8d7a0e035e7432e576b057d81ce5b01bd4a84"

// decideUses: every name from outside decide.go that decide.go uses.
var decideUses = []string{
	"(syscall.WaitStatus).ExitStatus",
	"(syscall.WaitStatus).Signal",
	"(syscall.WaitStatus).Signaled",
	"syscall.WaitStatus",
}

// restUses: every name from outside themselves that the files before the
// verdict use (a field of another package's struct aside: a field is read or
// set, it does nothing). A name goes on this list only if, WHATEVER ITS
// ARGUMENTS AND ITS RECEIVER, it cannot make, find, signal or wait for a
// process, cannot end this one, and cannot reach code by a name or an
// address (reflect, unsafe, plugin, cgo). flag.NewFlagSet is not on it: with
// 1 for its mode, Parse ends the process, with 0 on -help. Of main.go the
// list has flagSet, adopt and probe and nothing else.
var restUses = []string{
	"(*flag.FlagSet).Args",
	"(*flag.FlagSet).Float64",
	"(*flag.FlagSet).Func",
	"(*flag.FlagSet).NArg",
	"(*flag.FlagSet).Parse",
	"(*os.File).Close",
	"(*os.File).Fd",
	"(*os.File).ReadAt",
	"(*os.File).Seek",
	"(*os.File).WriteString",
	"(*strings.Replacer).Replace",
	"(io/fs.FileInfo).IsDir",
	"(syscall.Errno).Error",
	"(time.Time).Add",
	"(time.Time).Format",
	"(time.Time).UTC",
	"decide:cause",
	"decide:none",
	"errors.New",
	"fmt.Errorf",
	"fmt.Fprintf",
	"fmt.Sprintf",
	"io.Copy",
	"io.SeekEnd",
	"io.SeekStart",
	"main:adopt",
	"main:flagSet",
	"main:probe",
	"os.Environ",
	"os.File",
	"os.Getpid",
	"os.MkdirAll",
	"os.NewFile",
	"os.O_APPEND",
	"os.O_CREATE",
	"os.O_WRONLY",
	"os.OpenFile",
	"os.Readlink",
	"os.Stat",
	"os.Stderr",
	"os.Stdout",
	"os/exec.LookPath",
	"strconv.Itoa",
	"strings.LastIndexByte",
	"strings.NewReplacer",
	"strings.TrimRight",
	"syscall.Close",
	"syscall.EINTR",
	"syscall.EMFILE",
	"syscall.ENFILE",
	"syscall.EWOULDBLOCK",
	"syscall.Flock",
	"syscall.Fstat",
	"syscall.LOCK_NB",
	"syscall.LOCK_SH",
	"syscall.O_CLOEXEC",
	"syscall.O_CREAT",
	"syscall.O_DIRECTORY",
	"syscall.O_RDONLY",
	"syscall.O_RDWR",
	"syscall.Open",
	"syscall.Pread",
	"syscall.ProcAttr",
	"syscall.SIGKILL",
	"syscall.S_IFMT",
	"syscall.S_IFREG",
	"syscall.Stat_t",
	"syscall.SysProcAttr",
	"time.AfterFunc",
	"time.Duration",
	"time.Millisecond",
	"time.Now",
	"time.Second",
	"time.Sleep",
	"time.Time",
	"time.Until",
}

// mainTakes: every name main.go takes from the other files. Exactly these:
// a name declared elsewhere that main.go's text would newly mean (a
// package-level `true`, `close`, `uintptr`) is not among them.
var mainTakes = []string{
	"decide:below",
	"decide:cause",
	"decide:exitCode",
	"decide:exitNotRun",
	"decide:fresh",
	"decide:id",
	"decide:limit",
	"decide:none",
	"decide:pgrp",
	"decide:pid",
	"decide:ppid",
	"decide:proc",
	"decide:stopped",
	"decide:verdict",
	"rest:argv",
	"rest:attr",
	"rest:deadline",
	"rest:exitUsage",
	"rest:limit",
	"rest:options",
	"rest:parse",
	"rest:path",
	"rest:pidfd",
	"rest:prep",
	"rest:record",
	"rest:usage",
}

// decideRefuses: the builtins that write (to fvrun's stderr). They are of
// the universe, so on no list, and decide.go is pure (review #114 r1).
var decideRefuses = []string{"print", "println"}

func zoneOf(file string) string {
	switch file {
	case "main.go":
		return "main"
	case "decide.go":
		return "decide"
	}
	return "rest"
}

// std: one importer for every check of a test run (it reads each package
// of the standard library once).
var std = importer.ForCompiler(token.NewFileSet(), "source", nil)

// zoneRules: what in src (the package's non-test files, name to text)
// breaks a rule.
func zoneRules(src map[string]string) []string {
	var out []string
	if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(src["main.go"]))); sum != mainPin {
		out = append(out, "main.go is not the pinned text (its sum is "+sum+"): it is the reviewed text of rationale 13-3, see mainPin")
	}
	// A file is the file it is on disk: positions are read without //line
	// directives, or a file could call itself main.go.
	fset := token.NewFileSet()
	at := func(p token.Pos) token.Position { return fset.PositionFor(p, false) }
	var files []*ast.File
	for _, name := range slices.Sorted(maps.Keys(src)) {
		f, err := parser.ParseFile(fset, name, src[name], 0)
		if err != nil {
			return append(out, err.Error())
		}
		files = append(files, f)
		for _, s := range f.Imports {
			if s.Name != nil && zoneOf(name) != "main" {
				out = append(out, fmt.Sprintf("%v: import %s %s: outside main.go an import has no name of its own (not another name, not ., not _)", at(s.Pos()), s.Name.Name, s.Path.Value))
			}
		}
		if name == "decide.go" {
			for _, d := range f.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.VAR {
					out = append(out, fmt.Sprintf("%v: decide.go has a package variable: its functions are pure", at(g.Pos())))
				}
			}
		}
	}
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	pkg, err := (&types.Config{Importer: std}).Check("main", fset, files, info)
	if err != nil {
		return append(out, "the package does not type-check: "+err.Error())
	}
	// attrField: the plan's attr, what main.go forks CMD with (toCMD).
	var attrField *types.Var
	if tn, ok := pkg.Scope().Lookup("plan").(*types.TypeName); ok {
		if st, ok := tn.Type().Underlying().(*types.Struct); ok {
			for i := range st.NumFields() {
				if st.Field(i).Name() == "attr" {
					attrField = st.Field(i)
				}
			}
		}
	}
	if attrField == nil {
		out = append(out, "the package has no plan with a field attr: the rule for the environment (toCMD) has nothing to hold to")
	}
	nameOf := func(obj types.Object) string {
		if obj.Pkg() != pkg {
			if fn, ok := obj.(*types.Func); ok {
				return fn.FullName()
			}
			return obj.Pkg().Path() + "." + obj.Name()
		}
		return zoneOf(at(obj.Pos()).Filename) + ":" + obj.Name()
	}
	took := map[string]bool{}
	for _, f := range files {
		file := at(f.Pos()).Filename
		zone := zoneOf(file)
		may := map[string][]string{"decide": decideUses, "rest": restUses}[zone]
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			obj := info.Uses[id]
			if b, ok := obj.(*types.Builtin); ok && zone == "decide" && slices.Contains(decideRefuses, b.Name()) {
				out = append(out, fmt.Sprintf("%v: decide.go uses the builtin %s: its functions are pure (decideRefuses)", at(id.Pos()), b.Name()))
			}
			if obj == nil || obj.Pkg() == nil {
				return true // not a use, or of the universe
			}
			if _, ok := obj.(*types.PkgName); ok {
				return true // the import's name: what is taken from it is the next identifier
			}
			own := obj.Pkg() == pkg
			if v, ok := obj.(*types.Var); ok && v.IsField() && !own {
				return true
			}
			name := nameOf(obj)
			switch {
			case own && strings.HasPrefix(name, zone+":"):
				// its own zone's
			case zone == "main" && own:
				took[name] = true
			case zone == "main":
				// the pinned text's
			case !slices.Contains(may, name):
				out = append(out, fmt.Sprintf("%v: %s uses %s, which is not on its list (%sUses): see the list for what may go on it", at(id.Pos()), file, name, zone))
			case name == "os.Environ" && !toCMD(stack, len(stack)-1, info, attrField):
				out = append(out, fmt.Sprintf("%v: %s uses os.Environ other than in p.attr = &syscall.ProcAttr{Env: os.Environ(), …}: fvrun reads no environment variable, it hands its environment to CMD (U1c: whether to note is fv's, FV_NOTE)", at(id.Pos()), file))
			}
			if v, ok := obj.(*types.Var); ok && own && v.IsField() && v == attrField && zone != "main" && !(len(stack) >= 3 && attrSet(stack, len(stack)-3, info, attrField) && stack[len(stack)-3].(*ast.AssignStmt).Lhs[0] == stack[len(stack)-2]) {
				out = append(out, fmt.Sprintf("%v: %s uses the plan's attr other than to set it (p.attr = &syscall.ProcAttr{…}): it holds the environment CMD gets, and only main.go reads it", at(id.Pos()), file))
			}
			return true
		})
	}
	if got := slices.Sorted(maps.Keys(took)); !slices.Equal(got, mainTakes) {
		out = append(out, fmt.Sprintf("main.go takes %q from the other files, want exactly %q (mainTakes): a new name here changes what the pinned text means", got, mainTakes))
	}
	return out
}

// toCMD: stack[i] is os.Environ, called with no arguments as the Env of a
// syscall.ProcAttr literal that is set as the plan's attr (attrSet): the
// environment goes to CMD, and fvrun does not look at it (os.Getenv is on
// no list; os.Environ is on restUses for this one use). Review #122 r1: a
// ProcAttr of its own, then its Env read, was let through by a check of
// the literal alone.
func toCMD(stack []ast.Node, i int, info *types.Info, attrField *types.Var) bool {
	if i < 5 {
		return false
	}
	sel, ok := stack[i-1].(*ast.SelectorExpr)
	call, ok2 := stack[i-2].(*ast.CallExpr)
	kv, ok3 := stack[i-3].(*ast.KeyValueExpr)
	lit, ok4 := stack[i-4].(*ast.CompositeLit)
	if !ok || !ok2 || !ok3 || !ok4 || sel.Sel != stack[i] || call.Fun != sel || len(call.Args) != 0 || kv.Value != call {
		return false
	}
	key, ok := kv.Key.(*ast.Ident)
	if !ok {
		return false
	}
	field, ok := info.Uses[key].(*types.Var)
	return ok && field.IsField() && field.Pkg() != nil && field.Pkg().Path() == "syscall" && field.Name() == "Env" &&
		slices.Contains(lit.Elts, ast.Expr(kv)) && attrSet(stack, i-5, info, attrField)
}

// attrSet: stack[i] is &syscall.ProcAttr{…}, the one right-hand side of an
// assignment to the plan's attr (p.attr = …): what main.go forks CMD with.
func attrSet(stack []ast.Node, i int, info *types.Info, attrField *types.Var) bool {
	if i < 1 {
		return false
	}
	var as *ast.AssignStmt
	var amp *ast.UnaryExpr
	switch n := stack[i].(type) {
	case *ast.UnaryExpr: // from os.Environ: stack[i] is the &
		amp = n
		as, _ = stack[i-1].(*ast.AssignStmt)
	case *ast.AssignStmt: // from attr: stack[i] is the assignment
		as = n
		if as != nil && len(as.Rhs) == 1 {
			amp, _ = as.Rhs[0].(*ast.UnaryExpr)
		}
	}
	if as == nil || amp == nil || amp.Op != token.AND || len(as.Lhs) != 1 || len(as.Rhs) != 1 || as.Rhs[0] != amp || as.Tok != token.ASSIGN {
		return false
	}
	lit, ok := amp.X.(*ast.CompositeLit)
	if !ok {
		return false
	}
	typ, ok := lit.Type.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	tn, ok := info.Uses[typ.Sel].(*types.TypeName)
	if !ok || tn.Pkg() == nil || tn.Pkg().Path() != "syscall" || tn.Name() != "ProcAttr" {
		return false
	}
	lhs, ok := as.Lhs[0].(*ast.SelectorExpr)
	if !ok {
		return false
	}
	v, ok := info.Uses[lhs.Sel].(*types.Var)
	return ok && v == attrField
}

// sources: the non-test files of the package in dir, and what in dir is not
// a .go file (assembly, C, an object, a directory: the rules read Go only).
func sources(t *testing.T, dir string) (src map[string]string, notGo []string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	src = map[string]string{}
	for _, e := range ents {
		switch {
		case !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".go"):
			notGo = append(notGo, e.Name())
		case !strings.HasSuffix(e.Name(), "_test.go"):
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			src[e.Name()] = string(b)
		}
	}
	return src, notGo
}

func TestTheZonesKeepTheirRules(t *testing.T) {
	src, notGo := sources(t, ".")
	for _, name := range notGo {
		t.Errorf("%s: internal/fvrun holds .go files only", name)
	}
	for _, p := range zoneRules(src) {
		t.Error(p)
	}
	dir := t.TempDir()
	for _, name := range []string{"fork_amd64.s", "x.c", "sub"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "y.s"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, notGo := sources(t, dir); len(notGo) != 4 {
		t.Errorf("of four things that are not .go files, %q were named", notGo)
	}
}

// The rules catch what they are for, on the REAL files with one thing
// changed (not on a copy made for the test). Each variant type-checks
// unless its want says otherwise.
func TestTheZonesCatch(t *testing.T) {
	real, _ := sources(t, ".")
	pinned := "main.go is not the pinned text"
	for _, c := range []struct {
		name, file, from, to, want string
	}{
		{"r1: a call in the fork's arguments", "main.go", "syscall.ForkExec(p.path, p.argv, p.attr)", "syscall.ForkExec(p.path[func() int { time.Sleep(time.Hour); return 0 }():], p.argv, p.attr)", pinned},
		{"r1: a second TERM call in the loop", "main.go", "\t\t\tone(self, p, syscall.SIGTERM)\n", "\t\t\tone(self, p, syscall.SIGTERM)\n\t\t\tone(self, p, syscall.SIGTERM)\n", pinned},
		{"r2: a call on the fork's left", "main.go", "\tpid, err := syscall.ForkExec(p.path, p.argv, p.attr) // FORK\n", "\tvar pids [1]int\n\tvar err error\n\tpids[func() int { time.Sleep(time.Hour); return 0 }()], err = syscall.ForkExec(p.path, p.argv, p.attr) // FORK\n\tpid := pids[0]\n", pinned},
		{"r2: one's send in a loop of two", "main.go", "\tsend(int(fd), sig, 0)\n", "\tfor range 2 {\n\t\tsend(int(fd), sig, 0)\n\t}\n", pinned},
		{"r3: one's send again by a goto back", "main.go", "\tsend(int(fd), sig, 0)\n", "\tn := 0\nagain:\n\tn++\n\tsend(int(fd), sig, 0)\n\tif n < 2 {\n\t\tgoto again\n\t}\n", pinned},
		{"told made anew in every round", "main.go", "\ttold := map[id]bool{}\n\tfor t0 := time.Now(); time.Since(t0) <= termGrace; {\n", "\tfor t0 := time.Now(); time.Since(t0) <= termGrace; {\n\t\ttold := map[id]bool{}\n", pinned},
		{"a local fresh that forgets", "main.go", "\ttold := map[id]bool{}\n", "\ttold := map[id]bool{}\n\tfresh := func(_ map[id]bool, ds []proc) []proc { return ds }\n", pinned},
		{"send under another name in one", "main.go", "\tsend(int(fd), sig, 0)\n", "\tsend(int(fd), sig, 0)\n\tagain := send\n\tagain(int(fd), sig, 0)\n", pinned},
		{"the signal syscall itself in one", "main.go", "\tsend(int(fd), sig, 0)\n", "\tsend(int(fd), sig, 0)\n\tsyscall.RawSyscall6(sysPidfdSendSignal, fd, uintptr(sig), 0, 0, 0, 0)\n", pinned},
		{"kill(2) by its number in the TERM loop", "main.go", "\t\t\tone(self, p, syscall.SIGTERM)\n", "\t\t\tone(self, p, syscall.SIGTERM)\n\t\t\tsyscall.RawSyscall(syscall.SYS_KILL, uintptr(p.pid), 15, 0)\n", pinned},
		{"a second end beside the first", "main.go", "\tleft := end(os.Getpid(), p.pidfd, done)\n", "\tgo end(os.Getpid(), p.pidfd, done)\n\tleft := end(os.Getpid(), p.pidfd, done)\n", pinned},
		{"run twice", "main.go", "\tos.Exit(run(o, &ends{sigs: sigs, deadline: o.deadline}))\n", "\trun(o, &ends{sigs: sigs, deadline: o.deadline})\n\tos.Exit(run(o, &ends{sigs: sigs, deadline: o.deadline}))\n", pinned},
		{"a wait in the condition of the verdict's if", "main.go", "\tif !start {\n\t\tif why != \"\" {", "\tif time.Sleep(time.Hour); !start {\n\t\tif why != \"\" {", pinned},
		{"a second wait by its number", "main.go", "\tdone := reap(pid)\n", "\tsyscall.Syscall6(syscall.SYS_WAIT4, uintptr(pid), 0, 1, 0, 0, 0)\n\tdone := reap(pid)\n", pinned},
		{"a start time that moves", "main.go", "\treturn proc{id{pid, st}, pp, pg}, err1 == nil && err2 == nil && err3 == nil\n", "\treturn proc{id{pid, st + uint64(time.Now().UnixNano())}, pp, pg}, err1 == nil && err2 == nil && err3 == nil\n", pinned},
		{"a word of a comment in main.go", "main.go", "// reap is the only wait in the process", "// reap is the one wait in the process", pinned},
		{"prep signals by kill(2)", "prep.go", "\tif err := room(spare); err != nil {\n", "\tsyscall.Kill(1, syscall.SIGTERM)\n\tif err := room(spare); err != nil {\n", "uses syscall.Kill"},
		{"prep makes a syscall by its number", "prep.go", "\tif err := room(spare); err != nil {\n", "\tsyscall.RawSyscall(62, 1, 15, 0)\n\tif err := room(spare); err != nil {\n", "uses syscall.RawSyscall"},
		{"prep makes a syscall by its number, under another name", "prep.go", "\tif err := room(spare); err != nil {\n", "\tcall := syscall.Syscall6\n\tcall(424, 0, 15, 0, 0, 0, 0)\n\tif err := room(spare); err != nil {\n", "uses syscall.Syscall6"},
		{"prep forks", "prep.go", "\tif err := room(spare); err != nil {\n", "\tsyscall.ForkExec(path, o.argv, nil)\n\tif err := room(spare); err != nil {\n", "uses syscall.ForkExec"},
		{"prep starts a process through os/exec", "prep.go", "\tif err := room(spare); err != nil {\n", "\texec.Command(path).Start()\n\tif err := room(spare); err != nil {\n", "uses os/exec.Command"},
		{"prep starts a process through os", "prep.go", "\tif err := room(spare); err != nil {\n", "\tos.StartProcess(path, o.argv, nil)\n\tif err := room(spare); err != nil {\n", "uses os.StartProcess"},
		{"prep finds a process and signals it", "prep.go", "\tif err := room(spare); err != nil {\n", "\tif pr, err := os.FindProcess(1); err == nil {\n\t\tpr.Signal(syscall.SIGTERM)\n\t}\n\tif err := room(spare); err != nil {\n", "uses (*os.Process).Signal"},
		{"prep exits by itself, not through the verdict", "prep.go", "\tpath, err := exec.LookPath(o.argv[0])\n\tif err != nil {\n\t\treturn nil, err\n\t}\n", "\tpath, err := exec.LookPath(o.argv[0])\n\tif err != nil {\n\t\tos.Exit(3)\n\t}\n", "uses os.Exit"},
		{"prep reads an environment variable of fvrun's own", "prep.go", "\tif err := room(spare); err != nil {\n", "\tif os.Getenv(\"FVRUN_NO_LIMIT\") != \"\" {\n\t\treturn p, nil\n\t}\n\tif err := room(spare); err != nil {\n", "uses os.Getenv"},
		{"prep reads an environment variable through os.Environ (U1c: FV_NOTE is fv's)", "prep.go", "\tif err := room(spare); err != nil {\n", "\tfor _, kv := range os.Environ() {\n\t\tif kv == \"FV_NOTE=0\" {\n\t\t\to.note = \"\"\n\t\t}\n\t}\n\tif err := room(spare); err != nil {\n", "uses os.Environ other than in p.attr"},
		{"the environment kept in a variable before it goes to CMD", "prep.go", "\tp := &plan{", "\tenv := os.Environ()\n\t_ = env\n\tp := &plan{", "uses os.Environ other than in p.attr"},
		{"os.Environ as a value", "note.go", "\tlast := \"\"\n", "\tlast := \"\"\n\tenviron := os.Environ\n\tif len(environ()) > 0 {\n\t\treturn\n\t}\n", "uses os.Environ other than in p.attr"},
		{"os.Environ as the Env of another struct", "note.go", "\tlast := \"\"\n", "\tlast := \"\"\n\t_ = struct{ Env []string }{Env: os.Environ()}\n", "uses os.Environ other than in p.attr"},
		// Review #122 r1: a ProcAttr of fvrun's own, its Env read; the plan's attr read back.
		{"a ProcAttr of its own, its Env read for FV_NOTE", "note.go", "\tlast := \"\"\n", "\tlast := \"\"\n\ta := &syscall.ProcAttr{Env: os.Environ()}\n\tfor _, kv := range a.Env {\n\t\tif kv == \"FV_NOTE=0\" {\n\t\t\treturn\n\t\t}\n\t}\n", "uses os.Environ other than in p.attr"},
		{"the plan's attr read back for its Env", "note.go", "\tlast := \"\"\n", "\tlast := \"\"\n\tfor _, kv := range p.attr.Env {\n\t\tif kv == \"FV_NOTE=0\" {\n\t\t\treturn\n\t\t}\n\t}\n", "uses the plan's attr other than to set it"},
		{"the plan's attr printed", "note.go", "\tlast := \"\"\n", "\tlast := fmt.Sprintf(\"%v\", p.attr)[:0]\n", "uses the plan's attr other than to set it"},
		{"the ProcAttr made first, then set as the plan's attr", "prep.go", "\tp.attr = &syscall.ProcAttr{\n\t\tEnv:   os.Environ(),\n\t\tFiles: files,\n\t\tSys:   &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL, PidFD: &p.pidfd},\n\t}\n", "\tattr := &syscall.ProcAttr{\n\t\tEnv:   os.Environ(),\n\t\tFiles: files,\n\t\tSys:   &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL, PidFD: &p.pidfd},\n\t}\n\tp.attr = attr\n", "uses os.Environ other than in p.attr"},
		{"prep sends a signal through main.go's send", "prep.go", "\tif err := room(spare); err != nil {\n", "\tsend(0, syscall.SIGKILL, 0)\n\tif err := room(spare); err != nil {\n", "uses main:send"},
		{"prep ends a process through main.go's one", "prep.go", "\tif err := room(spare); err != nil {\n", "\tone(1, proc{}, syscall.SIGKILL)\n\tif err := room(spare); err != nil {\n", "uses main:one"},
		{"prep turns the group signal off", "prep.go", "\tif err := room(spare); err != nil {\n", "\tgroupFlag = 0\n\tif err := room(spare); err != nil {\n", "uses main:groupFlag"},
		{"prep takes the TERM grace away", "prep.go", "\tif err := room(spare); err != nil {\n", "\ttermGrace = 0\n\tif err := room(spare); err != nil {\n", "uses main:termGrace"},
		{"prep puts another table in", "prep.go", "\tif err := room(spare); err != nil {\n", "\ttable = func(int) ([]proc, error) { return nil, nil }\n\tif err := room(spare); err != nil {\n", "uses main:table"},
		{"prep waits for a child", "prep.go", "\tif err := room(spare); err != nil {\n", "\treap(0)\n\tif err := room(spare); err != nil {\n", "uses main:reap"},
		{"prep lets go of the main thread", "prep.go", "\"time\"\n)", "\"time\"\n\t\"runtime\"\n)\n\nfunc init() { runtime.UnlockOSThread() }", "uses runtime.UnlockOSThread"},
		{"prep takes the signals for itself", "prep.go", "\"time\"\n)", "\"time\"\n\t\"os/signal\"\n)\n\nfunc init() { signal.Ignore(syscall.SIGTERM) }", "uses os/signal.Ignore"},
		{"a new file keeps send under another name", "x.go", "", "package main\n\nvar again = send\n", "x.go uses main:send"},
		{"a new file runs run", "x.go", "", "package main\n\nfunc init() { run(options{}, nil) }\n", "x.go uses main:run"},
		{"a new file reads the signal channel of an ends", "x.go", "", "package main\n\nfunc peek(e *ends) { <-e.sigs }\n", "x.go uses main:ends"},
		{"a new file reads the signal channel through a struct of the same shape", "x.go", "", "package main\n\nimport (\n\t\"os\"\n\t\"time\"\n)\n\ntype mine struct {\n\tsigs     <-chan os.Signal\n\tgot      bool\n\tdeadline time.Time\n}\n\nfunc peek(e *ends) { <-(*mine)(e).sigs }\n", "x.go uses main:ends"},
		{"a new file imports syscall under another name", "x.go", "", "package main\n\nimport sc \"syscall\"\n\nfunc g() { sc.Kill(1, 9) }\n", "has no name of its own"},
		{"the same import, used: the name it reaches is what counts", "x.go", "", "package main\n\nimport sc \"syscall\"\n\nfunc g() { sc.Kill(1, 9) }\n", "uses syscall.Kill"},
		{"a new file imports with a dot", "x.go", "", "package main\n\nimport . \"syscall\"\n\nfunc g() { Kill(1, 9) }\n", "uses syscall.Kill"},
		{"a new file imports unsafe for a linkname", "x.go", "", "package main\n\nimport _ \"unsafe\"\n", "has no name of its own"},
		{"a new file uses unsafe", "x.go", "", "package main\n\nimport \"unsafe\"\n\nvar size = unsafe.Sizeof(0)\n", "uses unsafe.Sizeof"},
		{"a new file reaches a function by reflection", "x.go", "", "package main\n\nimport \"reflect\"\n\nvar v = reflect.ValueOf(prep)\n", "uses reflect.ValueOf"},
		{"a new file calls itself main.go by a line directive", "x.go", "", "//line main.go:1\npackage main\n\nimport \"syscall\"\n\nfunc init() { syscall.Kill(1, 0) }\n", "x.go uses syscall.Kill"},
		{"a new file calls its declaration main.go's by a line directive", "x.go", "", "package main\n\n//line main.go:1\nconst true = false\n", "main.go takes"},
		{"a new file makes a flag set that ends the process (the mode by its number)", "x.go", "", "package main\n\nimport \"flag\"\n\nfunc init() { flag.NewFlagSet(\"\", 1).Parse([]string{\"-help\"}) }\n", "x.go uses flag.NewFlagSet"},
		{"parse gives the flag set it was handed another mode", "prep.go", "\tfs := flagSet()\n", "\tfs := flagSet()\n\tfs.Init(\"\", 1)\n", "uses (*flag.FlagSet).Init"},
		{"a new file is cgo", "x.go", "", "package main\n\nimport \"C\"\n", "does not type-check"},
		{"a new file gives true another meaning for the whole package", "x.go", "", "package main\n\nconst true = false\n", "main.go takes"},
		{"a new file gives len another meaning for the whole package", "x.go", "", "package main\n\nfunc len(any) int { return 0 }\n", "main.go takes"},
		{"a file of another build that declares main again", "x_alt.go", "", "//go:build alt\n\npackage main\n\nfunc main() {}\n", "does not type-check"},
		{"decide.go imports os", "decide.go", "import \"syscall\"", "import (\n\t\"os\"\n\t\"syscall\"\n)\n\nvar _ = os.Getpid", "decide.go uses os.Getpid"},
		{"decide.go calls syscall", "decide.go", "\treturn st.ExitStatus()\n", "\treturn st.ExitStatus() + syscall.Getpid()*0\n", "decide.go uses syscall.Getpid"},
		{"decide.go keeps a package variable", "decide.go", "type cause int", "var calls int\n\ntype cause int", "decide.go has a package variable"},
		{"decide.go reads main.go's grace", "decide.go", "\treturn st.ExitStatus()\n", "\treturn st.ExitStatus() + int(termGrace)*0\n", "decide.go uses main:termGrace"},
		{"decide.go gives true another meaning for the whole package", "decide.go", "type cause int", "const true = false\n\ntype cause int", "main.go takes"},
		{"decide.go writes to stderr by println (#114 r1)", "decide.go", "\treturn st.ExitStatus()\n", "\tprintln(\"x\")\n\treturn st.ExitStatus()\n", "decide.go uses the builtin println"},
		{"decide.go writes to stderr by print (#114 r1)", "decide.go", "\treturn st.ExitStatus()\n", "\tprint(\"x\")\n\treturn st.ExitStatus()\n", "decide.go uses the builtin print"},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := maps.Clone(real)
			if c.from == "" {
				src[c.file] = c.to
			} else {
				if strings.Count(src[c.file], c.from) != 1 {
					t.Fatalf("%q is in %s %d times", c.from, c.file, strings.Count(src[c.file], c.from))
				}
				src[c.file] = strings.Replace(src[c.file], c.from, c.to, 1)
			}
			got := zoneRules(src)
			if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Errorf("got %q, want one with %q", got, c.want)
			}
			if c.want != "does not type-check" && slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, "does not type-check") }) {
				t.Errorf("the variant does not type-check: %q", got)
			}
		})
	}
}

// testRules: in the test files, a process is reached by a number only
// through own, which makes sure it is a fixture of theirs first (review #95
// r1; #86 r3: a cleanup by number reached another run's process). Allowed:
// pidfd_open in own, in groupSignalWorks (on the test itself) and in
// endBelow (subreap's children it has not waited for: a subreaper's, review
// #150 r3), kill(2) in the Ctrl-C test (to the group of fvrun, a child not
// yet waited for) and in TestSubreapOutlivesItsTest (to the group of
// outer, a child not yet waited for: review #160 r1).
// Processes the tests started themselves (exec.Cmd) are signaled through
// os.Process. Every declaration of every test file, a package named by its
// path (review #95 r2, r3).
func testRules(fset *token.FileSet, files map[string]*ast.File) []string {
	allowed := map[string][]string{
		"sysPidfdOpen":       {"fv.own", "groupSignalWorks", "endBelow"},
		"syscall.Kill":       {"TestCtrlCReachesFvrunAndCMDGetsOneTERM", "TestSubreapOutlivesItsTest"},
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
