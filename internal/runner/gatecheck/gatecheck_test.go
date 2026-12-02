//go:build unix

// Package gatecheck checks internal/runner's gate_test.go: it waits on a
// channel only through await and has. A package of its own, so that the
// check reads the runner's source without running it: the runner's test
// binary runs the package's initializers before any of its code, and a
// wait there hung it before a check in it could say why (review #137 r2).
// CI runs it before the other tests.
package gatecheck

import (
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

// The gate tests wait on a channel only through await and has, which also
// watch the other side's end: four times a failure path waited for a side
// that had ended without sending, until the package's timeout (review
// #118 r1, #121 r1-r3). A check that followed calls into the rest of the
// package missed a wait each round (a func value in another file, a generic
// range, a reflect method value, a func variable passed on, a generic
// type's method behind an interface: review #124 r1, r2). So gate_test.go
// is a zone, as fvrun's main.go is: everything its tests run is in it,
// where this check reads it, by the type checker.
//   - Outside await and has: no receive, no select, no range over a channel
//     (a type parameter's too), nothing of reflect. Outside tell, no send
//     (tell gives a value only if there is room; a send to a full channel
//     waited: review #139 r1).
//   - Every function has its Go body here (one implemented in an assembly
//     file ran a receive elsewhere: review #139 r1).
//   - From the rest of its package: constants only, of a basic type or one
//     of a gateImports package (a method of the type could run: review
//     #124 r3, #137 r1).
//   - Its types' methods are in it too (one in another file ran behind an
//     interface: review #137 r1).
//   - Imports: gateImports only, packages none of whose functions receives
//     from a channel it is given (reflect's Select and text/template's range
//     do).
//
// The check reads the package as go builds its tests by default: the files
// go list picks, this architecture's sizes (review #137 r1). A build with
// other arguments (-tags, -overlay, -modfile) is not the one it reads: a
// check that is given go test's arguments is F2d2b's (review #137 r3).
func TestGateTestsWaitThroughAwait(t *testing.T) {
	if err := gateChecked(runnerDir); err != nil {
		t.Error(err)
	}
}

// runnerDir is internal/runner, from this package's directory.
const runnerDir = ".."

// gateChecked is the check on the package in dir as go builds its tests
// there: the files go list picks (its own tests, not an external test
// package; build constraints applied) and this architecture's sizes
// (review #137 r1). Nil if the zone keeps its rules.
func gateChecked(dir string) error {
	src, err := goBuildSource(dir)
	if err != nil {
		return fmt.Errorf("gate check: %v", err)
	}
	imp, err := exportImporter(dir)
	if err != nil {
		return fmt.Errorf("gate check: %v", err)
	}
	ws, err := channelWaits(src, "gate_test.go", imp)
	if err != nil {
		return fmt.Errorf("gate check: %v", err)
	}
	var lines []string
	for _, w := range ws {
		lines = append(lines, fmt.Sprintf("%s: %s, in %s: %s", w.at, w.what, w.fn, gateFixes[w.kind]))
	}
	if len(lines) > 0 {
		return errors.New("gate_test.go waits outside await and has (TestGateTestsWaitThroughAwait):\n" + strings.Join(lines, "\n"))
	}
	return nil
}

// goBuildSource is the package in dir as go builds its tests, file name:
// source: its files and its own test files, as go list picks them. A
// package with cgo files is refused: what cgo makes of them is not source
// the check can read (review #139 r1).
func goBuildSource(dir string) (map[string]string, error) {
	cmd := exec.Command("go", "list", "-f", `{{join .CgoFiles " "}}{{"\n"}}{{join .GoFiles " "}} {{join .TestGoFiles " "}}`, ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v", err)
	}
	cgo, names, _ := strings.Cut(string(out), "\n")
	if cgo != "" {
		return nil, fmt.Errorf("%s: cgo files, which the check cannot type-check as go builds them: keep cgo out of this package", cgo)
	}
	src := map[string]string{}
	for _, name := range strings.Fields(names) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		src[name] = string(b)
	}
	return src, nil
}

