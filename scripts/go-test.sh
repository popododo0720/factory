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
# The tests run below internal/fvrun, which ends them and everything they
# started when this script ends: a HUP, INT, QUIT or TERM sent to it ends
# them all, empties its TMPDIR, and exits 130; GO_TEST_MAX seconds (3600)
# after the tests start, the same with 124. go does not pass a TERM on to
# the test binary it runs (review #144 r3), and bash's kill, jobs and wait
# could not end go test's group safely: a number bash had reaped, a job
# stopped, go's work directory left (#153 r1). So this script signals
# nothing and never becomes another program (an exec lost a signal that
# came during it). Linux only (fvrun): elsewhere it ends with 2. The
# tests' standard input is /dev/null; descriptors 7 and 8 are this
# script's.
set -eu
# A relative TMPDIR is the caller's: made absolute before the move to the
# root, as go vet runs the tool elsewhere again (review #153 r1). CDPATH
# would send the cd to another scripts/ (r1).
case ${TMPDIR:-} in "" | /*) ;; *) export TMPDIR="$PWD/$TMPDIR" ;; esac
unset CDPATH
cd -- "$(dirname -- "$0")/.."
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
# One directory of this run's own: the check's tool and what it says,
# fvrun, the pipe that tells the tests to stop, and t/, the TMPDIR of
# every go command here and of the tests (go's work directories,
# t.TempDir).
#
# leave is the one way out, whichever way that is (the end, a refusal, a
# signal): tell the lines below fvrun to stop (close 8), wait for fvrun
# (it returns when the kernel says nothing of the tests is left), and only
# then remove the directory. Any number of times is the same, and a
# signal's trap calls it itself before it exits: a signal that comes while
# leave runs (a second one, or one at this script's last line) starts it
# again from the top, and that one goes to its end. With only "exit 130"
# there, the exit ended bash inside the EXIT trap, the rest of leave not
# done. The traps stand before the directory is made (a TERM between the
# two left it).
tmp=
leave() {
	exec 8>&-
	wait || :
	[ -z "$tmp" ] || { chmod -R u+rwX "$tmp" 2>/dev/null || :; rm -rf "$tmp"; }
}
trap leave EXIT
trap 'leave; exit 130' HUP INT QUIT TERM
tmp="$(mktemp -d)"
# Every go command here (the builds, the check's go vet, go test) and the
# tests have t/ as TMPDIR and GOTMPDIR: go leaves its work directory when
# a signal ends it, and the check's go vet did in the caller's TMPDIR
# (review #153 r2).
mkdir "$tmp/t"
export TMPDIR="$tmp/t" GOTMPDIR="$tmp/t"
go build -o "$tmp/gatecheck" ./internal/runner/gatecheck
go build -o "$tmp/fvrun" ./internal/fvrun || {
	echo "scripts/go-test.sh: internal/fvrun did not build (it is Linux's only): no test ran" >&2
	exit 2
}
# The tests' verdict comes back through this fvrun, and fvrun's own tests
# are among them: a fvrun that turned a failure into 0 would pass its own
# tests here. So first: a status goes through it unchanged.
got=0
"$tmp/fvrun" -max 60 -- bash -c 'exit 7' || got=$?
[ "$got" = 7 ] || {
	echo "scripts/go-test.sh: this tree's fvrun does not pass a status through (exit 7 came back as $got): no test ran" >&2
	exit 2
}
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

[ "$packages" != 0 ] || set -- "$@" ./...
# The tests, below fvrun (internal/fvrun), which is the only one that
# signals anything: it ends go test and everything the tests started,
# stopped or not, wherever they went, and returns when nothing of them is
# left. This script sends no signal, reads no number from bash's table of
# jobs, and never becomes another program (review #153 r1; an exec of fvrun
# lost a signal that came during the exec: Shared go-test-fvrun 4).
#
# A signal to this script is its trap: exit 130, through leave. What tells
# fvrun's side is the pipe: this script holds its only writing end (8), and
# the lines below fvrun wait for go test and for the end of that pipe,
# whichever is first, and then leave; fvrun ends what is left when they do.
# So the tests end when this script closes 8, and also when it is KILLed.
# GO_TEST_MAX seconds (3600) from fvrun's start: 124.
#
# The tests' standard input is /dev/null, as go test gives it to the tests
# of a package it was given by name.
#
# The line that reads the pipe never ends with 0, whatever ended it: the
# status of the lines below is go test's or it is not 0.
mkfifo "$tmp/stop"
exec 8<>"$tmp/stop" 7<"$tmp/stop"
rm "$tmp/stop" # held open, and from here without a name: nobody else can open a writing end
"$tmp/fvrun" -max "${GO_TEST_MAX:-3600}" -- bash -c '
t=$1
shift
TMPDIR=$t GOTMPDIR=$t go test -count=1 "$@" 7<&- &
{ read -r -u 7 _; exit 130; } &
wait -n
exit' go-test "$tmp/t" "$@" 8>&- &
rc=0
wait "$!" || rc=$?
exit "$rc"
