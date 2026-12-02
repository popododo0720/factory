#!/bin/sh
# Regression tests for go-test.sh, the one way the repo's tests run: each
# in a copy of this checkout's tracked files with a build that reviews
# found the gate check did not read (review #137 r1-r3), and the
# entry given the flags that make that build. Each must stop before a test
# runs, with the line that says why; the controls must say "gate check: ok"
# and run their tests (./proto/api, small). The refusals of flags it does
# not take run nothing.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
tmp="$(mktemp -d)"
trap 'chmod -R u+w "$tmp" 2>/dev/null; rm -rf "$tmp"' EXIT
fails=0
label=

# tree NAME: a fresh copy of the tracked files, in $tmp/NAME; cd's there.
tree() {
	d="$tmp/$1"
	mkdir -p "$d"
	(cd "$root" && git ls-files -z | xargs -0 tar -cf -) | tar -xf - -C "$d"
	cd "$d"
}

# entry WANT-EXIT WANT-LINE [ENV=VALUE...] -- ARGS...: go-test.sh in this
# copy; its exit must be WANT-EXIT and a line of its output match
# WANT-LINE (grep -E). A refusal (exit 1 or 2) must run no test; a pass
# must have run ./proto/api's tests (review #144 r1: a pass that ran
# nothing passed). Either way go-test.sh leaves nothing in its TMPDIR. The
# case is named by the copy, or by $label when it is set.
entry() {
	want=$1 line=$2 name=${label:-$(basename "$PWD")}
	shift 2
	envs=
	while [ "$1" != -- ]; do
		envs="$envs $1"
		shift
	done
	shift
	mkdir "$tmp/$name.tmp"
	set +e
	# shellcheck disable=SC2086
	env TMPDIR="$tmp/$name.tmp" $envs scripts/go-test.sh "$@" >"$tmp/$name.out" 2>&1
	got=$?
	set -e
	why=
	[ -z "$(ls -A "$tmp/$name.tmp")" ] || why="left in its TMPDIR: $(ls -A "$tmp/$name.tmp" | tr '\n' ' ')"
	rm -rf "$tmp/$name.tmp"
	[ "$got" = "$want" ] || why="exit $got, want $want"
	grep -Eq -- "$line" "$tmp/$name.out" || why="${why:+$why; }no line matching '$line'"
	if [ "$want" != 0 ] && grep -Eq '^(ok|FAIL|---|panic:)' "$tmp/$name.out"; then
		why="${why:+$why; }a test ran"
	fi
	if [ "$want" = 0 ] && ! grep -Eq '^ok[[:space:]]+[^[:space:]]+/proto/api([[:space:]]|$)' "$tmp/$name.out"; then
		why="${why:+$why; }./proto/api's tests did not run"
	fi
	if [ -n "$why" ]; then
		echo "FAIL $name ($*): $why" >&2
		sed 's/^/     | /' "$tmp/$name.out" | head -n 20 >&2
		fails=$((fails + 1))
	else
		echo "ok   $name ($*)"
	fi
}

never='var quenchNever = make(chan struct{})'
read_method='func (quenchReader) Read([]byte) (int, error) { <-quenchNever; return 0, nil }'
# gate_reads: the zone gets a type and a test that reads it if it is a
# Reader; a Read elsewhere would wait.
gate_reads() {
	cat >>internal/runner/gate_test.go <<X

type quenchReader struct{}

func TestReviewRead(t *testing.T) {
	var r any = quenchReader{}
	if rd, ok := r.(io.Reader); ok {
		io.Copy(io.Discard, rd)
	}
}
X
}
read_in() { echo "has its method Read in $1"; }

# ---- review #137 r3: files go picks that a tag check missed
tree r3-plus-build
gate_reads
printf '// +build gateReview\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=gateReview ./proto/api

tree r3-block-comment
gate_reads
printf '/*\npackage runner\n*/\n//go:build gateReview\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=gateReview ./proto/api

tree r3-go1.0
gate_reads
printf '//go:build go1.0\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=go1.0 ./proto/api

