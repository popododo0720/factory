#!/usr/bin/env bash
# The repo's tests, run the one way they are run: CI and AGENTS.md's 확인
# list call this, not go test.
#
#   scripts/go-test.sh [-tags=LIST] [PACKAGE...]
#
# It checks the runner's gate zone (internal/runner/gatecheck, a tool of go
# vet) in the build -tags names, then runs go test with the same flag (the
# packages given, or ./...). The flag is written once, here, and given to
# both: the check reads the build the tests then run in, as the go command
# makes it (review #137 r3). A wait the check refuses would hang the
# runner's tests before their own failure says why (r1, r2), so the check
# is first and the tests do not start without its "ok".
#
# It takes -tags= and packages, and refuses everything else before any go
# command runs: -overlay and -modfile too, in GOFLAGS as well. go vet hands
# a tool each file by where its bytes are, so an overlay could build one
# file as the zone and have the check read another, and a FIFO the overlay
# or the modfile named could give the check and the tests other bytes
# (review #144 r1-r3). Nothing here uses either flag, so they are refused,
# not supported. -tags comes at most once, with a value: go takes the last
# of a flag given twice and drops an empty one, which the check would not
# read as go does (r2). An argument that ends in .go is refused (go test
# makes a package of the files given, not the one the check reads; a
# directory so named too, r1).
#
# Anything in the tree that is neither a regular file nor a directory, of
# any name (a FIFO, a link, a socket, a device), is refused before go runs
# (below).
#
# go test runs in its own process group, and a TERM or INT sent to this
# script goes to that group while go test runs, and the script ends when
# go test has, with its status: go does not pass a TERM on to the test
# binary it runs, which went on to its end (review #144 r3), so a bare exec
# would leave the test running. bash, not sh: dash makes no process group
# with no terminal ("can't access tty; job control turned off"). The
# temporary files are gone before go test starts.
set -eu
cd "$(dirname "$0")/.."
runner=github.com/popododo0720/factory/internal/runner

refuse() {
	echo "scripts/go-test.sh: $1: ran nothing" >&2
	exit 2
}

tags=0
packages=0
for a; do
	case "$a" in
	-tags=*)
		[ "$packages" = 0 ] || refuse "$a comes after a package"
		[ -n "${a#-tags=}" ] || refuse "$a has no value: go would drop it"
		[ "$tags" = 0 ] || refuse "-tags is given twice: go would take the last"
		tags=1
		;;
	-overlay=* | -overlay | -modfile=* | -modfile) refuse "$a: -overlay and -modfile are not taken (the check would not read what go builds; review #144)" ;;
	*.go) refuse "$a ends in .go: go test makes a package of the files it is given, not the one the check reads (review #144 r1)" ;;
	-*) refuse "$a is not a flag this takes (-tags=LIST): the gate check is not known to see what it changes" ;;
	*) packages=$((packages + 1)) ;;
	esac
done
# Before any go command: anything in the tree, whatever its name, that is
# neither a regular file nor a directory (a FIFO, a link, a socket, a
# device). go reads more than its sources (//go:embed takes any name), a
# FIFO with no writer held go's first read, and each read of one may be
# given other bytes (review #144 r2, r3).
odd="$(find . -path ./.git -prune -o ! -type d ! -type f -print)" || refuse "the tree could not be read through"
[ -z "$odd" ] || refuse "neither a regular file nor a directory: $(echo "$odd" | head -n 5 | tr '\n' ' ')"
goflags="$(go env GOFLAGS)" || refuse "go env GOFLAGS failed"
[ -z "$goflags" ] || refuse "GOFLAGS is set ($goflags): give -tags to this script, which gives it to the check and to the tests"

shown="$*"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
go build -o "$tmp/gatecheck" ./internal/runner/gatecheck
: >"$tmp/said"
flag=()
[ "$tags" = 0 ] || flag=("$1")
GATECHECK_REPORT="$tmp/said" go vet -vettool="$tmp/gatecheck" ${flag[@]+"${flag[@]}"} ./internal/runner || {
	echo "scripts/go-test.sh: the gate check refused (above): no test ran" >&2
	exit 1
}
[ "$(cat "$tmp/said")" = "ok $runner" ] || {
	echo "scripts/go-test.sh: the gate check did not read internal/runner/gate_test.go in this build (it is not among the files go builds here: a build constraint?): no test ran" >&2
	exit 1
}
echo "gate check: ok, in the build of: go test $shown"
rm -rf "$tmp"
trap - EXIT

[ "$packages" != 0 ] || set -- "$@" ./...
# A TERM or INT goes to go test's group only while bash has go test as
# running (pass): once go test has ended it may be reaped, and its group's
# number may then be another's. Nothing is sent to that number after that
# (Forge, F2d2b1: P1's rule).
running() { [ -n "$pid" ] && case " $(jobs -rp | tr '\n' ' ') " in *" $pid "*) ;; *) false ;; esac; }
pass() { got=$1; if running; then kill "-$1" -- "-$pid" 2>/dev/null || :; fi; }
pid= got=
trap 'pass TERM' TERM
trap 'pass INT' INT
set -m
go test -count=1 "$@" &
pid=$!
set +m
[ -z "$got" ] || pass "$got" # came before pid was known
# A trapped signal cuts a wait short; go test may still be running.
while running; do wait "$pid" || :; done
# go test's own status (bash keeps it for the pid it waited on).
rc=0
wait "$pid" || rc=$?
exit "$rc"
