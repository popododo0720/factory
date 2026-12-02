//go:build unix

// Command gatecheck is the check of internal/runner's gate_test.go (zone.go
// says what it refuses), as a tool of go vet:
//
//	go vet -vettool=gatecheck [build flags] ./internal/runner
//
// scripts/go-test.sh is the one that runs it so, before the tests, with the
// build flags it then gives go test.
//
// The check reads one build, and which build is the go command's to say:
// go vet hands a tool, for each package, the files it builds (build
// constraints, -tags and -overlay applied; the paths are where the bytes
// are), the export data of what they import (as this build compiles it:
// -modfile, a workspace), and runs it with GOARCH set. The check works out
// none of that. Three rounds it did, from tag names and the shape of source
// lines, and each round a build it had not thought of ran a wait it never
// read (review #137 r1, r2, r3).
//
// It does not run the package it reads: a test binary runs its package's
// initializers before any check in it (review #137 r2).
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/importer"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// runner is the package whose gate_test.go is the zone.
const runner = "github.com/popododo0720/factory/internal/runner"

// reportEnv names a file. The check appends "ok <package>" to it when it has
// read the zone, in the build go vet handed it, and refuses nothing. The
// entry gives a new file and takes the tests as checked only with that line
// in it: a vet that never came to the zone (no such package in the
// patterns, gate_test.go not in this build or replaced by an overlay, a
// vet result from the cache) says nothing, and nothing is not yes.
const reportEnv = "GATECHECK_REPORT"

// unit is what go vet writes for one package into the .cfg file it names as
// the tool's last argument: the fields of cmd/go's vetConfig this tool
// reads. The go command's, not ours: read, never rebuilt.
type unit struct {
	Compiler    string            // "gc"
	Dir         string            // the package's directory
	ImportPath  string            //
	GoFiles     []string          // absolute; an overlay's replacement in place of the file it replaces
	NonGoFiles  []string          // .s, .c and the like, as GoFiles
	ImportMap   map[string]string // import path in the source -> package path
	PackageFile map[string]string // package path -> export data, of this build
	VetxOnly    bool              // a dependency: go vet wants only its facts
	VetxOutput  string            // where to write them
	GoVersion   string            // the module's language version
}

