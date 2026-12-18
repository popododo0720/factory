// Package archtest checks the dependency rules of module-map.md ("의존 방향")
// on the code the go tool actually builds, so a reviewer never has to:
//
//   - internal/domain, proto/adapter, proto/api, internal/runnerwire and internal/jsonin import
//     only the standard library (and their own subtree);
//   - internal/towire imports only the standard library, internal/domain and
//     proto/api: a pure leaf the store can import;
//   - only internal/compute imports a Kubernetes client;
//   - only internal/gateway and internal/runner import the WebSocket library;
//   - internal/runner and cmd/factory-runner import none of the server's
//     packages (runnerNot), so the runner binary links no store or SQLite;
//   - cmd/factory (the CLI) imports, of this module, proto/api,
//     proto/adapter and internal/jsonin (a stdlib-only leaf) only: it goes
//     into every agent's pod, and a server package would bring the store
//     and SQLite with it;
//   - internal/control imports none of internal/gateway, internal/api and
//     internal/compute: it reaches them through the interfaces cmd/factoryd
//     hands it;
//   - harness/ holds no Go at all, not even as a module of its own: a harness
//     plugin is built from proto/adapter/SPEC.md and the JSON Schema alone;
//   - no code branches on a harness name (`if harness == "pi"`);
//   - only internal/store itself imports database/sql (or below it), tests too,
//     but for the tests of sqlTestsIn: the store's tests check who writes
//     the start history, and a connection opened elsewhere has no such
//     check (stage 3 module-map rule 11);
//   - a pod run is minted only by the control loop and `factoryd pod-run`,
//     through internal/api, and recorded as connected only by the gateway
//     (onlyBy; stage 3 module-map rules 5 and 12).
//
// What is checked: every package of this module that `go list -deps ./...`
// reaches, with the files the go tool compiles for it (so "_x.go" files are
// out, and an "_dir" package is in as soon as something imports it). Then
// what go test builds, from `go list -test -deps ./...`: the tests get the
// rules of everyBuildRule (Kubernetes, compute, control, fvrun, database/sql), and a
// package of this module only a test imports (testdata, "_dir") gets every
// rule. The go tool reads the constraints and import paths, never this code.
// This runs once under the caller's build settings and once per platform and
// set of custom build tags, test files' tags too (configs), so a file behind
// a GOOS, a tag, or several of them is checked too, and a file that none of
// these builds is reported. harness/ is checked on disk.
//
// The test walks the whole module itself, so a new file anywhere changes its
// cache key and `go test` never reports a stale pass.
package archtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

const module = "github.com/popododo0720/factory"

// stdlibOnly: packages under these directories import only the standard
// library and their own subtree.
var stdlibOnly = []string{"internal/domain", "proto/adapter", "proto/api", "internal/runnerwire", "internal/jsonin", "internal/blobfile"}

// leaves: packages under these directories import only the standard
// library, their own subtree and the listed directories of this module.
var leaves = map[string][]string{
	"internal/towire": {"internal/domain", "proto/api"},
}

// kubernetesOnlyIn is the one directory that may import a Kubernetes client.
// It imports the standard library, kubernetesClients and, of this module,
// computeMay only (stage 3 rationale 6; review #97 r1: another module's
// package passed), and no file in it names the
// runtime the cluster happens to use (noRuntimeWord): the RuntimeClass is a
// value of the config (stage 3 module-map rules 2 and 6).
const kubernetesOnlyIn = "internal/compute"

var computeMay = []string{"internal/domain"}

const noRuntimeWord = "kata"

// claimCreate is the one request kubernetesOnlyIn's code may make on claims:
// a create, written as one expression from the verb to the answer, with the
// resource named in it. The chart's Role gives the server no other verb on
// claims, and a claim (an agent's folder) is deleted only for an agent the
// database knows is deleted, a later stage's work: never because a listing
// lacks it (stage 3 module-map rule 4).
var claimCreate = map[string]bool{"Post": true, "Namespace": true, "Resource": true, "Body": true, "Do": true, "Error": true}

// kubernetesClients are the import paths (and everything below them) that
// only kubernetesOnlyIn may import: all of k8s.io/ (stage 3 module-map rule
// 1; review #94 r1: k8s.io/klog and k8s.io/utils passed a list of four), and
// controller-runtime. Helpers such as sigs.k8s.io/yaml are not.
var kubernetesClients = []string{
	"k8s.io",
	"sigs.k8s.io/controller-runtime",
}

// websocketOnlyIn are the directories that may import websocketLib: the
// server's end of the runner port and the runner's.
var websocketOnlyIn = []string{"internal/gateway", "internal/runner"}

const websocketLib = "github.com/coder/websocket"

// sqlOnlyIn is the one package that may import sqlLib (or a package below
// sqlLib): that package itself, not one below it, which is another test
// binary with no such check (review #123 r1, as #106 r1). The store's tests ask SQLite and the Go stack who writes the
// start history and the schema (writers_test.go, stage 3 module-map rule 11,
// rationale 12-14); a package that opened the database itself would write
// past that check (rationale 12-15, limit 4). Tests too: everyBuildRule.
const (
	sqlOnlyIn = "internal/store"
	sqlLib    = "database/sql"
)

// sqlTestsIn: the tests of these packages (exactly these, not those below
// them) open the server's database file to look at or change what the API
// does not show. They did when the rule came in (S3b2), and moving them is
// not its work; their other files follow sqlOnlyIn. Do not add to it: go
// through the store, or a server the test runs.
var sqlTestsIn = []string{"cmd/factory", "internal/api", "internal/gateway"}

// yamlOnlyIn is the one directory that may import yamlLib, and that no
// package imports: tests read openapi.yaml through it (Shared
// agent-update-cli rationale 4-9), and neither goes into a binary. Tests
// may import it: these rules are the build's, not everyBuildRule.
const (
	yamlOnlyIn = "internal/openapidoc"
	yamlLib    = "go.yaml.in/yaml/v3"
)