// The check reads the package go builds: an external test package and a
// file for another system are not the zone's package, and sizes are this
// architecture's (review #137 r1); what the zone does is still found.
func TestGateCheckReadsWhatGoBuilds(t *testing.T) {
	other := "windows"
	if runtime.GOOS == other {
		other = "linux"
	}
	word := unsafe.Sizeof(uintptr(0))
	dir := gateModule(t, map[string]string{
		"ext_test.go":               "package p_test\n",
		"sys_" + other + "_test.go": "package p\n\nvar _ = notOnThisSystem\n",
		// Of length 0 at this word size only (the gc amd64 sizes go/types
		// takes by default make it negative on 386).
		"size_test.go": fmt.Sprintf("package p\n\nimport \"unsafe\"\n\nvar _ [%d - unsafe.Sizeof(uintptr(0))]int\n", word),
	})
	err := gateChecked(dir)
	if err == nil || !strings.Contains(err.Error(), gateModuleWaits) || strings.Contains(err.Error(), "gate check:") {
		t.Errorf("gateChecked = %v, want only the zone's waits", err)
	}
}

// A wait in an initializer is found: the check reads it, it does not run
// it (review #137 r2: a test binary runs it before TestMain). gateModule's
// package waits in one, and a run of the package's tests would hang.
func TestTheCheckDoesNotRunThePackage(t *testing.T) {
	err := gateChecked(gateModule(t, nil))
	if err == nil || !strings.Contains(err.Error(), "gate_test.go:3:9: a receive, in a declaration") {
		t.Errorf("gateChecked = %v, want the receive in the initializer", err)
	}
}

// A package with cgo files is refused: the check cannot read what cgo makes
// of them as go builds them (review #139 r1). go list puts a file that
// imports "C" among the cgo files when cgo is on.
func TestGateCheckRefusesCgo(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	dir := gateModule(t, map[string]string{"c.go": "package p\n\nimport \"C\"\n\nfunc fromC() {}\n"})
	if err := gateChecked(dir); err == nil || !strings.Contains(err.Error(), "c.go: cgo files") {
		t.Errorf("gateChecked = %v, want the cgo file refused", err)
	}
}

// await, has and tell may wait or send by their text, not their name: each
// changed so that it waits, on the real file, is refused (review #139 r2:
// tell without its default waited on a full channel).
func TestTheWaitersArePinned(t *testing.T) {
	src, err := goBuildSource(runnerDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ fn, old, new string }{
		{"tell", "\tcase ch <- struct{}{}:\n\tdefault:\n", "\tcase ch <- struct{}{}:\n"},
		{"has", "\t\treturn true\n\tdefault:\n\t\treturn false\n", "\t\treturn true\n"},
		{"await", "\tcases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)})\n", ""},
	} {
		text := waiters[c.fn]
		if !strings.Contains(text, c.old) || strings.Count(src["gate_test.go"], text) != 1 {
			t.Fatalf("%s: the real file does not have the text to change", c.fn)
		}
		changed := maps.Clone(src)
		changed["gate_test.go"] = strings.Replace(src["gate_test.go"], text, strings.Replace(text, c.old, c.new, 1), 1)
		got := waitsIn(t, changed, "gate_test.go")
		if !slices.Contains(got, c.fn+": is not its text in waiters") {
			t.Errorf("%s changed to wait: found %q, want it refused", c.fn, got)
		}
	}
}

