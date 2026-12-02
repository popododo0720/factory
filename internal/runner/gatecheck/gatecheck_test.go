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
	"go/build/constraint"
	"go/importer"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
//     (a type parameter's too), nothing of reflect.
//   - From the rest of its package: constants only, of a basic type or one
//     of a gateImports package (a method of the type could run: review
//     #124 r3, #137 r1).
//   - Its types' methods are in it too (one in another file ran behind an
//     interface: review #137 r1).
//   - Imports: gateImports only, packages none of whose functions receives
//     from a channel it is given (reflect's Select and text/template's range
//     do).
//
// The check reads the package as go builds its tests: the files go list
// picks, this architecture's sizes (review #137 r1). It refuses to check a
// build it cannot see the same way: a file under a build tag that is not
// the system's (go test -tags is not passed to the test), and an overlay
// in GOFLAGS (it reads the files on disk) (review #137 r2).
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
	if err := sameBuild(dir); err != nil {
		return fmt.Errorf("gate check: %v", err)
	}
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
// source: its files and its own test files, as go list picks them.
func goBuildSource(dir string) (map[string]string, error) {
	cmd := exec.Command("go", "list", "-f", `{{join .GoFiles "\n"}}{{"\n"}}{{join .TestGoFiles "\n"}}`, ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v", err)
	}
	src := map[string]string{}
	for _, name := range strings.Fields(string(out)) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		src[name] = string(b)
	}
	return src, nil
}

// sameBuild: the files go list picks here are the files go test builds,
// with what it builds them from: no file in dir is under a tag but the
// system's (unix, an OS or architecture, cgo, gc, gccgo, a Go version),
// and GOFLAGS has no -overlay. Else why not.
func sameBuild(dir string) error {
	out, err := exec.Command("go", "env", "GOFLAGS").Output()
	if err != nil {
		return fmt.Errorf("go env GOFLAGS: %v", err)
	}
	if strings.Contains(string(out), "-overlay") {
		return errors.New("GOFLAGS has -overlay: the check reads the files on disk, not the overlay go builds")
	}
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return err
	}
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "package ") {
				break
			}
			if !constraint.IsGoBuild(line) {
				continue
			}
			expr, err := constraint.Parse(line)
			if err != nil {
				return fmt.Errorf("%s: %v", filepath.Base(name), err)
			}
			var odd []string
			expr.Eval(func(tag string) bool {
				if !systemTag(tag) {
					odd = append(odd, tag)
				}
				return true
			})
			if len(odd) > 0 {
				return fmt.Errorf("%s is under the build tag %s, which go test -tags may set and the check cannot see: "+
					"use a system's tag (unix, an OS, an architecture), or none", filepath.Base(name), strings.Join(odd, ", "))
			}
		}
	}
	return nil
}

// systemTag: tag is set by the system go builds for, not by -tags.
func systemTag(tag string) bool {
	return slices.Contains(systemTags, tag) || goVersionTag.MatchString(tag)
}

var (
	systemTags = []string{"unix", "cgo", "gc", "gccgo",
		"aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "js", "linux", "netbsd", "openbsd", "plan9", "solaris", "wasip1", "windows", "zos",
		"386", "amd64", "arm", "arm64", "loong64", "mips", "mips64", "mips64le", "mipsle", "ppc64", "ppc64le", "riscv64", "s390x", "wasm"}
	goVersionTag = regexp.MustCompile(`^go1\.[0-9]+$`)
)

// The check refuses a build it cannot see as go test does (review #137
// r2): a file under a tag of -tags, and an overlay.
func TestGateCheckRefusesABuildItCannotSee(t *testing.T) {
	dir := gateModule(t, map[string]string{"tagged_test.go": "//go:build gateReview\n\npackage p\n"})
	if err := gateChecked(dir); err == nil || !strings.Contains(err.Error(), "tagged_test.go is under the build tag gateReview") {
		t.Errorf("a file under a tag: gateChecked = %v", err)
	}
	dir = gateModule(t, map[string]string{"system_test.go": "//go:build unix || windows || go1.22\n\npackage p\n"})
	if err := gateChecked(dir); err == nil || strings.Contains(err.Error(), "gate check:") {
		t.Errorf("a file under the system's tags: gateChecked = %v, want the zone's waits only", err)
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlay, []byte(`{"Replace":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "-overlay="+overlay)
	if err := gateChecked(dir); err == nil || !strings.Contains(err.Error(), "GOFLAGS has -overlay") {
		t.Errorf("an overlay: gateChecked = %v", err)
	}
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
	outside: "gate_test.go takes only constants of a basic type or a gateImports package's from the rest of its package, " +
		"and its types' methods are in it, so that what its tests run is all here, " +
		"where TestGateTestsWaitThroughAwait reads it: write what it needs in gate_test.go",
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
func viaConst()                          { _ = named; _ = time.Duration(bound); _ = fromOtherPkg }
func viaOwnType()                        { var r interface{ Read([]byte) (int, error) } = ownReader{}; r.Read(nil) }
func viaOtherImport()                    { fmt.Sprint() }

func rngSlice(s []int)                   { for range s {} }
func rngSliceParam[S ~[]int](s S)        { for range s {} }
func send(ch chan int)                   { ch <- 1 }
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
		"recv: a receive", "assign: a receive", "sel: a select", "rng: a range over a channel",
		"rngParam: a range over a channel", "rngNamed: uses chanLike from other_test.go", "rngNamed: a range over a channel",
		"lit: a receive", "viaReflect: uses reflect.ValueOf", "viaReflect: uses reflect.Recv",
		"viaMethodValue: uses reflect.ValueOf", "viaMethodValue: uses reflect.TryRecv",
		"viaHelper: uses helper from other_test.go", "viaVar: uses indirect from other_test.go",
		"viaField: uses server from other_test.go", "viaField: uses hook from other_test.go",
		"viaType: uses typed from other_test.go", "viaConst: uses named from other_test.go",
		"viaConst: uses fromOtherPkg from other_test.go",
		"ownReader: has its method Read in other_test.go",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}

// The waits review #124 r1, r2 and r3 and #137 r1 added to the real
// files, each of which the check of that round let through and the test it
// was in hung on, are found in this package as it is.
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
		"a declaration: a receive",
		"reviewGateReader: has its method Read in fake_test.go",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}
