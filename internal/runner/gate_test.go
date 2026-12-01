package runner

// The gate: a test's hold on a "pause" turn's adapter, and its tests. Every
// wait on a channel in this file is await's or has's
// (TestGateTestsWaitThroughAwait).

import (
	"errors"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// gateBreakEnv, set in a test binary's environment, breaks one path of the
// gate test on purpose: TestGateWaitsEndWithTheirDiagnosis runs
// TestGateCleanupWhileAccepting so, once per path.
const gateBreakEnv = "FACTORY_TEST_GATE_BREAK"

// gate lets a "pause" turn's adapter go on: it prints its delta once the
// server has received step_start (seq 2), and its step_end once the server has
// received the delta. A delta that a later record overtakes is dropped
// (TestStaleDeltasAreDropped), so where the delta lands is left to no timing.
// Call before start. Its address is in <command log>.gate (a unix socket's
// path there could pass the length limit).
func (p *pod) gate(srv *fakeServer) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		p.t.Fatal(err)
	}
	p.gateLn = ln
	var (
		mu   sync.Mutex // c and done, between the hook and the cleanup
		c    net.Conn
		done bool
	)
	p.t.Cleanup(func() {
		if os.Getenv(gateBreakEnv) != "cleanup-order" { // the wrong order, on purpose
			ln.Close() // first: a hook in Accept returns, and lets go of mu
		}
		mu.Lock()
		defer mu.Unlock()
		ln.Close()
		done = true
		if c != nil {
			c.Close() // the adapter reads EOF, not a hang
		}
	})
	if os.Getenv(gateBreakEnv) == "setup" { // the address file cannot be written
		os.Mkdir(p.cmdLog+".gate", 0o700)
	}
	if err := os.WriteFile(p.cmdLog+".gate", []byte(ln.Addr().String()), 0o600); err != nil {
		p.t.Fatal(err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.seen = func(seq int64) {
		if seq != 2 && seq != 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		if c == nil {
			if p.accepting != nil && (seq == 0 || os.Getenv(gateBreakEnv) != "accepting-at-0") { // at 0 only: on purpose
				p.accepting <- struct{}{}
			}
			var err error
			if c, err = ln.Accept(); err != nil { // dialed before its first line
				done = true
				return
			}
		}
		c.Write([]byte("\n"))
		if seq == 0 { // the last it waits for
			c.Close()
			done = true
		}
	}
}

// dialGate connects to p's gate as the adapter does and closes that
// connection when owner ends, whatever became of the test that called it:
// the one way a test makes a gate connection (TestGateConnectionsAreMadeByDialGate;
// review #118 r1 and #119 r1 both found one left open). owner may be a test
// above the caller's, which keeps the connection after the caller's subtest
// ended. Errors are returned, not failed on: owner may not be the calling
// goroutine's test.
func dialGate(owner *testing.T, p *pod) (net.Conn, error) {
	addr, err := os.ReadFile(p.cmdLog + ".gate")
	if err != nil {
		return nil, err
	}
	g, err := net.Dial("tcp", string(addr))
	if err != nil {
		return nil, err
	}
	owner.Cleanup(func() { g.Close() })
	return g, nil
}

// A gate whose test ends before the delta (here: right after step_start)
// closes the socket it accepted: the adapter reads EOF, not a wait with no
// end (review #118 r1).
func TestGateLeftEarlyCloses(t *testing.T) {
	srv := newFakeServer(t)
	var g net.Conn
	ok := t.Run("ends before the delta", func(st *testing.T) {
		p := newPod(st, srv.url())
		p.gate(srv)
		var err error
		if g, err = dialGate(t, p); err != nil { // t's: open after this subtest
			st.Fatal(err)
		}
		srv.mu.Lock()
		seen := srv.seen
		srv.mu.Unlock()
		seen(2) // step_start reached the server
		b := make([]byte, 1)
		if _, err := io.ReadFull(g, b); err != nil || b[0] != '\n' {
			st.Fatalf("the gate's first line: %q, %v", b, err)
		}
	}) // its cleanup ran
	if !ok { // its own error says why; g, if made, closes as t ends (dialGate)
		return
	}
	b := make([]byte, 1)
	var err error
	eventually(t, "EOF at the gate", func() bool {
		g.SetReadDeadline(time.Now().Add(time.Millisecond)) // a look, not a wait
		_, err = g.Read(b)
		var ne net.Error
		return !errors.As(err, &ne) || !ne.Timeout()
	})
	if err != io.EOF {
		t.Fatalf("after the cleanup the gate read %q, %v; want EOF", b, err)
	}
}

// A gate's cleanup ends while its hook waits in Accept, holding the gate's
// lock, with no adapter dialed: the cleanup closes the listener first, which
// lets the hook go, and only then takes the lock (review #119 r1). The other
// order waits for the lock forever. Every wait here is await's, with the
// other side's end (gateRun).
func TestGateCleanupWhileAccepting(t *testing.T) {
	srv := newFakeServer(t)
	r := newGateRun()
	accepting := make(chan struct{}, 1)
	go func() {
		defer close(r.ended)
		r.passed = t.Run("ends while the hook waits", func(st *testing.T) {
			defer func() { r.bodyFailed = st.Failed(); close(r.bodyDone) }()
			p := newPod(st, srv.url())
			p.accepting = accepting
			p.gate(srv)
			r.p = p
			close(r.made)
			srv.mu.Lock()
			seen := srv.seen
			srv.mu.Unlock()
			close(r.started)
			go func() { defer close(r.hookDone); seen(2) }() // step_start, and no adapter dials
			if why := await(accepting, end{"the hook returned", r.hookDone}); why != "" {
				st.Fatal("the hook did not say it waits in Accept: " + why)
			}
			if os.Getenv(gateBreakEnv) == "after-start" {
				st.Fatal("failed on purpose, the hook in Accept (under test)")
			}
		}) // its cleanup runs here
	}()
	if why := r.wait(); why != "" {
		t.Fatal(why)
	}
}

// gateRun is what TestGateCleanupWhileAccepting's two sides tell each
// other, each a channel closed once, after the value it guards is set: so
// a wait on one is never a wait on a side that ended without it (review
// #119 r1, #121 r1-r3).
type gateRun struct {
	ended      chan struct{} // t.Run returned; passed is set
	passed     bool
	bodyDone   chan struct{} // the subtest's body returned, before its cleanup; bodyFailed is set
	bodyFailed bool
	made       chan struct{} // the gate is made; p is set
	p          *pod
	started    chan struct{} // the hook's goroutine starts
	hookDone   chan struct{} // the hook returned
}

func newGateRun() *gateRun {
	return &gateRun{ended: make(chan struct{}), bodyDone: make(chan struct{}), made: make(chan struct{}),
		started: make(chan struct{}), hookDone: make(chan struct{})}
}

// wait is the parent's side: the subtest's end first, and the hook's only
// once it started. When the subtest does not end within waitBound, it
// closes the gate's listener, which lets a hook in Accept go and with it a
// cleanup waiting for the hook's lock, then waits for both. It returns
// once nothing the subtest started still runs, with why the run failed, or
// "".
func (r *gateRun) wait() string {
	timedOut := await(r.ended) != ""
	stuck := false // the body passed and returned: its cleanup is what waits
	if timedOut {
		if !has(r.made) {
			return "the subtest did not end and made no gate" // nothing here to let go
		}
		stuck = has(r.bodyDone) && !r.bodyFailed
		r.p.gateLn.Close()
		if why := await(r.ended); why != "" {
			return "the subtest did not end with its gate's listener closed: " + why
		}
	}
	started := has(r.started)
	if started {
		if why := await(r.hookDone); why != "" { // its listener is closed: Accept has returned
			return "the hook did not return with its gate done: " + why
		}
	}
	switch {
	case stuck:
		return "the gate's cleanup did not end while its hook waited in Accept: it must close the listener before it takes the lock"
	case timedOut:
		return "the subtest did not get through its steps: its own error says where"
	case !r.passed && !started:
		return "the subtest failed before its hook started"
	case !r.passed:
		return "the subtest failed"
	}
	return ""
}

// end is another side's end: closed once it has returned, after which it
// never sends what the waiter waits for.
type end struct {
	what string
	ch   <-chan struct{}
}

// await is the one way the gate tests wait on a channel
// (TestGateTestsWaitThroughAwait): for ch, unless one of ends closes first
// (that side ended without sending; why names it) or waitBound passes (why
// says so). A value on ch that came with an end is taken: select would
// pick either.
func await(ch <-chan struct{}, ends ...end) (why string) {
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
}

// await ends as soon as the other side has: with its name when it ended
// without sending, with "" when the value came too, whichever select would
// pick. Without that, a waiter on a side that ended waits out waitBound
// (review #121 r3).
func TestAwait(t *testing.T) {
	gone := make(chan struct{})
	close(gone)
	never := make(chan struct{})
	if why := await(never, end{"the hook returned", never}, end{"the subtest ended", gone}); why != "the subtest ended first" {
		t.Errorf("an ended side: %q, want %q", why, "the subtest ended first")
	}
	for range 100 { // select picks at random between the two
		sent := make(chan struct{}, 1)
		sent <- struct{}{}
		if why := await(sent, end{"the hook returned", gone}); why != "" {
			t.Fatalf("a value that came with the end: %q, want \"\"", why)
		}
	}
	if has(never) || !has(gone) {
		t.Error("has: want false for a channel with nothing, true for a closed one")
	}
}

// has is a look, no wait: whether ch has a value or is closed (taking the
// value).
func has(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Each way TestGateCleanupWhileAccepting can fail ends at once with its own
// diagnosis, not at the package's timeout (review #121 r2): the test binary
// runs it again with one path broken (gateBreakEnv). Its -test.timeout only
// judges a hang.
func TestGateWaitsEndWithTheirDiagnosis(t *testing.T) {
	for _, c := range []struct{ brk, want string }{
		{"setup", "the subtest failed before its hook started"},
		{"accepting-at-0", "the hook did not say it waits in Accept"},
		{"after-start", "the subtest failed\n"},
		{"cleanup-order", "the gate's cleanup did not end while its hook waited in Accept"},
	} {
		t.Run(c.brk, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestGateCleanupWhileAccepting$", "-test.count=1", "-test.timeout=1m")
			cmd.Env = append(os.Environ(), gateBreakEnv+"="+c.brk)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(string(out), c.want) ||
				strings.Contains(string(out), "test timed out") || strings.Contains(string(out), "panic:") {
				t.Errorf("broken at %s: %v, want exit 1 and %q:\n%s", c.brk, err, c.want, out)
			}
		})
	}
}

// dialGate's connection stays open while its owner runs and is closed once
// the owner has ended (its cleanup), passed or failed.
func TestDialGateClosesAtItsOwnersEnd(t *testing.T) {
	srv := newFakeServer(t)
	var g net.Conn
	if !t.Run("owner", func(owner *testing.T) {
		p := newPod(owner, srv.url())
		p.gate(srv)
		var err error
		if g, err = dialGate(owner, p); err != nil {
			owner.Fatal(err)
		}
		if err := g.SetReadDeadline(time.Now()); err != nil {
			owner.Fatalf("closed before its owner ended: %v", err)
		}
	}) {
		return
	}
	if _, err := g.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("after its owner ended the connection read %v; want net.ErrClosed", err)
	}
}

