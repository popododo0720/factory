//go:build unix

package runner

// TestGateTestsWaitThroughAwait and the checker it runs: the gate's file
// waits on a channel only through await and has.

import (
	"errors"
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
	"slices"
	"strconv"
	"strings"
	"testing"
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
//     (a type parameter's too), nothing of reflect.
//   - From the rest of its package: constants only, of a type not of this
//     package (a method of the type could run).
//   - Imports: gateImports only, packages none of whose functions receives
//     from a channel it is given (reflect's Select and text/template's range
//     do).
func TestGateTestsWaitThroughAwait(t *testing.T) {
	src := map[string]string{}
	names, _ := filepath.Glob("*.go")
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src[name] = string(b)
	}
	for _, w := range channelWaits(t, src, "gate_test.go", exportImporter(t)) {
		t.Errorf("%s: %s, in %s: %s", w.at, w.what, w.fn, gateFixes[w.kind])
	}
}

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
	aWait   waitKind = iota // a receive, a select, a range over a channel, reflect
	outside                 // a name from the rest of the package
	anImport
)

var gateFixes = map[waitKind]string{
	aWait: "wait with await(ch, end{what, theOtherSidesEnd}), which stops when that side ends, or look with has(ch)",
	outside: "gate_test.go takes only constants from the rest of its package, so that what its tests run is all here, " +
		"where TestGateTestsWaitThroughAwait reads it: write what it needs in gate_test.go",
	anImport: "add it to gateImports only if none of its functions receives from a channel it is given " +
		"(reflect's Select and text/template's range do)",
}

// channelWaits type-checks src (file name: Go source, one package; imp
// for its imports) and returns what the zone, the file named zone, may not
// do (TestGateTestsWaitThroughAwait). await and has, the zone's functions
// of those names, may wait.
func channelWaits(t *testing.T, src map[string]string, zone string, imp gotypes.Importer) []chanWait {
	fset := token.NewFileSet()
	var files []*ast.File
	var z *ast.File
	for _, name := range slices.Sorted(maps.Keys(src)) {
		f, err := parser.ParseFile(fset, name, src[name], 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
		if name == zone {
			z = f
		}
	}
	if z == nil {
		t.Fatalf("no %s", zone)
	}
	info := &gotypes.Info{Types: map[ast.Expr]gotypes.TypeAndValue{}, Uses: map[*ast.Ident]gotypes.Object{}}
	pkg, err := (&gotypes.Config{Importer: imp}).Check("p", fset, files, info)
	if err != nil {
		t.Fatal(err)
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
		fn, mayWait := "a declaration", false
		if fd, ok := d.(*ast.FuncDecl); ok {
			fn = fd.Name.Name
			mayWait = fd.Recv == nil && (fn == "await" || fn == "has")
		}
		found := func(n ast.Node, what string, kind waitKind) {
			if kind != aWait || !mayWait {
				out = append(out, chanWait{at(n.Pos()).String(), fn, what, kind})
			}
		}
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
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
				case obj.Pkg() == pkg && fileOf(obj) != zone && !constOfOthers(obj, pkg):
					found(n, "uses "+obj.Name()+" from "+fileOf(obj), outside)
				}
			}
			return true
		})
	}
	return out
}

// constOfOthers: obj is a constant whose type is not of pkg, under any
// alias (review #124 r3).
func constOfOthers(obj gotypes.Object, pkg *gotypes.Package) bool {
	c, ok := obj.(*gotypes.Const)
	if !ok {
		return false
	}
	n, ok := gotypes.Unalias(c.Type()).(*gotypes.Named)
	return !ok || n.Obj().Pkg() != pkg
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
func exportImporter(t *testing.T) gotypes.Importer {
	out, err := exec.Command("go", "list", "-test", "-deps", "-export", "-f", "{{.ImportPath}}\t{{.Export}}", ".").Output()
	if err != nil {
		t.Fatalf("go list -export: %v", err)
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
	})
}

// channelWaits refuses each way of waiting in the zone outside await and
// has, and each name the zone takes from the rest of its package but a
// constant of another package's type, by type: a range over a slice, a
// send, the zone's own functions and types are not refused. The package is
// three files, as the runner's is.
func TestChannelWaitsAreFound(t *testing.T) {
	src := map[string]string{
		"zone_test.go": `package p

import (
	"fmt"
	"reflect"
	"time"
)

func await(ch <-chan struct{}) string { reflect.Select(nil); <-ch; return "" }
func has(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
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
func viaConst()                          { _ = named; _ = time.Duration(bound) }
func viaOtherImport()                    { fmt.Sprint() }

func rngSlice(s []int)                   { for range s {} }
func rngSliceParam[S ~[]int](s S)        { for range s {} }
func send(ch chan int)                   { ch <- 1 }
func sleeps()                            { time.Sleep(time.Millisecond) }
func viaAwait(ch chan struct{})          { await(ch); has(ch) }
func viaZone(ch chan struct{})           { var w interface{ ok() } = own{}; w.ok(); viaAwait(ch); _ = otherConst }

type own struct{}

func (own) ok() {}
`,
		"other_test.go": `package p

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
const otherConst = "x"
`,
		"p.go": `package p
`,
	}
	var got []string
	for _, w := range channelWaits(t, src, "zone_test.go", exportImporter(t)) {
		got = append(got, w.fn+": "+w.what)
	}
	want := []string{
		"the imports: imports fmt",
		"recv: a receive", "assign: a receive", "sel: a select", "rng: a range over a channel",
		"rngParam: a range over a channel", "rngNamed: uses chanLike from other_test.go", "rngNamed: a range over a channel",
		"lit: a receive", "viaReflect: uses reflect.ValueOf", "viaReflect: uses reflect.Recv",
		"viaMethodValue: uses reflect.ValueOf", "viaMethodValue: uses reflect.TryRecv",
		"viaHelper: uses helper from other_test.go", "viaVar: uses indirect from other_test.go",
		"viaField: uses server from other_test.go", "viaField: uses hook from other_test.go",
		"viaType: uses typed from other_test.go", "viaConst: uses named from other_test.go",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}

// The waits review #124 r1, r2 and r3 added to the real files, each of which
// the check of that round let through and the test it was in hung on, are
// found in this package as it is.
func TestTheRunnersFilesCatchReview124(t *testing.T) {
	src := map[string]string{}
	names, _ := filepath.Glob("*.go")
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src[name] = string(b)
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
`
	var got []string
	for _, w := range channelWaits(t, src, "gate_test.go", exportImporter(t)) {
		got = append(got, w.fn+": "+w.what)
	}
	want := []string{
		"reviewGenericRange: a range over a channel",
		"reviewCallsIndirect: uses reviewIndirectWait from fake_test.go",
		"reviewRecvValue: uses reflect.ValueOf", "reviewRecvValue: uses reflect.Recv",
		"reviewRegisters: uses reviewCleanup from fake_test.go",
		"reviewCallsTyped: uses reviewTypedWaiter from fake_test.go",
		"reviewCallsLined: uses reviewLined from fake_test.go",
		"reviewReadsAliased: uses reviewTypedConst from fake_test.go",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}