# ---- review #137 r3: the command line's -overlay and -modfile
tree r3-overlay-replaces-zone
mkdir _ov
cp internal/runner/gate_test.go _ov/gate_test.go
printf '\n%s\n\nfunc TestReviewRead(t *testing.T) { <-quenchNever }\n' "$never" >>_ov/gate_test.go
printf '{"Replace":{"%s":"%s"}}\n' "$PWD/internal/runner/gate_test.go" "$PWD/_ov/gate_test.go" >_ov/overlay.json
entry 2 'replaces internal/runner/gate_test.go' -- -overlay=_ov/overlay.json ./proto/api

# ---- review #144 r1: the overlay's names are not where go vet's bytes are
tree overlay-renames-zone
mkdir _ov
cp internal/runner/gate_test.go _ov/gate_test.go
printf '\n%s\n\nfunc TestReviewRead(t *testing.T) { <-quenchNever }\n' "$never" >>_ov/gate_test.go
printf '{"Replace":{"internal/runner/gate_test.go":"_ov/gate_test.go","internal/runner/review_original_test.go":"internal/runner/gate_test.go"}}\n' >_ov/overlay.json
entry 2 'replaces internal/runner/gate_test.go' -- -overlay=_ov/overlay.json ./proto/api
grep -q 'puts internal/runner/gate_test.go in as internal/runner/review_original_test.go' "$tmp/overlay-renames-zone.out" || {
	echo "FAIL overlay-renames-zone: the second name is not refused too" >&2
	fails=$((fails + 1))
}

tree overlay-zone-renamed
printf '{"Replace":{"internal/runner/review_original_test.go":"%s"}}\n' "$PWD/internal/runner/gate_test.go" >overlay.json
entry 2 'puts internal/runner/gate_test.go in as internal/runner/review_original_test.go' -- -overlay=overlay.json ./proto/api

tree overlay-zone-by-another-path
printf '{"Replace":{"internal/runner/review_dir/../gate_test.go":""}}\n' >overlay.json
entry 2 'replaces internal/runner/gate_test.go' -- -overlay=overlay.json ./proto/api

# ---- review #144 r1: a file given as a package is a package of its own
tree go-file-argument
printf '//go:build gateReview\n\npackage runner\n\nimport "testing"\n\nfunc TestQuenchFile(t *testing.T) { <-make(chan int) }\n' >internal/runner/quench_file_test.go
entry 2 '^scripts/go-test.sh: internal/runner/quench_file_test.go ends in \.go' -- internal/runner/quench_file_test.go

# ---- review #144 r2: a flag's file read by the check and by the tests is
# read once: a FIFO gives each reader other bytes (here the check an empty
# overlay, the tests one that replaces the zone).
tree overlay-fifo
mkdir _ov
cp internal/runner/gate_test.go _ov/gate_test.go
printf '\n%s\n\nfunc TestReviewRead(t *testing.T) { <-quenchNever }\n' "$never" >>_ov/gate_test.go
doc='{"Replace":{"internal/runner/gate_test.go":"_ov/gate_test.go","internal/runner/review_original_test.go":"internal/runner/gate_test.go"}}'
mkfifo _ov/overlay.json
(printf '{}' >_ov/overlay.json && printf '%s' "$doc" >_ov/overlay.json && printf '%s' "$doc" >_ov/overlay.json) &
writer=$!
entry 2 '_ov/overlay.json is not a regular file' -- -overlay=_ov/overlay.json ./proto/api
kill "$writer" 2>/dev/null || true
wait "$writer" 2>/dev/null || true

tree overlay-names-a-fifo
mkdir _ov
mkfifo _ov/extra.go
printf '{"Replace":{"internal/runner/review_extra_test.go":"_ov/extra.go"}}\n' >_ov/overlay.json
entry 2 'puts _ov/extra.go in as internal/runner/review_extra_test.go: .*is not a regular file' -- -overlay=_ov/overlay.json ./proto/api

tree modfile-fifo
mkfifo alt.mod
entry 2 'alt.mod is not a regular file' -- -modfile=alt.mod ./proto/api

