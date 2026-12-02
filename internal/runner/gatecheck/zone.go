//go:build unix

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"maps"
	"slices"
	"strconv"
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
// Which files and export data are the package's is the go command's to
// say: main.go reads what go vet hands it.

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
		"where the gate check reads it: write what it needs in gate_test.go",
	unpinned: "await, has and tell may wait or send by their whole text, not their name (a tell without its default " +
		"waited: review #139 r2): change one only with its text in gatecheck's waiters",
	anImport: "add it to gateImports only if none of its functions receives from a channel it is given " +
		"(reflect's Select and text/template's range do)",
}

// A build is what the go command says of the build the files are in: where
// its imports' export data is, the architecture, the language version.
// main fills it from the unit go vet hands over; nothing in it is worked out
// here.
type build struct {
	imp       gotypes.Importer
	arch      string // GOARCH
	goVersion string // "go1.27.4"; "" for any
}

// channelWaits type-checks src (file name: Go source, one package) in the
// build b and returns what the zone, the file named zone, may not do.
// await, has and tell, the zone's functions of those names and texts, may
// wait or send.
func channelWaits(src map[string]string, zone string, b build) ([]chanWait, error) {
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
	sizes := gotypes.SizesFor("gc", b.arch)
	if sizes == nil {
		return nil, fmt.Errorf("no sizes for GOARCH %q", b.arch)
	}
	conf := &gotypes.Config{Importer: b.imp, Sizes: sizes, GoVersion: b.goVersion}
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