// gateModule writes a module p whose gate_test.go receives outside await,
// in an initializer and in wait (gateModuleWaits), and files, and returns
// its directory. Out of any Go workspace (GOWORK=off): it is not in one
// (review #137 r2).
func gateModule(t *testing.T, files map[string]string) string {
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	files = maps.Clone(files)
	if files == nil {
		files = map[string]string{}
	}
	files["go.mod"] = "module p\n\ngo 1.22\n"
	files["gate_test.go"] = "package p\n\nvar _ = <-make(chan int)\n\nfunc wait(c chan int) { <-c }\n"
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// gateModuleWaits are the lines gateChecked says for gateModule's gate file.
const gateModuleWaits = "gate_test.go:3:9: a receive, in a declaration: wait with await(ch, end{what, theOtherSidesEnd}), which stops when that side ends, or look with has(ch)\n" +
	"gate_test.go:5:25: a receive, in wait"

// waiters are the zone's functions that may wait (await, has) or send
// (tell), by their whole text from func to the closing brace: by the name
// alone, a tell whose default was taken out waited on a full channel and
// passed (review #139 r2).
var waiters = map[string]string{"await": awaitText, "has": hasText, "tell": tellText}

const (
	awaitText = `func await(ch <-chan struct{}, ends ...end) (why string) {
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	cases := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)}}
	for _, e := range ends {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(e.ch)})
	}
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)})
	i, _, _ := reflect.Select(cases)
	switch {
	case i == 0 || has(ch):
		return ""
	case i == len(cases)-1:
		return "not within " + waitBound.String()
	}
	return ends[i-1].what + " first"
}`
	hasText = `func has(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}`
	tellText = `func tell(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}`
)

// gateImports are the packages gate_test.go may import.
var gateImports = []string{"errors", "go/ast", "go/parser", "go/token", "io", "maps", "net", "os", "os/exec",
	"path/filepath", "reflect", "slices", "strconv", "strings", "sync", "testing", "time"}

// A chanWait is one thing in the zone that this check refuses: where, in
// which function, what, and its kind.
type chanWait struct {
	at, fn, what string
	kind         waitKind
}

type waitKind int

const (
	aWait    waitKind = iota // a receive, a select, a range over a channel, reflect
	aSend                    // a send
	outside                  // a name from the rest of the package, a function without its body
	unpinned                 // await, has or tell, changed
	anImport
)

var gateFixes = map[waitKind]string{
	aWait: "wait with await(ch, end{what, theOtherSidesEnd}), which stops when that side ends, or look with has(ch)",
	aSend: "give with tell(ch), which does not wait: make ch with room for what is told",
	outside: "gate_test.go takes only constants of a basic type or a gateImports package's from the rest of its package, " +
		"and its types' methods and its functions' bodies are in it, so that what its tests run is all here, " +
		"where TestGateTestsWaitThroughAwait reads it: write what it needs in gate_test.go",
	unpinned: "await, has and tell may wait or send by their whole text, not their name (a tell without its default " +
		"waited: review #139 r2): change one only with its text in gatecheck's waiters",
	anImport: "add it to gateImports only if none of its functions receives from a channel it is given " +
		"(reflect's Select and text/template's range do)",
}

// channelWaits type-checks src (file name: Go source, one package; imp
// for its imports; this architecture's sizes) and returns what the zone,
// the file named zone, may not do (TestGateTestsWaitThroughAwait). await
// and has, the zone's functions of those names, may wait.
func channelWaits(src map[string]string, zone string, imp gotypes.Importer) ([]chanWait, error) {
	fset := token.NewFileSet()
	var files []*ast.File
	var z *ast.File
	for _, name := range slices.Sorted(maps.Keys(src)) {
		f, err := parser.ParseFile(fset, name, src[name], 0)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
		if name == zone {
			z = f
		}
	}
	if z == nil {
		return nil, fmt.Errorf("no %s", zone)
	}
	info := &gotypes.Info{Types: map[ast.Expr]gotypes.TypeAndValue{}, Uses: map[*ast.Ident]gotypes.Object{}}
	conf := &gotypes.Config{Importer: imp, Sizes: gotypes.SizesFor("gc", runtime.GOARCH)}
	pkg, err := conf.Check("p", fset, files, info)
	if err != nil {
		return nil, err
	}
	// The file on disk, not what a //line directive says (review #124 r3).
	at := func(pos token.Pos) token.Position { return fset.PositionFor(pos, false) }
	fileOf := func(obj gotypes.Object) string { return at(obj.Pos()).Filename }
	var out []chanWait
	for _, is := range z.Imports {
		if path, _ := strconv.Unquote(is.Path.Value); !slices.Contains(gateImports, path) {
			out = append(out, chanWait{at(is.Pos()).String(), "the imports", "imports " + path, anImport})
		}
	}
	for _, d := range z.Decls {
		fn, mayWait, maySend := "a declaration", false, false
		if fd, ok := d.(*ast.FuncDecl); ok {
			fn = fd.Name.Name
			if pin, ok := waiters[fn]; ok && fd.Recv == nil {
				f := fset.File(fd.Pos())
				if src[zone][f.Offset(fd.Pos()):f.Offset(fd.End())] == pin {
					mayWait, maySend = fn != "tell", fn == "tell"
				} else {
					out = append(out, chanWait{at(fd.Pos()).String(), fn, "is not its text in waiters", unpinned})
				}
			}
			if fd.Body == nil {
				out = append(out, chanWait{at(fd.Pos()).String(), fn, "has no Go body", outside})
			}
		}
		found := func(n ast.Node, what string, kind waitKind) {
			if kind != aWait || !mayWait && !(maySend && what == "a select") {
				out = append(out, chanWait{at(n.Pos()).String(), fn, what, kind})
			}
		}
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SendStmt:
				if !maySend {
					found(n, "a send", aSend)
				}
			case *ast.UnaryExpr:
				if n.Op == token.ARROW {
					found(n, "a receive", aWait)
				}
			case *ast.SelectStmt:
				found(n, "a select", aWait)
			case *ast.RangeStmt:
				if mayBeChan(info.TypeOf(n.X)) {
					found(n, "a range over a channel", aWait)
				}
			case *ast.Ident:
				obj := info.Uses[n]
				switch {
				case obj == nil || obj.Pkg() == nil: // a definition, the universe's
				case obj.Pkg().Path() == "reflect":
					found(n, "uses reflect."+obj.Name(), aWait)
				case obj.Pkg() == pkg && fileOf(obj) != zone && !plainConst(obj):
					found(n, "uses "+obj.Name()+" from "+fileOf(obj), outside)
				}
			}
			return true
		})
	}
	// The methods of the zone's types: in the zone (review #137 r1).
	for _, name := range pkg.Scope().Names() {
		tn, ok := pkg.Scope().Lookup(name).(*gotypes.TypeName)
		if !ok || tn.IsAlias() || fileOf(tn) != zone {
			continue
		}
		if nt, ok := tn.Type().(*gotypes.Named); ok {
			for i := range nt.NumMethods() {
				if m := nt.Method(i); fileOf(m) != zone {
					out = append(out, chanWait{at(m.Pos()).String(), name, "has its method " + m.Name() + " in " + fileOf(m), outside})
				}
			}
		}
	}
	return out, nil
}

