#!/bin/sh
# The repo's tests, run the one way they are run: CI and AGENTS.md's 확인
# list call this, not go test.
#
#   scripts/go-test.sh [-tags=LIST] [-overlay=FILE] [-modfile=FILE] [PACKAGE...]
#
# It checks the runner's gate zone (internal/runner/gatecheck, a tool of go
# vet) in the build these flags name, then runs go test with the same flags
# (the packages given, or ./...). The flags are written once, here, and
# given to both: the check reads the build the tests then run in, as the go
# command makes it (review #137 r3). A wait the check refuses would hang
# the runner's tests before their own failure says why (r1, r2), so the
# check is first and the tests do not start without its "ok".
#
# What it takes is spelled out, and anything else is refused, before the
# check: for each flag below the go command hands the check what the flag
# changes (the files it picks, their bytes, the export data of what they
# import), and there is a regression that shows it. A flag that changes
# what is compiled where go vet does not see it (-toolexec, -gcflags) is
# not on the list. Flags come as arguments only: with a GOFLAGS set, in the
# environment or with go env -w, nothing runs.
#
# go vet hands the check each file by where its bytes are, not by the name
# the build gives it: an -overlay that replaces the zone, or puts its file
# in under another name, is refused, as is a .go file given as a package
# (go test makes a package of those files) (review #144 r1).
#
# FILE is as the go command reads it from the repo's root: this cd's there.
set -eu
cd "$(dirname "$0")/.."
runner=github.com/popododo0720/factory/internal/runner

refuse() {
	echo "scripts/go-test.sh: $1: ran nothing" >&2
	exit 2
}

nflags=0
packages=0
for a; do
	case "$a" in
	-tags=* | -overlay=* | -modfile=*)
		[ "$packages" = 0 ] || refuse "$a comes after a package"
		nflags=$((nflags + 1))
		;;
	*.go) refuse "$a is a file: go test makes a package of the files it is given, not the one the check reads (review #144 r1)" ;;
	-*) refuse "$a is not a flag this takes (-tags=LIST, -overlay=FILE, -modfile=FILE): the gate check is not known to see what it changes" ;;
	*) packages=$((packages + 1)) ;;
	esac
done
goflags="$(go env GOFLAGS)" || refuse "go env GOFLAGS failed"
[ -z "$goflags" ] || refuse "GOFLAGS is set ($goflags): give the flags to this script, which gives them to the check and to the tests"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/gatecheck" ./internal/runner/gatecheck
# An overlay may not change which bytes are built as the zone: go vet
# hands the check each file by where its bytes are, not by its name in the
# build (review #144 r1).
for a; do
	case "$a" in
	-overlay=*) "$tmp/gatecheck" -overlay "${a#-overlay=}" || refuse "$a" ;;
	esac
done
: >"$tmp/said"

# checked FLAGS-COUNT ARGS...: the gate check, with the first FLAGS-COUNT of
# ARGS (the build flags).
checked() {
	k=$1
	shift
	i=0
	for a; do
		i=$((i + 1))
		[ "$i" -gt "$k" ] || set -- "$@" "$a"
	done
	shift "$i"
	GATECHECK_REPORT="$tmp/said" go vet -vettool="$tmp/gatecheck" "$@" ./internal/runner
}
checked "$nflags" "$@" || {
	echo "scripts/go-test.sh: the gate check refused (above): no test ran" >&2
	exit 1
}
[ "$(cat "$tmp/said")" = "ok $runner" ] || {
	echo "scripts/go-test.sh: the gate check did not read internal/runner/gate_test.go in this build (it is not among the files go builds here: a build constraint, an overlay that replaces it?): no test ran" >&2
	exit 1
}
echo "gate check: ok, in the build of: go test $*"

[ "$packages" != 0 ] || set -- "$@" ./...
rm -rf "$tmp" # exec ends this shell before its EXIT trap (review #144 r1)
trap - EXIT
exec go test -count=1 "$@"