// runnerIn holds the runner; runnerNot are the server's packages it must not
// import (module-map.md).
var (
	runnerIn  = []string{"internal/runner", "cmd/factory-runner"}
	runnerNot = []string{"internal/store", "internal/gateway", "internal/api", "internal/control"}
)

// cliIn is the CLI; of this module it imports cliMay only (module-map.md):
// the public packages, and internal/jsonin, a standard-library-only leaf it
// reads the server's answers with (Shared agent-update-cli rationale 4-7).
var (
	cliIn  = "cmd/factory"
	cliMay = []string{"proto/api", "proto/adapter", "internal/jsonin"}
)

// controlIn decides when turns start and runs end; controlNot are the
// packages it reaches only through its own interfaces (module-map.md).
var (
	controlIn  = "internal/control"
	controlNot = []string{"internal/gateway", "internal/api", "internal/compute"}
)

// fvrunIn is fv's foreground helper (Shared factory-arch fv-foreground,
// PR #95): a command that imports the standard library only, not even a
// package below it, and that nothing imports. The rule is here before the
// code so it holds from the code's first commit, tests too.
const fvrunIn = "internal/fvrun"

// onlyBy: methods of the store's pod runs, the packages (each a directory
// itself, not the packages below it) whose non-test code may use them, and
// why.
//
// A run is minted by the control loop (Pods.NewPodRun) and by `factoryd
// pod-run` (ReplacePodRun), both through internal/api, which alone writes it
// to the store. Anything else that mints one makes a second writer of pod
// runs, and the order between it and the loop is everything (Shared
// 2026-12-01-stage3-pods rationale 3 C, module-map rule 5).
//
// A run is recorded as connected by the gateway alone, before it lists the
// connection: the record clears the agent's failed starts, and anything
// else that writes it would clear them on what it saw, a list of
// connections that may be old (rationale 12-4, module-map rule 12; review
// #102 r1-r3).
var onlyBy = map[string]struct {
	may []string
	why string
}{
	"NewPodRun":     {[]string{"internal/control", "internal/api"}, mintWhy},
	"ReplacePodRun": {[]string{"cmd/factoryd", "internal/api"}, mintWhy},
	"StartPodRun":   {[]string{"internal/api"}, mintWhy},
	"RunConnected":  {[]string{"internal/gateway"}, "stage 3 module-map rule 12: the gateway records a run as connected, before it lists the connection. Leave it to the gateway"},
}

const mintWhy = "stage 3 module-map rule 5: the control loop mints the agents' pod runs. Leave it to the loop, or to `factoryd pod-run` by hand"

// noGoIn holds plugins written against the spec, not against Go packages.
const noGoIn = "harness"

// harnessType is the domain's name for a harness, as package path + "." + name.
const harnessType = module + "/internal/domain.HarnessName"

func TestDependencyRules(t *testing.T) {
	msgs, err := check(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		t.Error(m)
	}
}

type listedPackage struct {
	ImportPath                string
	Name                      string
	Dir                       string
	Standard                  bool
	ForTest                   string // set on a package built for a test: "p [p.test]", "p_test [p.test]"
	GoFiles                   []string
	CgoFiles                  []string
	TestGoFiles, XTestGoFiles []string
	Imports                   []string
	Deps                      []string          // every package it needs, indirect ones too
	ImportMap                 map[string]string // an import path in the source -> the listed package, when they differ ("q" -> "q [p.test]")
	Export                    string
	Module                    *struct{ Path string }
	Error                     *struct{ Err string }
}

