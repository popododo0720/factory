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

	// method: the method a selector names (a call, a method value or a
	// method expression), with its receiver's named type.
	method := func(e ast.Expr) (*types.Func, *types.TypeName) {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		if !ok {
			return nil, nil
		}
		s := info.Selections[sel]
		if s == nil || (s.Kind() != types.MethodVal && s.Kind() != types.MethodExpr) {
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
	// work: what calling the method a selector names does, "" for nothing
	// guarded.
	work := func(e ast.Expr) string {
		fn, recv := method(e)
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

	// Where a point runs, as far as the connection's turn goes:
	//   - plain: as the enclosing function runs (guarded if that is);
	//   - inDo: in a function literal passed inline to (*conn).do, which
	//     calls it while it holds the turn, or a defer or an immediate call
	//     of a literal there;
	//   - escaped: in a go statement or in a function literal that is not
	//     called right there, so it may run before or after the turn.
	type where int
	const (
		plain where = iota
		inDo
		escaped
	)
	type use struct {
		from  *types.Func // enclosing function
		where where
		call  bool // the use is the callee of a call
		pos   token.Pos
		work  string // for work: what it does
	}
	funcs := map[*types.Func]bool{}
	uses := map[*types.Func][]use{} // a package function: where it is named
	var works []use
	var out []string
	rel := strings.TrimPrefix(strings.TrimPrefix(p.ImportPath, module), "/")
	report := func(pos token.Pos, what string) {
		ps := fset.Position(pos)
		out = append(out, fmt.Sprintf("%s/%s:%d: %s: %s", rel, filepath.Base(ps.Filename), ps.Line, what, fix))
	}
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			self, _ := info.Defs[fd.Name].(*types.Func)
			funcs[self] = true
			var walk func(n ast.Node, w where)
			// callee walks what a call calls, without counting it as a value.
			callee := func(fun ast.Expr, w where) {
				switch f := ast.Unparen(fun).(type) {
				case *ast.SelectorExpr:
					walk(f.X, w)
				case *ast.Ident:
				case *ast.FuncLit:
					walk(f.Body, w) // called right here
				default:
					walk(f, w)
				}
			}
			walk = func(n ast.Node, w where) {
				if n == nil {
					return
				}
				ast.Inspect(n, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.GoStmt:
						walk(n.Call, escaped)
						return false
					case *ast.FuncLit: // not called here: it may run anywhere
						walk(n.Body, escaped)
						return false
					case *ast.SelectorExpr:
						if wk := work(n); wk != "" {
							report(n.Pos(), "takes the method that "+wk+" as a value, so where it runs is not known; call it directly")
						}
					case *ast.CallExpr:
						if isDo(n) {
							callee(n.Fun, w)
							for _, a := range n.Args {
								if lit, ok := ast.Unparen(a).(*ast.FuncLit); ok {
									walk(lit.Body, inDo) // do calls it while it holds the turn
								} else {
									walk(a, w) // evaluated before the turn
								}
							}
							return false
						}
						if wk := work(n.Fun); wk != "" {
							works = append(works, use{from: self, where: w, pos: n.Pos(), work: wk})
						}
						if fn := calleeFunc(info, n.Fun); fn != nil && fn.Pkg() == pkg {
							uses[fn] = append(uses[fn], use{from: self, where: w, call: true})
						}
						callee(n.Fun, w)
						for _, a := range n.Args {
							walk(a, w)
						}
						return false
					case *ast.Ident:
						if fn, ok := info.Uses[n].(*types.Func); ok && fn.Pkg() == pkg {
							uses[fn] = append(uses[fn], use{from: self, where: w}) // a function value: called from anywhere
						}
					}
					return true
				})
			}
			walk(fd.Body, plain)
		}
	}

	// guarded: every use of the function is a call under a connection's
	// turn, directly or from a guarded function. Start from all functions
	// that have uses and drop the ones with an unguarded use, to a fixed point.
	guarded := map[*types.Func]bool{}
	for fn := range funcs {
		guarded[fn] = len(uses[fn]) > 0
	}
	under := func(u use) bool { return u.where == inDo || u.where == plain && guarded[u.from] }
	for changed := true; changed; {
		changed = false
		for fn := range funcs {
			if !guarded[fn] {
				continue
			}
			for _, u := range uses[fn] {
				if !u.call || !under(u) {
					guarded[fn], changed = false, true
					break
				}
			}
		}
	}

	for _, w := range works {
		if !under(w) {
			report(w.pos, fmt.Sprintf("%s outside conn.do, in %s", w.work, w.from.Name()))
		}
	}
	out = append(out, listedOnly(fset, files, info, pkg, rel)...)
	return out, nil
}

// connsOwners are the functions of internal/gateway that may read or write
// Gateway.conns. Everything else (Connected, Tell, ...) goes through
// listedConn or eachListed, which give only a run's newest connection once
// its hello is written (review 35-r3, 38-r1: a connection used before it).
var connsOwners = map[string]bool{"add": true, "remove": true, "listed": true, "listedConn": true, "eachListed": true}

// listedOnly reports each use of Gateway.conns outside connsOwners.
func listedOnly(fset *token.FileSet, files []*ast.File, info *types.Info, pkg *types.Package, rel string) []string {
	const fix = "read a runner connection through g.listedConn(run) or g.eachListed (internal/gateway/gateway.go): only a run's newest connection, once its hello is written, may be listed or told; add, remove and listed own the map."
	var out []string
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || connsOwners[fd.Name.Name] {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				s := info.Selections[sel]
				if s == nil || s.Kind() != types.FieldVal || s.Obj().Name() != "conns" || s.Obj().Pkg() != pkg {
					return true
				}
				ps := fset.Position(sel.Pos())
				out = append(out, fmt.Sprintf("%s/%s:%d: %s reads Gateway.conns: %s", rel, filepath.Base(ps.Filename), ps.Line, fd.Name.Name, fix))
				return true
			})
		}
	}
	return out
}

// calleeFunc: the package-level function or method a call names, if any.
func calleeFunc(info *types.Info, fun ast.Expr) *types.Func {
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