// A test makes a gate connection only through dialGate, which closes it as
// its owner ends: a test that dialed the gate itself left the connection
// open when it failed (review #118 r1, #119 r1). The gate's address is
// read in three places only: gate writes it, dialGate dials it, and
// testAdapter, the adapter process, whose connection ends with it.
func TestGateConnectionsAreMadeByDialGate(t *testing.T) {
	files, _ := filepath.Glob("*_test.go")
	src := map[string]string{}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src[name] = string(b)
	}
	for _, at := range gateAddressReads(t, src) {
		t.Errorf("%s: a gate's address is read here: connect with dialGate(owner, p), which closes the connection as owner ends", at)
	}
}

// gateAddressReads is where src (file name: Go source) has a string whose
// value, as the compiler reads it (strconv.Unquote: escapes and raw strings
// too), names the gate's address file, outside the functions that may.
// The value, not the spelling: "\x2egate" is ".gate" (review #121 r2).
func gateAddressReads(t *testing.T, src map[string]string) []string {
	allowed := map[string]bool{"gate": true, "dialGate": true, "testAdapter": true,
		"gateAddressReads": true, "TestGateAddressReadsAreFoundByValue": true} // they name it to find it
	fset := token.NewFileSet()
	var at []string
	for _, name := range slices.Sorted(maps.Keys(src)) {
		f, err := parser.ParseFile(fset, name, src[name], 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, _ := d.(*ast.FuncDecl)
			ast.Inspect(d, func(n ast.Node) bool {
				l, ok := n.(*ast.BasicLit)
				if !ok || l.Kind != token.STRING {
					return true
				}
				v, err := strconv.Unquote(l.Value)
				if err != nil {
					t.Fatalf("%s: %v", fset.Position(l.Pos()), err)
				}
				if strings.Contains(v, ".gate") && (fn == nil || !allowed[fn.Name.Name]) {
					at = append(at, fset.Position(l.Pos()).String())
				}
				return true
			})
		}
	}
	return at
}