// check returns one message per broken rule in the module at root. Each
// message says how to fix it.
func check(root string) ([]string, error) {
	var out []string

	// harness/: no Go file and no Go module anywhere below it.
	hdir := filepath.Join(root, noGoIn)
	if _, err := os.Stat(hdir); err == nil {
		err := filepath.WalkDir(hdir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && (strings.HasSuffix(path, ".go") || d.Name() == "go.mod") {
				rel, _ := filepath.Rel(root, path)
				out = append(out, fmt.Sprintf("%s: Go under %s/. A harness plugin is built from proto/adapter/SPEC.md and schema/ only (module-map.md); write it in the harness's own language, or move shared Go code to proto/adapter.", filepath.ToSlash(rel), noGoIn))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	// Every Go file under it, tests too: a test that names the runtime makes
	// the code it checks look right only on that runtime.
	cdir := filepath.Join(root, filepath.FromSlash(kubernetesOnlyIn))
	if _, err := os.Stat(cdir); err == nil {
		pkgs := map[string]map[string][]byte{} // directory: its non-test files
		err := filepath.WalkDir(cdir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
				return err
			}
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if strings.Contains(strings.ToLower(string(src)), noRuntimeWord) {
				out = append(out, fmt.Sprintf("%s: names %q. The server makes every pod with the RuntimeClass of its config and knows no runtime by name (stage 3 module-map rule 6); read it from compute.Config.", filepath.ToSlash(rel), noRuntimeWord))
			}
			if !strings.HasSuffix(p, "_test.go") {
				dir := filepath.ToSlash(filepath.Dir(rel))
				if pkgs[dir] == nil {
					pkgs[dir] = map[string][]byte{}
				}
				pkgs[dir][filepath.ToSlash(rel)] = src
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		for _, dir := range slices.Sorted(maps.Keys(pkgs)) {
			out = append(out, claimUses(pkgs[dir])...)
		}
	}

	files, err := walkModule(root)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	built := map[string]bool{} // files checked, and the directories of packages listed
	ran := map[string]bool{}
	// The tags of a hidden package count only once some config lists it, and
	// they may make more configs list more: run until the tags settle.
	tags := tagsOf(files, built)
	for {
		cfgs, err := configs(root, tags)
		if err != nil {
			return nil, err
		}
		for _, cfg := range cfgs {
			key := fmt.Sprint(cfg.set, cfg)
			if ran[key] {
				continue
			}
			ran[key] = true
			msgs, err := checkBuild(root, cfg, built)
			if err != nil {
				return nil, err
			}
			for _, m := range msgs {
				if !seen[m] {
					seen[m] = true
					if l := cfg.String(); l != "" {
						m += " [" + l + "]"
					}
					out = append(out, m)
				}
			}
		}
		next := tagsOf(files, built)
		if strings.Join(next, ",") == strings.Join(tags, ",") {
			break
		}
		tags = next
	}
	// Every file the go tool could build must have been checked in some
	// config; one that never was is reported, not passed.
	for _, f := range files {
		if !built[f.path] && f.inBuild(built) {
			out = append(out, fmt.Sprintf("%s: built under none of the settings archtest checks (the caller's, and %s with every set of the tags %v), so its rules were not checked. Add the GOOS/GOARCH it needs to platforms in internal/archtest/deps_test.go, or change its build constraint.", f.path, platformList(), tags))
		}
	}
	sort.Strings(out)
	return out, nil
}

func platformList() string {
	var l []string
	for _, pl := range platforms {
		l = append(l, pl[0]+"/"+pl[1])
	}
	return strings.Join(l, ", ")
}

// buildConfig is one way the go tool may build the module. The zero value is
// the caller's own settings (GOOS, GOARCH, GOFLAGS from the environment).
type buildConfig struct {
	set          bool // false: the caller's settings
	GOOS, GOARCH string
	Tags         []string
}

func (c buildConfig) String() string {
	if !c.set {
		return ""
	}
	l := "GOOS=" + c.GOOS + " GOARCH=" + c.GOARCH
	if len(c.Tags) > 0 {
		l += " -tags " + strings.Join(c.Tags, ",")
	}
	return l
}

// platforms are checked besides the caller's settings. 386 is there for its sizes.
var platforms = [][2]string{
	{"linux", "amd64"}, {"linux", "386"}, {"windows", "amd64"}, {"darwin", "arm64"},
}

// maxTags bounds the tag sets: every subset of the custom tags is checked on
// every platform, 2^n runs each.
const maxTags = 4

// configs: the caller's settings, then every platform with every subset of
// the custom tags, so a file that needs a GOOS and a tag, or two tags, is
// checked too.
func configs(root string, tags []string) ([]buildConfig, error) {
	if len(tags) > maxTags {
		return nil, fmt.Errorf("the module uses %d custom build tags (%s); archtest checks every combination and allows at most %d. Merge tags, or change maxTags and accept the longer run", len(tags), strings.Join(tags, ", "), maxTags)
	}
	cfgs := []buildConfig{{}}
	for _, pl := range platforms {
		for mask := 0; mask < 1<<len(tags); mask++ {
			var set []string
			for i, t := range tags {
				if mask&(1<<i) != 0 {
					set = append(set, t)
				}
			}
			cfgs = append(cfgs, buildConfig{set: true, GOOS: pl[0], GOARCH: pl[1], Tags: set})
		}
	}
	return cfgs, nil
}

// platformWords are the build words that -tags cannot turn on: every GOOS
// and GOARCH the toolchain knows, and cgo, gc and gccgo. Any other word
// (purego, race, ...) is a tag the configs try.
func platformWords(root string) (map[string]bool, error) {
	cmd := exec.Command("go", "tool", "dist", "list")
	cmd.Dir = root
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go tool dist list: %v", err)
	}
	known := map[string]bool{"unix": true, "cgo": true, "gc": true, "gccgo": true}
	for _, l := range strings.Fields(string(raw)) {
		goos, goarch, _ := strings.Cut(l, "/")
		known[goos], known[goarch] = true, true
	}
	return known, nil
}

// moduleFile is a Go file the go tool could build into a package of the
// module. hidden: in a directory ./... leaves out ("_x", ".x", testdata);
// such a package is built only when something imports it.
type moduleFile struct {
	path   string // slash path from root
	hidden bool
	test   bool     // a _test.go file
	tags   []string // the custom tags its constraint uses
}

// inBuild: the file's package is one the go tool builds: not hidden, or
// listed by some config (built holds the directories of listed packages).
// A test file is built only where go test ./... goes: a hidden package's
// tests never run, even when a test imports the package.
func (f moduleFile) inBuild(built map[string]bool) bool {
	if f.test {
		return !f.hidden
	}
	return !f.hidden || built[path.Dir(f.path)+"/"]
}

// tagsOf: the custom tags of the files whose package is built.
func tagsOf(files []moduleFile, built map[string]bool) []string {
	found := map[string]bool{}
	for _, f := range files {
		if f.inBuild(built) {
			for _, t := range f.tags {
				found[t] = true
			}
		}
	}
	var tags []string
	for t := range found {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	return tags
}

// walkModule reads every directory and Go file of the module. It returns the
// files the go tool could build, test files too (nothing in a nested module or
// under harness/, no file whose name starts with "_" or ".", and no file
// whose constraint holds only with the "ignore" tag), and the custom tags
// their constraints use, //go:build and the older // +build alike.
//
// Reading every file here is also what keys the go test cache to the module:
// the go list child process does not count, so without it a new file would
// leave a stale "(cached)" pass.
func walkModule(root string) (files []moduleFile, err error) {
	known, err := platformWords(root)
	if err != nil {
		return nil, err
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if p == root {
				return nil
			}
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir // another module
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		name := path.Base(rel)
		if strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || under(rel, noGoIn) {
			return nil
		}
		expr := fileConstraint(src)
		if expr != nil && !satisfiable(expr, "ignore") {
			return nil // a //go:build ignore file: never built
		}
		f := moduleFile{path: rel, hidden: skippedByGo(path.Dir(rel)), test: strings.HasSuffix(name, "_test.go")}
		if expr != nil {
			found := map[string]bool{}
			expr.Eval(func(tag string) bool {
				if !known[tag] && tag != "ignore" && !strings.HasPrefix(tag, "go1.") && !found[tag] {
					found[tag] = true
					f.tags = append(f.tags, tag)
				}
				return false
			})
		}
		files = append(files, f)
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return files, err
}

// satisfiable: some setting of the tags in e, with off held false, makes e
// true. ("ignore" is a convention: no build turns it on.)
func satisfiable(e constraint.Expr, off string) bool {
	var vars []string
	e.Eval(func(t string) bool {
		if t != off {
			vars = append(vars, t)
		}
		return false
	})
	if len(vars) > 16 {
		return true // too many to try; count it as buildable
	}
	for mask := 0; mask < 1<<len(vars); mask++ {
		on := map[string]bool{}
		for i, v := range vars {
			on[v] = mask&(1<<i) != 0
		}
		if e.Eval(func(t string) bool { return on[t] }) {
			return true
		}
	}
	return false
}

// skippedByGo: ./... leaves out directories that start with "_" or ".", and
// testdata. rel is a directory, slash path from root.
func skippedByGo(rel string) bool {
	if rel == "." {
		return false
	}
	for _, el := range strings.Split(rel, "/") {
		if strings.HasPrefix(el, "_") || strings.HasPrefix(el, ".") || el == "testdata" {
			return true
		}
	}
	return false
}

// fileConstraint is the build constraint the go tool uses for src: its
// //go:build line, else its // +build lines together. A constraint is a line
// comment alone on its line in the header before the package clause; a line
// inside a /* */ comment is text, not a constraint (review #94 r3: a
// "//go:build ignore" in a block comment hid a test). go/parser finds the
// comments and the package clause, so no line is read by hand. Nil when
// there is none, or when src has no package clause.
func fileConstraint(src []byte) constraint.Expr {
	src = bytes.TrimPrefix(src, []byte("\uFEFF")) // the go tool skips a leading BOM (review #98 r1)
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.PackageClauseOnly|parser.ParseComments)
	if f == nil || !f.Package.IsValid() {
		return nil
	}
	var plus constraint.Expr
	for _, g := range f.Comments {
		for _, c := range g.List {
			if c.Pos() >= f.Package {
				return plus
			}
			off := fset.Position(c.Pos()).Offset
			if !strings.HasPrefix(c.Text, "//") || len(bytes.TrimSpace(src[bytes.LastIndexByte(src[:off], '\n')+1:off])) != 0 {
				continue // a /* */ comment, or a comment after other text on its line
			}
			switch {
			case constraint.IsGoBuild(c.Text):
				if e, err := constraint.Parse(c.Text); err == nil {
					return e
				}
			case constraint.IsPlusBuild(c.Text):
				if e, err := constraint.Parse(c.Text); err == nil {
					if plus == nil {
						plus = e
					} else {
						plus = &constraint.AndExpr{X: plus, Y: e}
					}
				}
			}
		}
	}
	return plus
}

// checkBuild checks the module as the go tool builds it under cfg. The
// caller's environment (GOFLAGS included) always applies; a set cfg adds its
// GOOS and GOARCH and an explicit -tags, which wins over any -tags in GOFLAGS.
//
// built gets the slash path (from root) of every file it checked.
func checkBuild(root string, cfg buildConfig, built map[string]bool) ([]string, error) {
	var out []string
	pkgs, err := goList(root, cfg, []string{"-export"})
	if err != nil {
		return nil, err
	}
	byPath := map[string]listedPackage{}
	for _, p := range pkgs {
		byPath[p.ImportPath] = p
	}
	arch := cfg.GOARCH
	if !cfg.set {
		if arch, err = goEnv(root, "GOARCH"); err != nil {
			return nil, err
		}
	}
	sizes := types.SizesFor("gc", arch)
	out = checkPackages(root, pkgs, nil, sizes, built)
	msgs, err := checkTests(root, cfg, byPath, sizes, built)
	return append(out, msgs...), err
}

// checkPackages applies every rule of the build (imports, binaries, harness
// branches) to the packages of this module in pkgs, a listing with export
// data; to those whose import path is in only, when only is not nil. A
// package go rebuilt for a test ("q [p.test]") is type-checked against what
// that test build imports (its ImportMap): q may use what an _test.go file of
// p exports (review #98 r2).
func checkPackages(root string, pkgs []listedPackage, only map[string]bool, sizes types.Sizes, built map[string]bool) []string {
	var out []string
	byPath := map[string]listedPackage{}
	for _, p := range pkgs {
		byPath[p.ImportPath] = p
	}
	for _, p := range pkgs {
		if p.Module == nil || p.Module.Path != module || testMain(p) || (only != nil && !only[pkgPath(p.ImportPath)]) {
			continue
		}
		if p.Error != nil {
			out = append(out, fmt.Sprintf("%s: %s", p.ImportPath, p.Error.Err))
			continue
		}
		lookup := func(path string) (io.ReadCloser, error) {
			if m, ok := p.ImportMap[path]; ok {
				path = m
			}
			q, ok := byPath[path]
			if !ok || q.Export == "" {
				return nil, fmt.Errorf("no export data for %s", path)
			}
			return os.Open(q.Export)
		}
		dir := strings.TrimPrefix(strings.TrimPrefix(pkgPath(p.ImportPath), module), "/")
		for _, f := range append(append([]string(nil), p.GoFiles...), p.CgoFiles...) {
			if rel, err := filepath.Rel(root, filepath.Join(p.Dir, f)); err == nil {
				built[filepath.ToSlash(rel)] = true
			}
		}
		if rel, err := filepath.Rel(root, p.Dir); err == nil {
			built[filepath.ToSlash(rel)+"/"] = true // listed, so its files count
		}
		for _, im := range p.Imports {
			if v := checkImport(dir, pkgPath(im), byPath[im].Standard); v != "" {
				out = append(out, v)
			}
		}
		if p.Name == "main" {
			if v := checkBinary(dir, p.Deps); v != "" {
				out = append(out, v)
			}
		}
		used, err := checkOnlyBy(p, dir)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: cannot parse, so the rules of who mints and who records pod runs were not checked: %v. Make the package build.", dir, err))
		}
		out = append(out, used...)
		msgs, err := harnessBranches(p, lookup, sizes)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: cannot type-check, so the harness-name rule was not checked: %v. Make the package build.", dir, err))
			continue
		}
		out = append(out, msgs...)
	}
	return out
}

// checkTests checks what go test builds under cfg, as `go list -test -deps`
// lists it: the go tool reads the build constraints, resolves the import
// paths (escapes included) and follows every import of a test, so nothing
// here reads a header or a path by hand (review #94 r1-r3, #95 r1).
//
//   - A package with test files ("p [p.test]", "p_test [p.test]") gets
//     everyBuildRule: the stage 3 rules, which hold for tests too.
//   - A package of this module the build did not list, that a test builds
//     (a testdata or "_x" package, one below a test-only tag, also when go
//     lists it only rebuilt for a test, "q [p.test]"), is code like any
//     other: checkPackages gives it every rule of the build, harness
//     branches included (review #98 r1).
//   - The test main go generates ("p.test") is no code of ours. It is told
//     by its file, which lives in the build cache, not by its name: a
//     package of ours may be called "x.test" (review #98 r1).
//
// prod is the listing of the build itself; built as in checkBuild.
func checkTests(root string, cfg buildConfig, prod map[string]listedPackage, sizes types.Sizes, built map[string]bool) ([]string, error) {
	var out []string
	pkgs, err := goList(root, cfg, []string{"-test"})
	if err != nil {
		return nil, err
	}
	std := map[string]bool{}
	for _, p := range pkgs {
		std[p.ImportPath] = p.Standard
	}
	testOnly := map[string]bool{}
	for _, p := range pkgs {
		if p.Module == nil || p.Module.Path != module || testMain(p) {
			continue
		}
		if p.Error != nil {
			out = append(out, fmt.Sprintf("%s: %s", p.ImportPath, p.Error.Err))
			continue
		}
		rel, err := filepath.Rel(root, p.Dir)
		if err != nil {
			return nil, err
		}
		dir := filepath.ToSlash(rel)
		base := pkgPath(p.ImportPath)
		for _, f := range append(append([]string(nil), p.TestGoFiles...), p.XTestGoFiles...) {
			built[path.Join(dir, f)] = true
		}
		if p.ForTest != "" && (base == p.ForTest || base == p.ForTest+"_test") {
			for _, im := range p.Imports {
				if v := everyBuildRule(dir, pkgPath(im), std[im]); v != "" {
					out = append(out, v)
				}
			}
			continue
		}
		if _, ok := prod[base]; !ok {
			testOnly[base] = true
		}
	}
	if len(testOnly) == 0 {
		return out, nil
	}
	// The tests that build them, listed again with export data: each helper
	// is type-checked in the test build it is part of, not on its own.
	roots := map[string]bool{}
	for _, p := range pkgs {
		if p.ForTest == "" || roots[p.ForTest] {
			continue
		}
		for _, d := range p.Deps {
			if testOnly[pkgPath(d)] {
				roots[p.ForTest] = true
				break
			}
		}
	}
	var paths []string
	for r := range roots {
		paths = append(paths, r)
	}
	sort.Strings(paths)
	listed, err := goList(root, cfg, []string{"-test", "-export"}, paths...)
	if err != nil {
		return nil, err
	}
	return append(out, checkPackages(root, listed, testOnly, sizes, built)...), nil
}

// testMain: the main package go generates for a test. Its one file is in
// the build cache, an absolute path; a package's own files are names in its
// directory.
func testMain(p listedPackage) bool {
	return p.Name == "main" && p.ForTest == "" && len(p.GoFiles) == 1 && filepath.IsAbs(p.GoFiles[0])
}

func goEnv(root, name string) (string, error) {
	cmd := exec.Command("go", "env", name)
	cmd.Dir = root
	raw, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go env %s: %v", name, err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// goList lists the packages ./... (or the given import paths) builds under
// cfg, and all they import: `go list -e -deps -json` with flags (-export for
// export data, -test for what go test builds).
func goList(root string, cfg buildConfig, flags []string, paths ...string) ([]listedPackage, error) {
	if len(paths) == 0 {
		paths = []string{"./..."}
	}
	args := append([]string{"list", "-e", "-deps", "-json"}, flags...)
	if cfg.set {
		args = append(args, "-tags="+strings.Join(cfg.Tags, ","))
	}
	cmd := exec.Command("go", append(args, paths...)...)
	cmd.Dir = root
	if cfg.set {
		cmd.Env = append(os.Environ(), "GOOS="+cfg.GOOS, "GOARCH="+cfg.GOARCH, "CGO_ENABLED=0")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v: %s", err, stderr.String())
	}
	var pkgs []listedPackage
	dec := json.NewDecoder(bytes.NewReader(raw))
	for dec.More() {
		var p listedPackage
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

// checkImport: standard is what `go list` says about the imported package,
// not a guess from its path.
func checkImport(dir, path string, standard bool) string {
	for _, p := range stdlibOnly {
		if !under(dir, p) || standard || under(path, module+"/"+p) {
			continue
		}
		return fmt.Sprintf("%s imports %s, but %s may import only the standard library (module-map.md). Move the code that needs it out of %s, or pass the value in from the caller.", dir, path, p, p)
	}
	for leaf, may := range leaves {
		if !under(dir, leaf) || standard || under(path, module+"/"+leaf) || slices.ContainsFunc(may, func(m string) bool { return under(path, module+"/"+m) }) {
			continue
		}
		return fmt.Sprintf("%s imports %s, but %s may import only the standard library and %s (module-map.md). Pass the value in from the caller.", dir, path, leaf, strings.Join(may, ", "))
	}
	if v := everyBuildRule(dir, path, standard); v != "" {
		return v
	}
	if under(path, sqlLib) && dir != sqlOnlyIn {
		return fmt.Sprintf("%s imports %s, but only %s may import %s (stage 3 module-map rule 11): its tests check who writes the start history, and a connection opened elsewhere has none. Call a method of the store.", dir, path, sqlOnlyIn, sqlLib)
	}
	if under(path, websocketLib) && !slices.ContainsFunc(websocketOnlyIn, func(d string) bool { return under(dir, d) }) {
		return fmt.Sprintf("%s imports %s, but only %s may import the WebSocket library (module-map.md).", dir, path, strings.Join(websocketOnlyIn, " and "))
	}
	if under(path, yamlLib) && !under(dir, yamlOnlyIn) {
		return fmt.Sprintf("%s imports %s, but only %s may import the YAML parser, and only tests use it (rationale 4-9). Read the YAML in a test through %s.", dir, path, yamlOnlyIn, yamlOnlyIn)
	}
	if under(path, module+"/"+yamlOnlyIn) {
		return fmt.Sprintf("%s imports %s, which is for tests only: it would put the YAML parser in a binary. Import it from a _test.go file.", dir, path)
	}
	for _, r := range runnerIn {
		for _, n := range runnerNot {
			if under(dir, r) && under(path, module+"/"+n) {
				return fmt.Sprintf("%s imports %s, but the runner imports none of the server's packages (module-map.md): it would link the store and SQLite into every pod. Talk to the server over internal/runnerwire.", dir, path)
			}
		}
	}
	if under(dir, cliIn) && under(path, module) && !slices.ContainsFunc(cliMay, func(m string) bool { return under(path, module+"/"+m) }) {
		return fmt.Sprintf("%s imports %s, but the CLI imports only %s of this module (module-map.md): it goes into every pod, and a server package would bring the store and SQLite with it. Call the server over the API instead.", dir, path, strings.Join(cliMay, ", "))
	}
	return ""
}

// everyBuildRule: the rules that hold for every file the go tool builds,
// tests and test-only packages too (review #94 r1-r3, #95 r1: a test, a tag
// only tests use, or a package only a test imports took a forbidden import
// past a check of the build alone). checkImport applies them to the build,
// checkTests to go test's.
func everyBuildRule(dir, path string, standard bool) string {
	if under(dir, fvrunIn) && !standard {
		return fmt.Sprintf("%s imports %s, but %s imports only the standard library, not even a package below it (Shared fv-foreground module-map; review #95 r1): it is the parent of every command fv runs. Write it with the standard library.", dir, path, fvrunIn)
	}
	if under(path, module+"/"+fvrunIn) && !(dir == fvrunIn && path == module+"/"+fvrunIn) {
		return fmt.Sprintf("%s imports %s, but nothing imports %s (Shared fv-foreground module-map; review #95 r1): it is a command of its own. Run the binary.", dir, path, fvrunIn)
	}
	if under(dir, kubernetesOnlyIn) && !standard && !under(path, module+"/"+kubernetesOnlyIn) &&
		!slices.ContainsFunc(computeMay, func(m string) bool { return under(path, module+"/"+m) }) &&
		!slices.ContainsFunc(kubernetesClients, func(k string) bool { return under(path, k) }) {
		return fmt.Sprintf("%s imports %s, but %s imports only the standard library, a Kubernetes client (%s) and %s of this module (stage 3 rationale 6, module-map rule 2): it knows no database, turn or schedule. Pass what it needs in from cmd/factoryd.", dir, path, kubernetesOnlyIn, strings.Join(kubernetesClients, ", "), strings.Join(computeMay, ", "))
	}
	for _, k := range kubernetesClients {
		if under(path, k) && !under(dir, kubernetesOnlyIn) {
			return fmt.Sprintf("%s imports %s, but only %s may import a Kubernetes client (module-map.md). Put the call behind a function in %s and call that.", dir, path, kubernetesOnlyIn, kubernetesOnlyIn)
		}
	}
	if under(path, sqlLib) && dir != sqlOnlyIn && !slices.Contains(sqlTestsIn, dir) {
		return fmt.Sprintf("%s imports %s, but only %s may import %s, tests too (stage 3 module-map rule 11): its tests check who writes the start history, and a connection opened elsewhere has none. Call a method of the store, or of a server the test runs.", dir, path, sqlOnlyIn, sqlLib)
	}
	for _, n := range controlNot {
		if under(dir, controlIn) && under(path, module+"/"+n) {
			return fmt.Sprintf("%s imports %s, but %s imports none of %s (module-map.md). Add the method to an interface in %s and pass the value in from cmd/factoryd.", dir, path, controlIn, strings.Join(controlNot, ", "), controlIn)
		}
	}
	return ""
}

// checkOnlyBy: no use (a call or a method value) named as an onlyBy key in
// the package's files outside its directories. By name, not by type: a
// method of that name on another type is a second writer all the same.
func checkOnlyBy(p listedPackage, dir string) ([]string, error) {
	var out []string
	fset := token.NewFileSet()
	for _, name := range append(append([]string(nil), p.GoFiles...), p.CgoFiles...) {
		f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, 0)
		if err != nil {
			return nil, err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			// Any use, not only a call: a method value handed on mints as
			// well (review #102 r1).
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			// The package itself, not one below it: a package of its own
			// under internal/gateway is another writer (review #106 r1).
			if r, ok := onlyBy[sel.Sel.Name]; ok && !slices.Contains(r.may, dir) {
				out = append(out, fmt.Sprintf("%s/%s uses %s, but only %s may (%s).", dir, name, sel.Sel.Name, strings.Join(r.may, ", "), r.why))
			}
			return true
		})
	}
	return out, nil
}

// checkBinary: a command (package main) links neither the YAML parser nor
// internal/openapidoc, however indirectly (review #72 r1: a module of
// another path may bring it). deps is its whole list from go list -deps.
func checkBinary(dir string, deps []string) string {
	for _, d := range deps {
		if under(d, yamlLib) || under(d, module+"/"+yamlOnlyIn) {
			return fmt.Sprintf("%s links %s through its dependencies, but the YAML parser is for tests only (rationale 4-9). Find the import with `go mod why %s` and drop it.", dir, d, d)
		}
	}
	return ""
}

// harnessBranches type-checks the package and finds code that decides on a
// particular harness: a harness value compared with, or switched on, a string
// constant (literal or named, in parentheses or not), passed with one to a
// strings function (strings.EqualFold, HasPrefix, …), or a constant converted
// to domain.HarnessName. A harness value is anything of type
// domain.HarnessName, or a string variable or field named exactly "harness".
// Comparing with "" asks whether a harness was given and names none.
func harnessBranches(p listedPackage, lookup importer.Lookup, sizes types.Sizes) ([]string, error) {
	const fix = "code must not branch on a harness name (module-map.md). Put what differs in the harness's chart values or in its adapter, and read it from there."
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range append(append([]string(nil), p.GoFiles...), p.CgoFiles...) {
		f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "gc", lookup), Sizes: sizes}
	if _, err := conf.Check(p.ImportPath, fset, files, info); err != nil {
		return nil, fmt.Errorf("type-check %s: %w", p.ImportPath, err)
	}

	var out []string
	rel := strings.TrimPrefix(strings.TrimPrefix(pkgPath(p.ImportPath), module), "/")
	report := func(n ast.Node, what string) {
		pos := fset.Position(n.Pos())
		out = append(out, fmt.Sprintf("%s/%s:%d: %s: %s", rel, filepath.Base(pos.Filename), pos.Line, what, fix))
	}
	isConst := func(e ast.Expr) bool {
		tv := info.Types[e]
		return tv.Value != nil && tv.Value.Kind() == constant.String && constant.StringVal(tv.Value) != ""
	}
	isHarness := func(e ast.Expr) bool { return harnessValue(info, e) }

	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BinaryExpr:
				if (n.Op == token.EQL || n.Op == token.NEQ) &&
					((isHarness(n.X) && isConst(n.Y)) || (isHarness(n.Y) && isConst(n.X))) {
					report(n, "compares a harness with a name")
				}
			case *ast.SwitchStmt:
				if n.Tag == nil || !isHarness(n.Tag) {
					return true
				}
				for _, s := range n.Body.List {
					for _, e := range s.(*ast.CaseClause).List {
						if isConst(e) {
							report(e, "switches on a harness with a named case")
						}
					}
				}
			case *ast.CallExpr:
				if tv := info.Types[n.Fun]; tv.IsType() {
					if len(n.Args) == 1 && isConst(n.Args[0]) && isHarnessType(tv.Type) {
						report(n, "names a harness in code")
					}
					return true
				}
				if fn := calledFunc(info, n.Fun); fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "strings" && stringsPredicates[fn.Name()] {
					h, c := false, false
					for _, a := range n.Args {
						h = h || isHarness(a)
						c = c || isConst(a)
					}
					if h && c {
						report(n, "compares a harness with a name using strings."+fn.Name())
					}
				}
			}
			return true
		})
	}
	return out, nil
}

