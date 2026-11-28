package archtest

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
)

// connWorkIn is the package whose runner connections must take turns.
const connWorkIn = module + "/internal/gateway"

// websocketPkg is the library whose Conn writes go to a runner.
const websocketPkg = "github.com/coder/websocket"

// connWork checks the rule of review 35-r1 and 35-r2 (repeat: encode, the
// same class as 30-r3 and 31-r1 in the runner): a replaced connection's
// work must end before its successor's starts. In internal/gateway, work
// for a runner connection is a call of a Records method (a store) or of
// Write or Writer on a websocket.Conn (an ack, the hello, a Tell). It must
// run inside a function literal passed to (*conn).do, or in a function that
// is only ever called from there. The two past mistakes it would have
// caught: the read loop storing without do (35-r1), and the hello read and
// written before the connection was active (35-r2).
func connWork(p listedPackage, lookup importer.Lookup, sizes types.Sizes) ([]string, error) {
	const fix = "a runner connection's work (store, ack, hello, Tell write) runs inside c.do(func() { ... }) on the connection it belongs to, or in a function only called from there (internal/gateway/gateway.go, conn.do): a replaced connection's work must end before its successor's starts."
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range append(append([]string(nil), p.GoFiles...), p.CgoFiles...) {
		f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "gc", lookup), Sizes: sizes}
	pkg, err := conf.Check(p.ImportPath, fset, files, info)
	if err != nil {
		return nil, fmt.Errorf("type-check %s: %w", p.ImportPath, err)
	}

	// method: the method a selector calls, with its receiver's named type.
	method := func(e ast.Expr) (*types.Func, *types.TypeName) {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		if !ok {
			return nil, nil
		}
		s := info.Selections[sel]
		if s == nil || s.Kind() != types.MethodVal {
			return nil, nil
		}
		recv := s.Recv()
		if ptr, ok := recv.(*types.Pointer); ok {
			recv = ptr.Elem()
		}
		named, ok := types.Unalias(recv).(*types.Named)
		if !ok {
			return nil, nil
		}
		return s.Obj().(*types.Func), named.Obj()
	}
	isDo := func(call *ast.CallExpr) bool {
		fn, recv := method(call.Fun)
		return fn != nil && fn.Name() == "do" && recv.Pkg() == pkg && recv.Name() == "conn"
	}
	isWork := func(call *ast.CallExpr) string {
		fn, recv := method(call.Fun)
		switch {
		case fn == nil || recv.Pkg() == nil:
			return ""
		case recv.Pkg() == pkg && recv.Name() == "Records":
			return "stores (Records." + fn.Name() + ")"
		case recv.Pkg().Path() == websocketPkg && recv.Name() == "Conn" && (fn.Name() == "Write" || fn.Name() == "Writer"):
			return "writes to a runner (websocket.Conn." + fn.Name() + ")"
		}
		return ""
	}

	// Walk every function of the package, knowing whether each point is
	// inside a do literal, and which top-level function encloses it.
	type use struct {
		from *types.Func // enclosing function
		inDo bool
		call bool // the use is the callee of a call
		pos  token.Pos
		work string // for work: what it does
	}
	funcs := map[*types.Func]bool{}
	uses := map[*types.Func][]use{} // a package function: where it is named
	var works []use
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			self, _ := info.Defs[fd.Name].(*types.Func)
			funcs[self] = true
			var walk func(n ast.Node, inDo bool)
			walk = func(n ast.Node, inDo bool) {
				ast.Inspect(n, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						if isDo(n) {
							walk(n.Fun, inDo)
							for _, a := range n.Args {
								walk(a, true) // the literal runs under the connection's turn
							}
							return false
						}
						if w := isWork(n); w != "" {
							works = append(works, use{from: self, inDo: inDo, pos: n.Pos(), work: w})
						}
						if fn := callee(info, n.Fun); fn != nil && fn.Pkg() == pkg {
							uses[fn] = append(uses[fn], use{from: self, inDo: inDo, call: true})
							for _, a := range n.Args {
								walk(a, inDo)
							}
							if sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok {
								walk(sel.X, inDo)
							}
							return false
						}
					case *ast.Ident:
						if fn, ok := info.Uses[n].(*types.Func); ok && fn.Pkg() == pkg {
							uses[fn] = append(uses[fn], use{from: self, inDo: inDo}) // a function value: called from anywhere
						}
					}
					return true
				})
			}
			walk(fd.Body, false)
		}
	}

	// guarded: every use of the function is a call under a connection's
	// turn, directly or from a guarded function. Start from all functions
	// that have uses and drop the ones with an unguarded use, to a fixed point.
	guarded := map[*types.Func]bool{}
	for fn := range funcs {
		guarded[fn] = len(uses[fn]) > 0
	}
	for changed := true; changed; {
		changed = false
		for fn := range funcs {
			if !guarded[fn] {
				continue
			}
			for _, u := range uses[fn] {
				if !u.call || (!u.inDo && !guarded[u.from]) {
					guarded[fn], changed = false, true
					break
				}
			}
		}
	}

	var out []string
	rel := strings.TrimPrefix(strings.TrimPrefix(p.ImportPath, module), "/")
	for _, w := range works {
		if w.inDo || guarded[w.from] {
			continue
		}
		pos := fset.Position(w.pos)
		out = append(out, fmt.Sprintf("%s/%s:%d: %s outside conn.do, in %s: %s", rel, filepath.Base(pos.Filename), pos.Line, w.work, w.from.Name(), fix))
	}
	return out, nil
}

// callee: the package-level function or method a call names, if any.
func callee(info *types.Info, fun ast.Expr) *types.Func {
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		fn, _ := info.Uses[f].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		fn, _ := info.Uses[f.Sel].(*types.Func)
		return fn
	}
	return nil
}
