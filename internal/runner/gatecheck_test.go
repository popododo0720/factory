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
	"strings"
	"testing"
)

// The gate tests wait on a channel only through await and has, which also
// watch the other side's end: four times a failure path waited for a side
// that had ended without sending, until the package's timeout (review
// #118 r1, #121 r1-r3). Read by the type checker, not by spelling: a
// receive, a select, a range over a channel (a type parameter's too),
// reflect's receive or select, and whatever gate_test.go calls or names
// that does any of these, at any depth: a function or method of this
// package, a func value (every value the package gives that variable,
// field or parameter), an interface method (every type of the package that
// has it). A func value whose values this check cannot see is refused too.
func TestGateTestsWaitThroughAwait(t *testing.T) {
	names, _ := filepath.Glob("*.go")
	src := map[string]string{}
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src[name] = string(b)
	}
	for _, w := range channelWaits(t, src, "gate_test.go", exportImporter(t)) {
		t.Errorf("%s: %s, in %s: wait with await(ch, end{what, theOtherSidesEnd}), which stops when that side ends, or look with has(ch); call a named function, not a func value this check cannot follow", w.at, w.what, w.fn)
	}
}

// A chanWait is one wait on a channel outside await and has: where, in
// which function, and what.
type chanWait struct{ at, fn, what string }

// verdict: whether running something may wait on a channel.
type verdict int

const (
	noWait  verdict = iota
	unknown         // through a func value this check cannot follow
	waits
)

// waitChecker is a type-checked package and what it knows of each of its
// functions and func values.
type waitChecker struct {
	fset    *token.FileSet
	info    *gotypes.Info
	funcs   map[gotypes.Object]*ast.FuncDecl // every function and method, generic ones by their origin
	values  map[gotypes.Object][]ast.Expr    // every value the package gives a func-typed variable, field or parameter
	lost    map[gotypes.Object]bool          // one of them is given a value that cannot be told apart (a call with two results)
	named   []*gotypes.TypeName              // the package's named types, for interface calls
	allowed map[gotypes.Object]bool          // await and has
	memo    map[gotypes.Object]verdict
	busy    map[gotypes.Object]bool
}

// channelWaits type-checks src (file name: Go source, one package; imp
// for its imports) and returns the waits on a channel in the file zone,
// outside its functions await and has.
func channelWaits(t *testing.T, src map[string]string, zone string, imp gotypes.Importer) []chanWait {
	c := &waitChecker{fset: token.NewFileSet(), funcs: map[gotypes.Object]*ast.FuncDecl{}, values: map[gotypes.Object][]ast.Expr{},
		lost: map[gotypes.Object]bool{}, allowed: map[gotypes.Object]bool{}, memo: map[gotypes.Object]verdict{}, busy: map[gotypes.Object]bool{}}
	var files []*ast.File
	for _, name := range slices.Sorted(maps.Keys(src)) {
		f, err := parser.ParseFile(c.fset, name, src[name], 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	c.info = &gotypes.Info{Types: map[ast.Expr]gotypes.TypeAndValue{}, Defs: map[*ast.Ident]gotypes.Object{},
		Uses: map[*ast.Ident]gotypes.Object{}, Selections: map[*ast.SelectorExpr]*gotypes.Selection{}}
	if _, err := (&gotypes.Config{Importer: imp}).Check("p", c.fset, files, c.info); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		inZone := c.fset.File(f.Pos()).Name() == zone
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				obj := c.info.Defs[fd.Name]
				c.funcs[obj] = fd
				if inZone && fd.Recv == nil && (fd.Name.Name == "await" || fd.Name.Name == "has") {
					c.allowed[obj] = true
				}
			}
		}
		c.collectValues(f)
	}
	for _, obj := range c.info.Defs {
		if tn, ok := obj.(*gotypes.TypeName); ok && !tn.IsAlias() {
			c.named = append(c.named, tn)
		}
	}
	var out []chanWait
	for _, f := range files {
		if c.fset.File(f.Pos()).Name() != zone {
			continue
		}
		for _, d := range f.Decls {
			fn := "a declaration"
			if fd, ok := d.(*ast.FuncDecl); ok {
				if c.allowed[c.info.Defs[fd.Name]] {
					continue
				}
				fn = fd.Name.Name
			}
			c.walk(d, func(n ast.Node, what string) {
				out = append(out, chanWait{c.fset.Position(n.Pos()).String(), fn, what})
			}, func(n ast.Node, what string, v verdict, target gotypes.Object) {
				if fd, ok := c.funcs[target]; ok && c.fset.File(fd.Pos()).Name() == zone {
					return // the zone's own functions are reported where they wait
				}
				switch v {
				case waits:
					out = append(out, chanWait{c.fset.Position(n.Pos()).String(), fn, what + ", which waits on a channel"})
				case unknown:
					out = append(out, chanWait{c.fset.Position(n.Pos()).String(), fn, what + ", through a func value this check cannot follow"})
				}
			})
		}
	}
	return out
}