// stringsPredicates are the strings functions that compare; the rest
// (ToLower, ReplaceAll, …) only reshape a value.
var stringsPredicates = map[string]bool{
	"EqualFold": true, "HasPrefix": true, "HasSuffix": true, "Contains": true,
	"Compare": true, "CutPrefix": true, "CutSuffix": true,
}

// isHarnessType: domain.HarnessName, through any alias.
func isHarnessType(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	obj := n.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path()+"."+obj.Name() == harnessType
}

// harnessValue: e, without parentheses, type conversions and reshaping
// strings calls (strings.ToLower(h), strings.TrimSpace(h), …), has type
// domain.HarnessName, or is a string variable or field named "harness".
func harnessValue(info *types.Info, e ast.Expr) bool {
	for {
		if x, ok := e.(*ast.ParenExpr); ok {
			e = x.X
			continue
		}
		if x, ok := e.(*ast.CallExpr); ok && len(x.Args) >= 1 {
			if info.Types[x.Fun].IsType() && len(x.Args) == 1 {
				if isHarnessType(info.Types[x].Type) {
					return true
				}
				e = x.Args[0]
				continue
			}
			if fn := calledFunc(info, x.Fun); fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "strings" && !stringsPredicates[fn.Name()] {
				e = x.Args[0]
				continue
			}
		}
		break
	}
	tv, ok := info.Types[e]
	if !ok || tv.Type == nil || tv.Value != nil {
		return false
	}
	if isHarnessType(tv.Type) {
		return true
	}
	if b, ok := tv.Type.Underlying().(*types.Basic); !ok || b.Kind() != types.String {
		return false
	}
	var name string
	switch x := e.(type) {
	case *ast.Ident:
		name = x.Name
	case *ast.SelectorExpr:
		name = x.Sel.Name
	}
	return strings.EqualFold(name, "harness")
}

