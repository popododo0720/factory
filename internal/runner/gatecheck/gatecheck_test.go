//go:build unix

// The zone's rules (zone.go) on made-up packages and on the real runner's
// files with the waits reviews found added, read as go list reads them
// here. The check as it runs, under go vet in the build of
// scripts/go-test.sh's flags, is scripts/go-test-test.sh's.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/importer"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// runnerDir is internal/runner, from this package's directory.
const runnerDir = ".."

// goBuildSource is the package in dir as go builds its tests by default,
// file name: source: its files and its own test files, as go list picks
// them. For these tests only: the check is handed its files by go vet.
func goBuildSource(dir string) (map[string]string, error) {
	cmd := exec.Command("go", "list", "-f", `{{join .GoFiles " "}} {{join .TestGoFiles " "}}`, ".")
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

// The runner's unit with cgo in it: go vet names the import "C" only in
// ImportMap, with cgo's Go files in GoFiles. Refused (review #144 r1: a
// refusal in the importer never ran).
func TestCheckRefusesCgo(t *testing.T) {
	dir := t.TempDir()
	zone := filepath.Join(dir, "gate_test.go")
	if err := os.WriteFile(zone, []byte("package runner\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	err := check(writeUnit(t, unit{Compiler: "gc", Dir: dir, ImportPath: runner, GoFiles: []string{zone},
		ImportMap: map[string]string{"C": "C"}, VetxOutput: filepath.Join(dir, "vetx")}))
	if err == nil || !strings.Contains(err.Error(), "cgo") {
		t.Errorf("the runner with import \"C\": %v, want a cgo refusal", err)
	}
}

// go vet keeps no result of the runner: whatever its unit, the check
// writes no facts for it, so that go vet asks again each time (a kept
// "nothing to read" was given back for a build that had the zone).
func TestNoFactsForTheRunner(t *testing.T) {
	dir := t.TempDir()
	vetx := filepath.Join(dir, "vetx")
	for _, u := range []unit{
		{Compiler: "gc", Dir: dir, ImportPath: runner, VetxOutput: vetx},                 // the zone not among its files
		{Compiler: "gc", Dir: dir, ImportPath: runner, VetxOnly: true, VetxOutput: vetx}, // asked for facts only
	} {
		if err := check(writeUnit(t, u)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(vetx); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%+v: facts written (%v): go vet would keep the runner's result", u, err)
		}
	}
	// Another package's: its facts are written, so that go vet does not
	// ask again (the contrast).
	if err := check(writeUnit(t, unit{Compiler: "gc", Dir: dir, ImportPath: "example.com/other", VetxOutput: vetx})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(vetx); err != nil {
		t.Errorf("another package's facts: %v", err)
	}
}

// writeUnit writes u as go vet writes a unit's .cfg file; its name.
func writeUnit(t *testing.T, u unit) string {
	t.Helper()
	b, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "vet.cfg")
	if err := os.WriteFile(f, b, 0o666); err != nil {
		t.Fatal(err)
	}
	return f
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
	ws, err := channelWaits(src, zone, build{imp: imp, arch: runtime.GOARCH})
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