// gateAddressReads sees a string's value however it is spelled, and lets
// the functions that may read the address.
func TestGateAddressReadsAreFoundByValue(t *testing.T) {
	src := map[string]string{"x_test.go": "package x\n" +
		"func a(p *pod) { os.ReadFile(p.cmdLog + \".gate\") }\n" +
		"func b(p *pod) { os.ReadFile(p.cmdLog + \"\\x2egate\") }\n" +
		"func c(p *pod) { os.ReadFile(p.cmdLog + `.gate`) }\n" +
		"func d(p *pod) { os.ReadFile(p.cmdLog + \"\\u002egate\") }\n" +
		"var e = \".gate\"\n" +
		"func dialGate(p *pod) { os.ReadFile(p.cmdLog + \".gate\") }\n" +
		"func f(p *pod) { os.ReadFile(p.cmdLog + \".log\") }\n"}
	got := gateAddressReads(t, src)
	want := []string{"x_test.go:2:41", "x_test.go:3:41", "x_test.go:4:41", "x_test.go:5:41", "x_test.go:6:9"}
	if !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}

// The gate tests wait on a channel only through await and has, which also
// watch the other side's end: four times a failure path waited for a side
// that had ended without sending, until the package's timeout (review
// #118 r1, #121 r1-r3). Read by the type checker, not by spelling: a
// receive, a select, a range over a channel, reflect's receive or select,
// and a call to a function of this package that does any of these, at any
// depth.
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
		t.Errorf("%s: %s, in %s: wait with await(ch, end{what, theOtherSidesEnd}), which stops when that side ends, or look with has(ch)", w.at, w.what, w.fn)
	}
}

