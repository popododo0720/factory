#!/usr/bin/env bash
# Regression tests for go-test.sh, the one way the repo's tests run: each
# in a copy of this checkout's tracked files with a build that reviews
# found the gate check did not read (review #137 r1-r3), and the
# entry given the flags that make that build. Each must stop before a test
# runs, with the line that says why; the controls must say "gate check: ok"
# and run their tests (./proto/api, small). The refusals of flags it does
# not take, and of files go reads that are not regular files, run nothing.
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
	env TMPDIR="$tmp/$name.tmp" $envs ${wrap:-} scripts/go-test.sh "$@" >"$tmp/$name.out" 2>&1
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

# ---- review #137 r3, #144 r1-r3: -overlay and -modfile are refused, not
# supported. Each round found a build they made that the check read other
# than go built it (a zone replaced or renamed, a file added, a module
# replaced, a FIFO for the overlay, a file it named, or the modfile), and
# nothing here uses them. In any form, and in GOFLAGS.
tree overlay-modfile-refused
for a in -overlay=_ov/overlay.json -modfile=alt.mod -overlay= -modfile= -overlay -modfile; do
	entry 2 "^scripts/go-test.sh: $a: -overlay and -modfile are not taken" -- "$a" ./proto/api
done
entry 2 '^scripts/go-test.sh: -overlay=o.json: -overlay and -modfile are not taken' -- -tags=x -overlay=o.json ./proto/api
for g in -overlay=_ov/overlay.json -modfile=alt.mod -tags=gateReview; do
	label="goflags${g%%=*}"
	entry 2 '^scripts/go-test.sh: GOFLAGS is set' GOFLAGS="$g" -- ./proto/api
done
label=

# ---- review #144 r1: a file given as a package is a package of its own
tree go-file-argument
printf '//go:build gateReview\n\npackage runner\n\nimport "testing"\n\nfunc TestQuenchFile(t *testing.T) { <-make(chan int) }\n' >internal/runner/quench_file_test.go
entry 2 '^scripts/go-test.sh: internal/runner/quench_file_test.go ends in \.go' -- internal/runner/quench_file_test.go

# ---- review #144 r2, r3: anything that is neither a regular file nor a
# directory, whatever its name, is refused before any go command: go reads a FIFO at every step and each
# read may be given other bytes, and a FIFO with no writer held go's first
# read (r3: the check, which looked later, never ran). In the runner and
# in a package it imports, with a writer; with none (bounded: a wait
# would be the failure); a link; a .s FIFO; a FIFO of any name (an embed
# can read any name).
for pkg in runner proto/adapter; do
	tree "fifo-in-$(echo "$pkg" | tr / -)"
	d=internal/$pkg
	[ -d "$d" ] || d=$pkg
	mkfifo "$d/review_fifo.go"
	(while :; do printf 'package %s\n' "$(basename "$pkg")" >"$d/review_fifo.go"; done) &
	writer=$!
	entry 2 "neither a regular file nor a directory: \./$d/review_fifo\.go" -- ./proto/api
	kill "$writer" 2>/dev/null || true
	wait "$writer" 2>/dev/null || true
done
tree fifo-no-writer
mkfifo internal/runner/quench_fifo.go
if command -v timeout >/dev/null 2>&1; then
	wrap="timeout 60" entry 2 'neither a regular file nor a directory: \./internal/runner/quench_fifo\.go' -- ./proto/api
elif [ -n "${CI:-}" ]; then
	echo "FAIL fifo-no-writer: no timeout in CI" >&2
	fails=$((fails + 1))
else
	echo "skip fifo-no-writer: no timeout here to bound it; CI runs it"
fi
tree link-go
ln -s ../../go.mod internal/runner/review_link.go
entry 2 'neither a regular file nor a directory: \./internal/runner/review_link\.go' -- ./proto/api
tree fifo-asm
mkfifo internal/runner/review_fifo.s
entry 2 'neither a regular file nor a directory: \./internal/runner/review_fifo\.s' -- ./proto/api
tree fifo-any-name
mkfifo docs/review.fifo
entry 2 'neither a regular file nor a directory: \./docs/review\.fifo' -- ./proto/api

# ---- review #144 r3: a TERM or an INT to the entry reaches the test it
# runs, which ends: go does not pass a TERM on to the test binary, which
# went on to its end and printed ok. The entry's exit is go test's (143
# for TERM; go catches INT, stops the test, and exits 1), and nothing it
# started is left running.
for sw in TERM:143 INT:1; do
	sig=${sw%:*} want=${sw#*:}
	tree "signal-$sig"
	printf 'package api\n\nimport (\n\t"os"\n\t"strconv"\n\t"testing"\n\t"time"\n)\n\nfunc TestReviewSignal(t *testing.T) {\n\tos.WriteFile(os.Getenv("REVIEW_MARK")+".pid", []byte(strconv.Itoa(os.Getpid())), 0o600)\n\ttime.Sleep(60 * time.Second)\n\tos.WriteFile(os.Getenv("REVIEW_MARK")+".end", nil, 0o600)\n}\n' >proto/api/review_signal_test.go
	mkdir "$tmp/signal.tmp"
	# Started as a job (set -m): a script's other & commands start with
	# INT ignored, and a signal ignored on entry cannot be trapped. A
	# terminal's ^C or CI's cancel reaches the entry so.
	set -m
	TMPDIR="$tmp/signal.tmp" REVIEW_MARK="$PWD/mark" scripts/go-test.sh ./proto/api >"$tmp/signal.out" 2>&1 &
	entry_pid=$!
	set +m
	for _ in $(seq 1200); do [ -s mark.pid ] && break; sleep 0.1; done
	why=
	if [ -s mark.pid ]; then
		kill "-$sig" "$entry_pid"
		got=0
		wait "$entry_pid" || got=$?
		[ "$got" = "$want" ] || why="exit $got, want $want"
		! kill -0 "$(cat mark.pid)" 2>/dev/null || why="${why:+$why; }the test binary still runs"
		[ ! -e mark.end ] || why="${why:+$why; }the test went on to its end"
		left=$(ps -eo args | grep -F -e "$tmp/signal.tmp" -e "$PWD" | grep -v grep | grep -c . || :)
		[ "$left" = 0 ] || why="${why:+$why; }$left processes left"
		[ -z "$(ls -A "$tmp/signal.tmp")" ] || why="${why:+$why; }left in its TMPDIR"
	else
		why="the test never started"
		kill -KILL "$entry_pid" 2>/dev/null || true
	fi
	if [ -n "$why" ]; then
		echo "FAIL signal-$sig: $why" >&2
		sed 's/^/     | /' "$tmp/signal.out" | head -n 20 >&2
		fails=$((fails + 1))
	else
		echo "ok   signal-$sig"
	fi
	rm -rf "$tmp/signal.tmp"
done

# ---- review #144 r2: go takes the last of a flag given twice and drops an
# empty one; each is refused before anything is read.
tree flags-once
entry 2 "^scripts/go-test.sh: -tags is given twice" -- -tags=a -tags=b ./proto/api
entry 2 "^scripts/go-test.sh: -tags= has no value" -- -tags= ./proto/api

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

# ---- review #137 r2: the plain tag, flags in GOFLAGS, a wait in an initializer
tree r2-plain-tag
gate_reads
printf '//go:build gateReview\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=gateReview ./proto/api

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