// plainConst: obj is a constant of a basic type or of a gateImports
// package's type, under any alias: its methods, if any, are of a package
// the zone may import (review #124 r3, #137 r1).
func plainConst(obj gotypes.Object) bool {
	c, ok := obj.(*gotypes.Const)
	if !ok {
		return false
	}
	n, ok := gotypes.Unalias(c.Type()).(*gotypes.Named)
	return !ok || n.Obj().Pkg() != nil && slices.Contains(gateImports, n.Obj().Pkg().Path())
}

// mayBeChan: t is a channel, or a type parameter one of whose types is.
func mayBeChan(t gotypes.Type) bool {
	switch t := t.(type) {
	case *gotypes.TypeParam:
		return mayBeChan(t.Constraint())
	case *gotypes.Union:
		for i := range t.Len() {
			if mayBeChan(t.Term(i).Type()) {
				return true
			}
		}
		return false
	}
	switch u := t.Underlying().(type) {
	case *gotypes.Chan:
		return true
	case *gotypes.Interface:
		for i := range u.NumEmbeddeds() {
			if mayBeChan(u.EmbeddedType(i)) {
				return true
			}
		}
	}
	return false
}

// exportImporter imports this package's dependencies, its tests' too, from
// the export data the go command builds for them.
func exportImporter(dir string) (gotypes.Importer, error) {
	cmd := exec.Command("go", "list", "-test", "-deps", "-export", "-f", "{{.ImportPath}}\t{{.Export}}", ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -export: %v", err)
	}
	export := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if path, file, ok := strings.Cut(l, "\t"); ok && file != "" && !strings.Contains(path, " [") { // not a test variant
			export[path] = file
		}
	}
	return importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) {
		file, ok := export[path]
		if !ok {
			return nil, errors.New("no export data for " + path)
		}
		return os.Open(file)
	}), nil
}