func calledFunc(info *types.Info, fun ast.Expr) *types.Func {
	for {
		p, ok := fun.(*ast.ParenExpr)
		if !ok {
			break
		}
		fun = p.X
	}
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	}
	if id == nil {
		return nil
	}
	fn, _ := info.Uses[id].(*types.Func)
	return fn
}

// pkgPath is the import path of a listed package: "p [p.test]" is p built
// for p's test.
func pkgPath(listed string) string {
	p, _, _ := strings.Cut(listed, " ")
	return p
}

func under(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

func repoRoot(t *testing.T) string {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above " + dir)
		}
		dir = parent
	}
}

// claimUses: every request on claims in a package (files: its non-test
// files) that is not a create. The server reaches the API through client-go's
// REST client (compute.Kube), where a request names its resource as a string.
// The package is type-checked without its imports, so each string is judged
// by its value, not by how the source spells it (an escape, a sum of
// constants: review #108 r1):
//
//   - Resource is only called, never taken as a value, and only with a
//     constant naming one of kubeResources (review #108 r2: a method value,
//     a sum of variables);
//   - a constant whose value names "persistentvolumeclaims" stands only as
//     the argument of Resource in one chain Post()….Do(ctx).Error() whose
//     calls are all in claimCreate (claimCreated);
//   - no path is built by hand (AbsPath, RequestURI, Suffix, Prefix);
//   - no typed claim client (PersistentVolumeClaims): the generated clients
//     link the YAML parser, and their calls are not seen here.
func claimUses(files map[string][]byte) []string {
	const fix = "a claim is only created here (stage 3 module-map rule 4: the Role gives the server create on claims, nothing else). Make it as compute.Kube.createClaim does, in one expression: Post().Namespace(ns).Resource(\"persistentvolumeclaims\").Body(claim).Do(ctx).Error(); name pods and secrets as compute.Kube.pods and .secrets do, Resource with a constant; a folder is deleted only for an agent the database knows is deleted, a later stage's work."
	fset := token.NewFileSet()
	var parsed []*ast.File
	names := map[*ast.File]string{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f, err := parser.ParseFile(fset, name, files[name], 0)
		if err != nil {
			continue // the build reports it
		}
		parsed = append(parsed, f)
		names[f] = name
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	conf := types.Config{
		Importer: noImports{},
		Error:    func(error) {}, // the imports are not read: their errors are expected
	}
	_, _ = conf.Check("p", fset, parsed, info)
	var out []string
	for _, f := range parsed {
		file := names[f]
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			if e, ok := n.(ast.Expr); ok {
				if v := info.Types[e].Value; v != nil && v.Kind() == constant.String &&
					strings.Contains(strings.ToLower(constant.StringVal(v)), "persistentvolumeclaims") {
					if !claimCreated(e, stack) {
						out = append(out, fmt.Sprintf("%s: names the resource persistentvolumeclaims outside a create: %s", file, fix))
					}
					return false // its parts are this name
				}
			}
			if sel, ok := n.(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "PersistentVolumeClaims":
					out = append(out, fmt.Sprintf("%s: uses a typed claim client: %s", file, fix))
				case "AbsPath", "RequestURI", "Suffix", "Prefix":
					out = append(out, fmt.Sprintf("%s: builds a request path by hand (%s): %s", file, sel.Sel.Name, fix))
				case "Resource":
					call, ok := stack[len(stack)-1].(*ast.CallExpr)
					switch {
					case !ok || call.Fun != sel || len(call.Args) != 1:
						out = append(out, fmt.Sprintf("%s: takes Resource other than to call it with one resource: %s", file, fix))
					case !slices.Contains(kubeResources, constString(info.Types[call.Args[0]].Value)):
						out = append(out, fmt.Sprintf("%s: asks for a resource that is not a constant of %v: %s", file, kubeResources, fix))
					}
				}
			}
			stack = append(stack, n)
			return true
		})
	}
	return out
}