// A chanWait is one wait on a channel outside await and has: where, in
// which function, and what (a receive, a select, a range over a channel,
// reflect's Select·Recv·TryRecv, or "calls F" for a function of the
// package that waits, at any depth).
type chanWait struct{ at, fn, what string }

// channelWaits type-checks src (file name: Go source, one package; imp
// for its imports) and returns the waits on a channel in the file zone,
// outside its functions await and has. A select's own receives are
// reported with it.
func channelWaits(t *testing.T, src map[string]string, zone string, imp gotypes.Importer) []chanWait {
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range slices.Sorted(maps.Keys(src)) {
		f, err := parser.ParseFile(fset, name, src[name], 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &gotypes.Info{Types: map[ast.Expr]gotypes.TypeAndValue{}, Defs: map[*ast.Ident]gotypes.Object{}, Uses: map[*ast.Ident]gotypes.Object{}}
	if _, err := (&gotypes.Config{Importer: imp}).Check("p", fset, files, info); err != nil {
		t.Fatal(err)
	}
	decls := map[gotypes.Object]*ast.FuncDecl{} // every function and method of the package
	allowed := map[gotypes.Object]bool{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				obj := info.Defs[fd.Name]
				decls[obj] = fd
				if fset.File(f.Pos()).Name() == zone && fd.Recv == nil && (fd.Name.Name == "await" || fd.Name.Name == "has") {
					allowed[obj] = true
				}
			}
		}
	}
	// direct calls found for each wait in n itself and each function of
	// the package that n names (a call, a method value, a func value).
	direct := func(n ast.Node, found func(ast.Node, string), named func(*ast.Ident, gotypes.Object)) {
		ast.Inspect(n, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.UnaryExpr:
				if n.Op == token.ARROW {
					found(n, "a receive")
				}
			case *ast.SelectStmt:
				found(n, "a select")
			case *ast.RangeStmt:
				if _, ok := info.TypeOf(n.X).Underlying().(*gotypes.Chan); ok {
					found(n, "a range over a channel")
				}
			case *ast.Ident:
				obj := info.Uses[n]
				if f, ok := obj.(*gotypes.Func); ok && f.Pkg() != nil && f.Pkg().Path() == "reflect" &&
					slices.Contains([]string{"Select", "Recv", "TryRecv"}, f.Name()) {
					found(n, "reflect."+f.Name())
				}
				if f, ok := obj.(*gotypes.Func); ok && decls[f.Origin()] != nil {
					named(n, f.Origin())
				}
			}
			return true
		})
	}
	waits := map[gotypes.Object]bool{}
	seen := map[gotypes.Object]bool{}
	var waiting func(obj gotypes.Object) bool // obj waits, itself or below
	waiting = func(obj gotypes.Object) bool {
		if allowed[obj] || seen[obj] {
			return waits[obj] // a cycle adds nothing
		}
		seen[obj] = true
		if fd := decls[obj]; fd.Body != nil {
			direct(fd.Body, func(ast.Node, string) { waits[obj] = true }, func(_ *ast.Ident, g gotypes.Object) {
				if waiting(g) {
					waits[obj] = true
				}
			})
		}
		return waits[obj]
	}
	var out []chanWait
	for _, f := range files {
		if fset.File(f.Pos()).Name() != zone {
			continue
		}
		for _, d := range f.Decls {
			fn := "a declaration"
			if fd, ok := d.(*ast.FuncDecl); ok {
				if allowed[info.Defs[fd.Name]] {
					continue
				}
				fn = fd.Name.Name
			}
			direct(d, func(n ast.Node, what string) {
				out = append(out, chanWait{fset.Position(n.Pos()).String(), fn, what})
			}, func(id *ast.Ident, g gotypes.Object) {
				if fset.File(decls[g].Pos()).Name() != zone && waiting(g) { // the zone's own are reported where they are
					out = append(out, chanWait{fset.Position(id.Pos()).String(), fn, "calls " + g.Name()})
				}
			})
		}
	}
	return out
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
// zone and through the package's functions below it, by type: a range over
// a slice and a send are no waits.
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
func recv(ch chan int)                  { <-ch }
func assign(ch chan int) (v int, ok bool) { v, ok = <-ch; return }
func sel(ch chan int) {
	select {
	case v := <-ch:
		_ = v
	}
}
func rng(ch chan int)                   { for range ch {} }
func lit(ch chan int)                   { go func() { <-ch }() }
func viaReflect(ch chan int)            { reflect.ValueOf(ch).Recv() }
func viaHelper(ch chan int)             { helper(ch) }
func viaDeeper(ch chan int)             { deeper(ch) }
func viaLib(ch chan int)                { lib(ch) }
func viaMethod(w waiter, ch chan int)   { w.wait(ch) }
func viaValue(ch chan int)              { f := helper; f(ch) }

func rngSlice(s []int)                  { for range s {} }
func send(ch chan int)                  { ch <- 1 }
func sleeps()                           { time.Sleep(0) }
func viaPure()                          { pure() }
func viaAwait(ch chan struct{})         { await(ch); has(ch) }
type gen[T any] struct{}
func (gen[T]) wait(ch chan T)           { <-ch }
func viaGeneric(ch chan int)            { gen[int]{}.wait(ch) }
`,
		"other_test.go": `package p

type waiter struct{}

func (waiter) wait(ch chan int) { <-ch }
func helper(ch chan int)        { <-ch }
func deeper(ch chan int)        { helper(ch) }
func pure()                     {}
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
		"lit: a receive", "viaReflect: reflect.Recv", "viaHelper: calls helper", "viaDeeper: calls deeper",
		"viaLib: calls lib", "viaMethod: calls wait", "viaValue: calls helper", "wait: a receive",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found\n%q\nwant\n%q", got, want)
	}
}