func main() {
	if len(os.Args) == 4 && (os.Args[1] == "-overlay" || os.Args[1] == "-modfile") { // scripts/go-test.sh, before go vet
		take := overlayKeepsTheZone
		if os.Args[1] == "-modfile" {
			take = modfileCopy
		}
		if err := take(os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "-flags" { // go vet asks which flags the tool has
		fmt.Println("[]")
		return
	}
	if len(os.Args) == 2 && strings.HasPrefix(os.Args[1], "-V") { // and what it is, for its cache
		fmt.Printf("gatecheck version devel buildID=%s\n", self())
		return
	}
	cfg := os.Args[len(os.Args)-1]
	if len(os.Args) < 2 || !strings.HasSuffix(cfg, ".cfg") {
		fmt.Fprintln(os.Stderr, "gatecheck is a tool of go vet: scripts/go-test.sh runs it")
		os.Exit(2)
	}
	if err := check(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// self is the hash of this executable.
func self() string {
	f, err := os.Open(os.Args[0])
	if err != nil {
		return "unknown"
	}
	defer f.Close()
	h := sha256.New()
	io.Copy(h, f)
	return fmt.Sprintf("%02x", h.Sum(nil))
}

// check does one unit. Another package's: nothing to say (its empty facts
// are written, so that go vet does not ask again). The runner's with
// gate_test.go among its files: the zone's rules; then "ok" to the report.
// For the runner no facts are ever written, so go vet keeps no result of it
// and asks every time.
func check(cfgFile string) error {
	b, err := os.ReadFile(cfgFile)
	if err != nil {
		return err
	}
	var u unit
	if err := json.Unmarshal(b, &u); err != nil {
		return fmt.Errorf("gate check: %s: %v", cfgFile, err)
	}
	// Every file of every package of the build is a regular file: go
	// reads a FIFO again for each step, and the tests, built after, may be
	// given other bytes than the check (review #144 r2, the overlay's
	// FIFO). Not opened: a FIFO is not waited on.
	for _, name := range slices.Concat(u.GoFiles, u.NonGoFiles) {
		st, err := os.Stat(name)
		if err != nil {
			return fmt.Errorf("gate check: %v", err)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("gate check: %s (of %s) is not a regular file (%s): each reader may be given other bytes", name, u.ImportPath, st.Mode().Type())
		}
	}
	if u.ImportPath != runner {
		return os.WriteFile(u.VetxOutput, nil, 0o666)
	}
	// The runner's: never any facts, whatever is found. go vet keys what
	// it keeps by the files' names and bytes, not by where an overlay took
	// the bytes from: a "nothing to read here" kept for a build whose
	// gate_test.go came from an overlay was given back, unasked, for the
	// same bytes on disk.
	zone := filepath.Join(u.Dir, "gate_test.go")
	if u.VetxOnly || !has(u.GoFiles, zone) {
		return nil
	}
	// cgo: go vet hands over the Go files cgo made in place of the ones
	// written, and the import "C" only in ImportMap (review #144 r1: a
	// refusal in the importer never saw it).
	if _, ok := u.ImportMap["C"]; ok {
		return errors.New(`gate check: cgo (import "C"): what cgo makes of a file is not source the check reads: keep cgo out of the runner`)
	}
	if u.Compiler != "gc" {
		return fmt.Errorf("gate check: the compiler is %s: the check reads gc's export data", u.Compiler)
	}
	src := map[string]string{}
	for _, name := range u.GoFiles {
		text, err := readRegular(name)
		if err != nil {
			return fmt.Errorf("gate check: %v", err)
		}
		src[shown(u.Dir, name)] = string(text)
	}
	ws, err := channelWaits(src, "gate_test.go", build{imp: imports(u), arch: os.Getenv("GOARCH"), goVersion: u.GoVersion})
	if err != nil {
		return fmt.Errorf("gate check: %v", err)
	}
	var lines []string
	for _, w := range ws {
		lines = append(lines, fmt.Sprintf("%s: %s, in %s: %s", w.at, w.what, w.fn, gateFixes[w.kind]))
	}
	if len(lines) > 0 {
		return errors.New("gate_test.go waits outside await and has (gatecheck):\n" + strings.Join(lines, "\n"))
	}
	f, err := os.OpenFile(os.Getenv(reportEnv), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("gate check: nowhere to say ok (%s): %v", reportEnv, err)
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "ok %s\n", u.ImportPath)
	return err
}

func has(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// shown is a file of the unit as the check names it: its name in the
// package's directory, or the whole path of a file that is elsewhere (an
// overlay's replacement), so that it is never taken for the zone.
func shown(dir, name string) string {
	if filepath.Dir(name) == dir {
		return filepath.Base(name)
	}
	return name
}

// imports is the unit's imports from the export data go vet names.
func imports(u unit) gotypes.Importer {
	gc := importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) {
		file, ok := u.PackageFile[path]
		if !ok {
			return nil, errors.New("go vet named no export data for " + path)
		}
		return os.Open(file)
	})
	return importerFunc(func(path string) (*gotypes.Package, error) {
		if path == "unsafe" {
			return gotypes.Unsafe, nil
		}
		to, ok := u.ImportMap[path]
		if !ok {
			return nil, errors.New("go vet named no package for the import " + path)
		}
		return gc.Import(to)
	})
}

type importerFunc func(string) (*gotypes.Package, error)

func (f importerFunc) Import(path string) (*gotypes.Package, error) { return f(path) }

// zonePath is the zone as the go command names it: run from the module's
// root (scripts/go-test.sh is), whose working directory go reads as this
// does.
const zonePath = "internal/runner/gate_test.go"

// readRegular reads a file that is a regular file as it is opened. A FIFO
// or a device can give each reader other bytes: the check and go test
// each read what they were given, and a FIFO gave the check an empty
// overlay and the tests one that replaced the zone (review #144 r2). Opened
// without waiting for a writer, so a FIFO is refused, not waited on.
func readRegular(name string) ([]byte, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (%s): each reader may be given other bytes", name, st.Mode().Type())
	}
	return io.ReadAll(f)
}

// overlayKeepsTheZone refuses an overlay file (go's -overlay) that changes
// which bytes the build compiles as the zone: one that replaces or deletes
// gate_test.go, or puts gate_test.go's file under another name. go vet
// hands the tool each file's bytes by where they are, not by the name the
// build gives them: a zone replaced and the original under another name
// read as the zone, and the tests ran the replacement (review #144 r1).
// Read with go's own reader of the file (encoding/json into Replace, keys
// made absolute and cleaned as go does), so that it is the file go reads.
// Any other overlay is go's to apply and the check's to read.
//
// The overlay and every file it names are read once, here, each a regular
// file, into dir: dir/overlay.json names the copies, and go vet and go
// test are both given that, so both build the bytes this read (review
// #144 r2).
func overlayKeepsTheZone(file, dir string) error {
	b, err := readRegular(file)
	if err != nil {
		return fmt.Errorf("gate check: -overlay: %v", err)
	}
	var o struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &o); err != nil {
		return fmt.Errorf("gate check: -overlay %s: %v", file, err)
	}
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("gate check: -overlay: %v", err)
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(wd, p)
	}
	zone := abs(zonePath)
	zst, err := os.Stat(zone)
	if err != nil {
		return fmt.Errorf("gate check: -overlay: %v", err)
	}
	isZone := func(p string) bool {
		if abs(p) == zone {
			return true
		}
		st, err := os.Stat(abs(p))
		return err == nil && os.SameFile(st, zst)
	}
	var refused []string // each, in the order of the names: the same answer every run
	copied := map[string]string{}
	for i, from := range slices.Sorted(maps.Keys(o.Replace)) {
		to := o.Replace[from]
		if isZone(from) {
			refused = append(refused, fmt.Sprintf("gate check: -overlay %s replaces %s (with %q): the zone is built from disk, where the check reads it", file, zonePath, to))
		}
		if to != "" && isZone(to) {
			refused = append(refused, fmt.Sprintf("gate check: -overlay %s puts %s in as %s: the zone is built under its own name", file, zonePath, from))
		}
		copied[from] = to
		if to == "" {
			continue
		}
		b, err := readRegular(abs(to))
		if err != nil {
			refused = append(refused, fmt.Sprintf("gate check: -overlay %s puts %s in as %s: %v", file, to, from, err))
			continue
		}
		// Under its own name, in a directory of its own: what the check
		// says of the file names it as the overlay did.
		copied[from] = filepath.Join(dir, fmt.Sprint(i), filepath.Base(to))
		if err := os.Mkdir(filepath.Dir(copied[from]), 0o700); err != nil {
			return fmt.Errorf("gate check: -overlay: %v", err)
		}
		if err := os.WriteFile(copied[from], b, 0o600); err != nil {
			return fmt.Errorf("gate check: -overlay: %v", err)
		}
	}
	if len(refused) > 0 {
		return errors.New(strings.Join(refused, "\n"))
	}
	b, err = json.Marshal(struct{ Replace map[string]string }{copied})
	if err != nil {
		return fmt.Errorf("gate check: -overlay: %v", err)
	}
	return os.WriteFile(filepath.Join(dir, "overlay.json"), b, 0o600)
}

// modfileCopy reads go's -modfile FILE (FILE.mod, and its FILE.sum when
// there is one), each a regular file, once, into dir/go.mod and dir/go.sum:
// go vet and go test are both given the copy, so both build the module
// this read (review #144 r2, as the overlay).
func modfileCopy(file, dir string) error {
	if !strings.HasSuffix(file, ".mod") {
		return fmt.Errorf("gate check: -modfile %s: not a .mod file", file)
	}
	b, err := readRegular(file)
	if err != nil {
		return fmt.Errorf("gate check: -modfile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), b, 0o600); err != nil {
		return fmt.Errorf("gate check: -modfile: %v", err)
	}
	sum := strings.TrimSuffix(file, ".mod") + ".sum"
	if _, err := os.Lstat(sum); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if b, err = readRegular(sum); err != nil {
		return fmt.Errorf("gate check: -modfile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), b, 0o600); err != nil {
		return fmt.Errorf("gate check: -modfile: %v", err)
	}
	return nil
}