// collectValues records, for each func-typed variable, field and
// parameter, the values f gives it: initializers, assignments, composite
// literal fields, and the arguments of calls to the package's functions.
func (c *waitChecker) collectValues(f *ast.File) {
	give := func(lhs ast.Expr, val ast.Expr) {
		if obj := c.varOf(lhs); obj != nil {
			c.values[obj] = append(c.values[obj], val)
		}
	}
	lose := func(lhs ast.Expr) {
		if obj := c.varOf(lhs); obj != nil {
			c.lost[obj] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for i, name := range n.Names {
				switch {
				case len(n.Values) == len(n.Names):
					give(name, n.Values[i])
				case len(n.Values) > 0:
					lose(name)
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				if len(n.Lhs) == len(n.Rhs) {
					give(lhs, n.Rhs[i])
				} else {
					lose(lhs)
				}
			}
		case *ast.CompositeLit:
			st, ok := c.info.TypeOf(n).Underlying().(*gotypes.Struct)
			if !ok {
				return true
			}
			for i, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					give(kv.Key, kv.Value)
				} else if i < st.NumFields() {
					c.addValue(st.Field(i), e)
				}
			}
		case *ast.CallExpr:
			fn, ok := c.objOf(n.Fun).(*gotypes.Func)
			if !ok {
				return true
			}
			sig := fn.Signature()
			for i, arg := range n.Args {
				pi := min(i, sig.Params().Len()-1)
				if pi >= 0 {
					c.addValue(sig.Params().At(pi).Origin(), arg)
				}
			}
		}
		return true
	})
}

func (c *waitChecker) addValue(v *gotypes.Var, val ast.Expr) {
	if isFunc(v.Type()) {
		c.values[v] = append(c.values[v], val)
	}
}

// varOf: the func-typed variable or field e names, or nil.
func (c *waitChecker) varOf(e ast.Expr) gotypes.Object {
	var obj gotypes.Object
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		obj = c.info.Defs[e]
		if obj == nil {
			obj = c.info.Uses[e]
		}
	case *ast.SelectorExpr:
		obj = c.objOf(e)
	}
	if v, ok := obj.(*gotypes.Var); ok && isFunc(v.Type()) {
		return v.Origin()
	}
	return nil
}

// objOf: what an identifier or a selector names (a field, a method, a
// package's function), or nil.
func (c *waitChecker) objOf(e ast.Expr) gotypes.Object {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return c.info.Uses[e]
	case *ast.SelectorExpr:
		if sel := c.info.Selections[e]; sel != nil {
			return sel.Obj()
		}
		return c.info.Uses[e.Sel]
	case *ast.IndexExpr: // an instance: f[T]
		return c.objOf(e.X)
	case *ast.IndexListExpr:
		return c.objOf(e.X)
	}
	return nil
}

func isFunc(t gotypes.Type) bool {
	_, ok := t.Underlying().(*gotypes.Signature)
	return ok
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

// walk calls found for each wait in n itself, and via for each thing n
// calls or names that may wait elsewhere, with what it is.
func (c *waitChecker) walk(n ast.Node, found func(ast.Node, string), via func(ast.Node, string, verdict, gotypes.Object)) {
	callees := map[ast.Expr]bool{}
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				found(n, "a receive")
			}
		case *ast.SelectStmt:
			found(n, "a select")
		case *ast.RangeStmt:
			switch t := c.info.TypeOf(n.X); {
			case mayBeChan(t):
				found(n, "a range over a channel")
			case isFunc(t): // range over a function calls it
				v, target, name := c.value(n.X)
				via(n, "ranges over "+name, v, target)
			}
		case *ast.CallExpr:
			fun := ast.Unparen(n.Fun)
			if tv := c.info.Types[fun]; tv.IsType() || tv.IsBuiltin() {
				return true
			}
			if _, ok := fun.(*ast.FuncLit); ok {
				return true // walked as part of n
			}
			callees[fun] = true
			if f, ok := c.objOf(fun).(*gotypes.Func); ok && f.Pkg() != nil && f.Pkg().Path() == "reflect" &&
				slices.Contains([]string{"Select", "Recv", "TryRecv"}, f.Name()) {
				found(n, "reflect."+f.Name())
				return true
			}
			v, target, name := c.value(fun)
			via(n, "calls "+name, v, target)
		case *ast.Ident, *ast.SelectorExpr:
			if callees[n.(ast.Expr)] {
				return false // its call is reported
			}
			if _, ok := c.objOf(n.(ast.Expr)).(*gotypes.Func); ok { // a function named as a value
				v, target, name := c.value(n.(ast.Expr))
				via(n, "names "+name, v, target)
				return false
			}
		}
		return true
	})
}