// kubeResources are the resources kubernetesOnlyIn's code may name: those the
// chart's Role and ClusterRole give the server (charts/factory/templates/server-rbac.yaml).
var kubeResources = []string{"pods", "secrets", "persistentvolumeclaims", "nodes"}

// constString is v's string, or "" for a value that is not a constant string.
func constString(v constant.Value) string {
	if v == nil || v.Kind() != constant.String {
		return ""
	}
	return constant.StringVal(v)
}

// noImports: claimUses reads a package's own constants and types only.
type noImports struct{}

func (noImports) Import(path string) (*types.Package, error) {
	return nil, fmt.Errorf("%s: not read", path)
}

// claimCreated: e (under the nodes of stack, outermost first) is the
// argument of a Resource call in a chain of calls, all in claimCreate, that
// starts with Post and ends with Error.
func claimCreated(e ast.Expr, stack []ast.Node) bool {
	i := len(stack) - 1
	if i < 0 {
		return false
	}
	call, ok := stack[i].(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || call.Args[0] != e {
		return false
	}
	if s, ok := call.Fun.(*ast.SelectorExpr); !ok || s.Sel.Name != "Resource" {
		return false
	}
	// Climb to the end of the chain: each parent selects on or calls it.
	var top ast.Expr = call
climb:
	for i--; i >= 0; i-- {
		switch p := stack[i].(type) {
		case *ast.SelectorExpr:
			if p.X != top {
				break climb
			}
			top = p
		case *ast.CallExpr:
			if p.Fun != top {
				break climb
			}
			top = p
		default:
			break climb
		}
	}
	// Walk down the chain's calls, last first.
	var calls []string
	for e := top; ; {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			break
		}
		s, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			break
		}
		calls = append(calls, s.Sel.Name)
		e = s.X
	}
	if len(calls) == 0 || calls[0] != "Error" || calls[len(calls)-1] != "Post" {
		return false
	}
	for _, c := range calls {
		if !claimCreate[c] {
			return false
		}
	}
	return true
}