// waitsIn: channelWaits as "FUNC: WHAT" lines, for the tests below.
func waitsIn(t *testing.T, src map[string]string, zone string) []string {
	imp, err := exportImporter(runnerDir)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := channelWaits(src, zone, imp)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range ws {
		got = append(got, w.fn+": "+w.what)
	}
	return got
}

// channelWaits refuses each way of waiting in the zone outside await and
// has (their texts; a method named has is not it), a send outside tell, a function without its Go body, and each name
// the zone takes from the rest of its package but a constant of another
// package's type, by type: a range over a slice, tell's select, the zone's
// own functions and types are not refused. The package is
// three files, as the runner's is.
func TestChannelWaitsAreFound(t *testing.T) {
	src := map[string]string{
		"zone_test.go": `package p

import (
	"fmt"
	"reflect"
	"time"
)

` + awaitText + "\n" + hasText + "\n" + tellText + `
type end struct {
	what string
	ch   <-chan struct{}
}

func (end) has(ch chan int) { <-ch }
func tellAgain(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	}
}
func recv(ch chan int)                    { <-ch }
func assign(ch chan int) (v int, ok bool) { v, ok = <-ch; return }
func sel(ch chan int) {
	select {
	case ch <- 1:
	}
}
func rng(ch chan int)                    { for range ch {} }
func rngParam[C ~chan struct{}](c C)     { for range c {} }
func rngNamed[C chanLike](c C)           { for range c {} }
func lit(ch chan int)                    { go func() { <-ch }() }
func viaReflect(ch chan int)             { reflect.ValueOf(ch).Recv() }
func viaMethodValue(ch chan int)         { r := reflect.ValueOf(ch).TryRecv; r() }
func viaHelper(ch chan int)              { helper(ch) }
func viaVar(ch chan struct{})            { f := indirect; f(ch) }
func viaField(s *server)                 { s.hook(1) }
func viaType(c chan int) {
	var w interface{ wait(chan int) } = typed[int]{}
	w.wait(c)
}
func viaConst()                          { _ = named; _ = time.Duration(bound); _ = fromOtherPkg }
func viaOwnType()                        { var r interface{ Read([]byte) (int, error) } = ownReader{}; r.Read(nil) }
func viaOtherImport()                    { fmt.Sprint() }

func rngSlice(s []int)                   { for range s {} }
func rngSliceParam[S ~[]int](s S)        { for range s {} }
func send(ch chan int)                   { ch <- 1 }
func viaTell(ch chan struct{})           { tell(ch) }
func noBody(ch chan int)
func sleeps()                            { time.Sleep(time.Millisecond) }
func viaAwait(ch chan struct{})          { await(ch); has(ch) }
func viaZone(ch chan struct{})           { var w interface{ ok() } = own{}; w.ok(); viaAwait(ch); _ = otherConst; _ = allowedPkg }

type own struct{}

func (own) ok() {}

type ownReader struct{}
`,
		"other_test.go": `package p

import (
	"time"

	"github.com/coder/websocket"
)

func helper(ch chan int) { <-ch }

var indirect = func(c chan struct{}) { <-c }

type server struct{ hook func(int) }

type typed[T any] struct{}

func (typed[T]) wait(c chan T) { <-c }

type chanLike interface{ ~chan int }

type stringer int

func (stringer) String() string { select {} }

const named stringer = 1
const bound = 5
const waitBound = time.Second
const otherConst = "x"
const allowedPkg = time.Second
const fromOtherPkg = websocket.MessageText

func (ownReader) Read([]byte) (int, error) { select {} }
`,
		"p.go": `package p
`,
	}
	got := waitsIn(t, src, "zone_test.go")
	want := []string{
		"the imports: imports fmt",
		"has: a receive", "tellAgain: a select", "tellAgain: a send",
		"recv: a receive", "assign: a receive", "sel: a select", "sel: a send", "rng: a range over a channel",
		"rngParam: a range over a channel", "rngNamed: uses chanLike from other_test.go", "rngNamed: a range over a channel",
		"lit: a receive", "viaReflect: uses reflect.ValueOf", "viaReflect: uses reflect.Recv",
		"viaMethodValue: uses reflect.ValueOf", "viaMethodValue: uses reflect.TryRecv",
		"viaHelper: uses helper from other_test.go", "viaVar: uses indirect from other_test.go",
		"viaField: uses server from other_test.go", "viaField: uses hook from other_test.go",
		"viaType: uses typed from other_test.go", "viaConst: uses named from other_test.go",
		"viaConst: uses fromOtherPkg from other_test.go",
		"send: a send", "noBody: has no Go body",
		"ownReader: has its method Read in other_test.go",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}

// The waits review #124 r1, r2 and r3, #137 r1, #137 r2 (a receive in
// an initializer) and #139 r1 (a function in assembly, a send to a full
// channel) added to the real files, each of which the check of that
// round let through and the test it was in hung on, are found in this
// package as it is.
func TestTheRunnersFilesCatchReview124(t *testing.T) {
	src, err := goBuildSource(runnerDir)
	if err != nil {
		t.Fatal(err)
	}
	src["gate_test.go"] += `
func reviewGenericRange[C ~chan struct{}](c C) { for range c {} }
func reviewCallsIndirect(c chan struct{})      { reviewIndirectWait(c) }
func reviewRecvValue(c chan struct{})          { recv := reflect.ValueOf(c).Recv; recv() }
func reviewRegisters(t *testing.T)             { t.Cleanup(reviewCleanup) }
func reviewCallsTyped(c chan struct{}) {
	var w interface{ reviewWait(chan struct{}) } = reviewTypedWaiter[struct{}]{}
	w.reviewWait(c)
}
func reviewCallsLined(c chan struct{})  { reviewLined(c) }
func reviewReadsAliased()               { io.Copy(io.Discard, reviewTypedConst) }
func reviewReadsGateType()              { io.Copy(io.Discard, reviewGateReader{}) }
func reviewReadsImported()              { _ = reviewImportedConst }
func reviewCallsAsm(c chan struct{})    { reviewAsm(c) }
func reviewAsm(c chan struct{})
func reviewSends(c chan struct{})       { c <- struct{}{} }

var reviewInitWait = func() int { <-make(chan int); return 0 }()

type reviewGateReader struct{}
`
	src["fake_test.go"] += `
var reviewIndirectWait = func(c <-chan struct{}) { <-c }
var reviewNever = make(chan struct{})
var reviewCleanup = func() { <-reviewNever }

type reviewTypedWaiter[T any] struct{}

func (reviewTypedWaiter[T]) reviewWait(c chan T) { <-c }

//line gate_test.go:1
func reviewLined(c chan struct{}) { <-c }

type reviewReader int

func (reviewReader) Read([]byte) (int, error) { <-reviewNever; return 0, nil }

type reviewReaderAlias = reviewReader

const reviewTypedConst reviewReaderAlias = 1

func (reviewGateReader) Read([]byte) (int, error) { <-reviewNever; return 0, nil }

const reviewImportedConst = websocket.MessageText
`
	got := waitsIn(t, src, "gate_test.go")
	want := []string{
		"reviewGenericRange: a range over a channel",
		"reviewCallsIndirect: uses reviewIndirectWait from fake_test.go",
		"reviewRecvValue: uses reflect.ValueOf", "reviewRecvValue: uses reflect.Recv",
		"reviewRegisters: uses reviewCleanup from fake_test.go",
		"reviewCallsTyped: uses reviewTypedWaiter from fake_test.go",
		"reviewCallsLined: uses reviewLined from fake_test.go",
		"reviewReadsAliased: uses reviewTypedConst from fake_test.go",
		"reviewReadsImported: uses reviewImportedConst from fake_test.go",
		"reviewAsm: has no Go body", "reviewSends: a send",
		"a declaration: a receive",
		"reviewGateReader: has its method Read in fake_test.go",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}