// value: whether calling the func value e may wait, the function it is
// when one, and its name.
func (c *waitChecker) value(e ast.Expr) (verdict, gotypes.Object, string) {
	e = ast.Unparen(e)
	name := "a func value"
	if id, ok := e.(*ast.Ident); ok {
		name = id.Name
	} else if s, ok := e.(*ast.SelectorExpr); ok {
		name = s.Sel.Name
	}
	switch obj := c.objOf(e).(type) {
	case *gotypes.Func:
		return c.funcVerdict(obj), obj.Origin(), name
	case *gotypes.Var:
		return c.varVerdict(obj.Origin()), nil, name
	case *gotypes.Nil:
		return noWait, nil, name
	}
	if lit, ok := e.(*ast.FuncLit); ok {
		return c.bodyVerdict(lit.Body), nil, "a func literal"
	}
	return unknown, nil, name // a call's result, an element, an assertion
}

// funcVerdict: a function or method: its body; an interface's method:
// that of every type of the package that has it; another package's: no.
func (c *waitChecker) funcVerdict(f *gotypes.Func) verdict {
	f = f.Origin()
	if c.allowed[f] {
		return noWait
	}
	if recv := f.Signature().Recv(); recv != nil && gotypes.IsInterface(recv.Type()) {
		iface, _ := recv.Type().Underlying().(*gotypes.Interface)
		v := noWait
		for _, tn := range c.named {
			for _, t := range []gotypes.Type{tn.Type(), gotypes.NewPointer(tn.Type())} {
				if iface == nil || gotypes.IsInterface(t) || !gotypes.Implements(t, iface) {
					continue
				}
				if m, ok := gotypes.NewMethodSet(t).Lookup(f.Pkg(), f.Name()).Obj().(*gotypes.Func); ok {
					v = max(v, c.funcVerdict(m))
				}
			}
		}
		return v
	}
	fd, ok := c.funcs[f]
	if !ok || fd.Body == nil {
		return noWait
	}
	return c.memoized(f, func() verdict { return c.bodyVerdict(fd.Body) })
}

// varVerdict: a func-typed variable, field or parameter: the most any of
// its values may do; unknown when it has none here or one is lost.
func (c *waitChecker) varVerdict(v gotypes.Object) verdict {
	return c.memoized(v, func() verdict {
		vals := c.values[v]
		if len(vals) == 0 || c.lost[v] {
			return unknown
		}
		out := noWait
		for _, val := range vals {
			r, _, _ := c.value(val)
			out = max(out, r)
		}
		return out
	})
}

func (c *waitChecker) bodyVerdict(body *ast.BlockStmt) verdict {
	out := noWait
	c.walk(body, func(ast.Node, string) { out = waits }, func(_ ast.Node, _ string, v verdict, _ gotypes.Object) { out = max(out, v) })
	return out
}

