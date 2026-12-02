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
# in under another name, is refused, as is an argument that ends in .go (go
# test makes a package of the files given; a directory so named is refused
# too) (review #144 r1).
#
# The files a flag names (the overlay and the files it names, the modfile
# and its .sum) are read once, each a regular file, into a copy that go
# vet and go test are both given: a FIFO gave the check one overlay and
# the tests another (review #144 r2). Each flag comes at most once, with a
# value: go takes the last of a flag given twice and drops an empty one,
# which the check would not have read as go does (r2).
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
seen=
for a; do
	case "$a" in
	-tags=* | -overlay=* | -modfile=*)
		[ "$packages" = 0 ] || refuse "$a comes after a package"
		[ -n "${a#*=}" ] || refuse "$a has no value: go would drop it"
		case " $seen " in *" ${a%%=*} "*) refuse "${a%%=*} is given twice: go would take the last" ;; esac
		seen="$seen ${a%%=*}"
		nflags=$((nflags + 1))
		;;
	*.go) refuse "$a ends in .go: go test makes a package of the files it is given, not the one the check reads (review #144 r1)" ;;
	-*) refuse "$a is not a flag this takes (-tags=LIST, -overlay=FILE, -modfile=FILE): the gate check is not known to see what it changes" ;;
	*) packages=$((packages + 1)) ;;
	esac
done
goflags="$(go env GOFLAGS)" || refuse "go env GOFLAGS failed"
[ -z "$goflags" ] || refuse "GOFLAGS is set ($goflags): give the flags to this script, which gives them to the check and to the tests"

shown="$*"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
go build -o "$tmp/gatecheck" ./internal/runner/gatecheck
# The flags' files, read once into copies; the arguments from here on name
# the copies. An overlay may not change which bytes are built as the zone:
# go vet hands the check each file by where its bytes are, not by its name
# in the build (review #144 r1).
n=$#
for a; do
	case "$a" in
	-overlay=* | -modfile=*)
		mkdir "$tmp/${a%%=*}"
		"$tmp/gatecheck" "${a%%=*}" "${a#*=}" "$tmp/${a%%=*}" || refuse "$a"
		case "$a" in
		-overlay=*) a="-overlay=$tmp/-overlay/overlay.json" ;;
		*) a="-modfile=$tmp/-modfile/go.mod" ;;
		esac
		;;
	esac
	set -- "$@" "$a"
done
shift "$n"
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
echo "gate check: ok, in the build of: go test $shown"

# Not exec: the copies the flags name live in $tmp until the tests end,
# and the EXIT trap removes them (review #144 r1: an exec left them).
[ "$packages" != 0 ] || set -- "$@" ./...
go test -count=1 "$@"