# A FIFO among the build's files: go reads it at every step, the check
# refuses it, in the runner and in a package it imports (review #144 r2).
for pkg in runner proto/adapter; do
	tree "fifo-in-$(echo "$pkg" | tr / -)"
	d=internal/$pkg
	[ -d "$d" ] || d=$pkg
	mkfifo "$d/review_fifo.go"
	(while :; do printf 'package %s\n' "$(basename "$pkg")" >"$d/review_fifo.go"; done) &
	writer=$!
	entry 1 "review_fifo.go \(of [^)]*\) is not a regular file" -- ./proto/api
	kill "$writer" 2>/dev/null || true
	wait "$writer" 2>/dev/null || true
done

# The copies are what go test builds: an overlay's test file runs, the
# modfile's copy builds (controls).
tree control-overlay
mkdir _ov
printf 'package api\n\nimport (\n\t"os"\n\t"testing"\n)\n\nfunc TestReviewOverlay(t *testing.T) {\n\tif err := os.WriteFile(os.Getenv("REVIEW_MARK"), nil, 0o600); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n' >_ov/mark_test.go
printf '{"Replace":{"proto/api/review_mark_test.go":"_ov/mark_test.go"}}\n' >_ov/overlay.json
entry 0 '^gate check: ok, in the build of: go test -overlay=_ov/overlay.json \./proto/api$' REVIEW_MARK="$PWD/mark" -- -overlay=_ov/overlay.json ./proto/api
[ -e mark ] || {
	echo "FAIL control-overlay: the overlay's test did not run" >&2
	fails=$((fails + 1))
}

tree control-modfile
cp go.mod alt.mod
cp go.sum alt.sum
entry 0 '^gate check: ok, in the build of: go test -modfile=alt.mod \./proto/api$' -- -modfile=alt.mod ./proto/api

# ---- review #144 r2: go takes the last of a flag given twice and drops an
# empty one; each is refused before anything is read.
tree flags-once
for a in "-overlay=a.json -overlay=b.json" "-tags=a -tags=b" "-modfile=a.mod -modfile=b.mod"; do
	# shellcheck disable=SC2086
	entry 2 "^scripts/go-test.sh: ${a%%=*} is given twice" -- $a ./proto/api
done
for a in -overlay= -tags= -modfile=; do
	entry 2 "^scripts/go-test.sh: $a has no value" -- "$a" ./proto/api
done

# ---- review #144 r1: cgo, which go vet hands over as cgo's Go files with
# "C" only in the import map. Needs a C compiler (CI has one).
tree cgo
printf 'package runner\n\n// static int quench(void) { return 1; }\nimport "C"\n\nvar _ = C.quench\n' >internal/runner/review_cgo.go
cc=$(go env CC)
if command -v "${cc%% *}" >/dev/null 2>&1; then
	entry 1 'cgo \(import "C"\)' CGO_ENABLED=1 -- ./proto/api
elif [ -n "${CI:-}" ]; then
	echo "FAIL cgo: no C compiler ($(go env CC)) in CI" >&2
	fails=$((fails + 1))
else
	echo "skip cgo: no C compiler ($(go env CC)) here; CI runs it"
fi

tree r3-overlay-adds-a-file
gate_reads
mkdir _ov
printf '//go:build unix\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >_ov/extra.go
printf '{"Replace":{"%s":"%s"}}\n' "$PWD/internal/runner/review_extra_test.go" "$PWD/_ov/extra.go" >_ov/overlay.json
entry 1 "$(read_in '.*/extra\.go')" -- -overlay=_ov/overlay.json ./proto/api

tree r3-modfile
printf '//go:build unix\n\npackage runner\n\nimport humanize "github.com/dustin/go-humanize"\n\nconst quenchDepConst = humanize.IByte\n' >internal/runner/review_dep_test.go
cat >>internal/runner/gate_test.go <<X

func TestReviewRead(t *testing.T) {
	var r any = quenchDepConst
	if rd, ok := r.(io.Reader); ok {
		io.Copy(io.Discard, rd)
	}
}
X
# The real module, with one constant's type changed: IByte, an untyped 1
# there, is of a type with a Read that waits here.
mkdir _alt
cp -R "$(go list -m -f '{{.Dir}}' github.com/dustin/go-humanize)" _alt/humanize
chmod -R u+w _alt/humanize
sed -i -e 's/^\tIByte = 1$/\tIByte Size = 1/' -e 's/^\tKByte = IByte \* 1000$/\tKByte = 1000/' _alt/humanize/bytes.go
printf 'package humanize\n\ntype Size int\n\nvar never = make(chan int)\n\nfunc (Size) Read([]byte) (int, error) { <-never; return 0, nil }\n' >_alt/humanize/size.go
cp go.mod alt.mod
cp go.sum alt.sum
printf '\nreplace github.com/dustin/go-humanize => ./_alt/humanize\n' >>alt.mod
entry 1 'uses quenchDepConst from review_dep_test.go' -- -modfile=alt.mod ./proto/api