// memoized: f's answer for obj, once; a cycle adds nothing.
func (c *waitChecker) memoized(obj gotypes.Object, f func() verdict) verdict {
	if v, ok := c.memo[obj]; ok {
		return v
	}
	if c.busy[obj] {
		return noWait
	}
	c.busy[obj] = true
	v := f()
	delete(c.busy, obj)
	c.memo[obj] = v
	return v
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

// channelWaits finds each way of waiting, outside await and has, in the
// zone and through the package's functions, func values and interface
// methods below it, by type: a range over a slice, a send, a func value
// whose every value is known and waits on nothing are no waits. The
// package is three files, as the runner's is (review #124 r1).
func TestChannelWaitsAreFound(t *testing.T) {
	src := map[string]string{
		"zone_test.go": `package p

import (
	"reflect"
	"time"
)

func await(ch <-chan struct{}) string { <-ch; return "" }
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
	case v := <-ch:
		_ = v
	}
}
func rng(ch chan int)                    { for range ch {} }
func rngParam[C ~chan struct{}](c C)     { for range c {} }
func rngNamed[C chanLike](c C)          { for range c {} }
func lit(ch chan int)                    { go func() { <-ch }() }
func viaReflect(ch chan int)             { reflect.ValueOf(ch).Recv() }
func viaHelper(ch chan int)              { helper(ch) }
func viaDeeper(ch chan int)              { deeper(ch) }
func viaLib(ch chan int)                 { lib(ch) }
func viaMethod(w waiter, ch chan int)    { w.wait(ch) }
func viaLocal(ch chan int)               { f := helper; f(ch) }
func viaVar(ch chan struct{})            { indirect(ch) }
func viaField(s *server)                 { s.hook(1) }
func viaIface(i waitIface, ch chan int)  { i.wait(ch) }
func viaIter(ch chan int)                { for range seq(ch) {} }
func viaLost()                           { made() }
func viaParam(f func())                  { f() }
func viaPassed(ch chan int)              { run(func() { recv(ch) }) }
func viaNamed(ch chan int)               { run2(helper, ch) }

func rngSlice(s []int)                   { for range s {} }
func rngSliceParam[S ~[]int](s S)        { for range s {} }
func send(ch chan int)                   { ch <- 1 }
func sleeps()                            { time.Sleep(0) }
func viaPure()                           { pure() }
func viaAwait(ch chan struct{})          { await(ch); has(ch) }
func viaQuietField(s *server)            { s.quiet(1) }
func viaQuietVar()                       { quietVar() }
`,
		"other_test.go": `package p

type waiter struct{}

func (waiter) wait(ch chan int)  { <-ch }
func helper(ch chan int)         { <-ch }
func deeper(ch chan int)         { helper(ch) }
func pure()                      {}
func run(f func())               { f() }
func run2(f func(chan int), ch chan int) { f(ch) }

var indirect = func(c <-chan struct{}) { <-c }
var quietVar = func() {}
var made, _ = maker()

func maker() (func(), int) { return func() {}, 0 }

type server struct{ hook, quiet func(int) }

func newServer(ch chan int) *server {
	s := &server{quiet: func(int) {}}
	s.hook = func(int) { <-ch }
	return s
}

type waitIface interface{ wait(chan int) }

type chanLike interface{ ~chan int }

func seq(ch chan int) func(func(int) bool) {
	return func(yield func(int) bool) { for v := range ch { yield(v) } }
}
`,
		"p.go": `package p

func lib(ch chan int) { for range ch {} }
`,
	}
	var got []string
	for _, w := range channelWaits(t, src, "zone_test.go", exportImporter(t)) {
		got = append(got, w.fn+": "+w.what)
	}
	want := []string{
		"recv: a receive", "assign: a receive", "sel: a select", "sel: a receive", "rng: a range over a channel",
		"rngParam: a range over a channel", "rngNamed: a range over a channel", "lit: a receive",
		"viaReflect: reflect.Recv", "viaHelper: calls helper, which waits on a channel",
		"viaDeeper: calls deeper, which waits on a channel", "viaLib: calls lib, which waits on a channel",
		"viaMethod: calls wait, which waits on a channel", "viaLocal: names helper, which waits on a channel",
		"viaLocal: calls f, which waits on a channel", "viaVar: calls indirect, which waits on a channel",
		"viaField: calls hook, which waits on a channel", "viaIface: calls wait, which waits on a channel",
		"viaIter: ranges over a func value, through a func value this check cannot follow",
		"viaIter: calls seq, which waits on a channel", "viaLost: calls made, through a func value this check cannot follow",
		"viaParam: calls f, through a func value this check cannot follow",
		"viaPassed: calls run, which waits on a channel", // recv is reported where it waits
		"viaNamed: calls run2, which waits on a channel", "viaNamed: names helper, which waits on a channel",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}

// The two that review #124 r1 added to the real files, a generic range in
// gate_test.go and a receive behind a func variable in fake_test.go, are
// found in this package as it is.
func TestTheRunnersFilesCatchReview124(t *testing.T) {
	names, _ := filepath.Glob("*.go")
	src := map[string]string{}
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
`
	src["fake_test.go"] += `
var reviewIndirectWait = func(c <-chan struct{}) { <-c }
`
	var got []string
	for _, w := range channelWaits(t, src, "gate_test.go", exportImporter(t)) {
		got = append(got, w.fn+": "+w.what)
	}
	want := []string{"reviewGenericRange: a range over a channel", "reviewCallsIndirect: calls reviewIndirectWait, which waits on a channel"}
	if !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}