# ---- review #137 r2: the plain tag, flags in GOFLAGS, a wait in an initializer
tree r2-plain-tag
gate_reads
printf '//go:build gateReview\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=gateReview ./proto/api

tree r2-goflags-overlay
entry 2 '^scripts/go-test.sh: GOFLAGS is set' GOFLAGS=-overlay=_ov/overlay.json -- ./proto/api

tree r2-goflags-tags
entry 2 '^scripts/go-test.sh: GOFLAGS is set' GOFLAGS=-tags=gateReview -- ./proto/api

tree r2-init-wait
printf '\nvar quenchInit = <-time.After(30 * time.Second)\n' >>internal/runner/gate_test.go
entry 1 'a receive, in a declaration' -- ./proto/api

# ---- review #137 r1: the method of a zone type in another file
tree r1-method-elsewhere
gate_reads
printf '\n%s\n\n%s\n' "$never" "$read_method" >>internal/runner/fake_test.go
entry 1 "$(read_in fake_test.go)" -- ./proto/api

# ---- no "ok", no tests: a build without the zone (here its own build
# constraint) runs nothing; the same files, the zone built, run (rationale
# 3-4, 6 item 7). In one directory: what go vet would keep is keyed by
# the files' paths and bytes (that it keeps nothing of the runner:
# TestNoFactsForTheRunner).
tree zone-not-built
sed -i.orig '1s#^//go:build unix$#//go:build unix \&\& !gateReviewOff#' internal/runner/gate_test.go
rm internal/runner/gate_test.go.orig
grep -q '^//go:build unix && !gateReviewOff$' internal/runner/gate_test.go
entry 1 'did not read internal/runner/gate_test.go in this build' -- -tags=gateReviewOff ./proto/api
label=zone-built
entry 0 '^gate check: ok' -- ./proto/api
# Twice, the same build in the same directory: a check whose "ok" go vet
# kept would say nothing the second time (review #144 r2).
label=zone-built-again
entry 0 '^gate check: ok' -- ./proto/api
label=

# ---- controls: nothing to refuse
tree control-not-built
printf '//go:build unix\n\npackage runner_test\n' >internal/runner/review_ext_test.go
printf 'package runner\n\nvar _ = notOnThisSystem\n' >internal/runner/review_windows_test.go
printf '//go:build gateReview\n\npackage runner\n\nvar _ = notInThisBuild\n' >internal/runner/review_tagged_test.go
entry 0 '^gate check: ok, in the build of: go test \./proto/api$' -- ./proto/api

tree control-tag-unused
entry 0 '^gate check: ok, in the build of: go test -tags=gateReview \./proto/api$' -- -tags=gateReview ./proto/api

tree control-386
printf 'package runner\n\nimport "unsafe"\n\nvar _ [4 - unsafe.Sizeof(uintptr(0))]int\n' >internal/runner/review_size_386_test.go
entry 0 '^gate check: ok' GOARCH=386 -- ./proto/api

# ---- flags it does not take: nothing runs
tree refused
for a in -run=X -toolexec=x -gcflags=-N -ldflags=-s -race -mod=mod -vettool=x -vet=off -exec=x --tags=x; do
	entry 2 "^scripts/go-test.sh: $a is not a flag this takes" -- "$a" ./proto/api
done
entry 2 '^scripts/go-test.sh: -tags is not a flag this takes' -- -tags gateReview ./proto/api
entry 2 '^scripts/go-test.sh: -tags=x comes after a package' -- ./proto/api -tags=x

[ "$fails" = 0 ] || {
	echo "go-test-test: $fails failed" >&2
	exit 1
}
echo "go-test-test: all held"
