#!/bin/sh
# Regression tests for check-fmt.sh, each in a throwaway copy of scripts/.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'chmod -R u+rwx "$tmp"; rm -rf "$tmp"' EXIT

# expect <want exit> <name> <setup...>: fresh tree with a space in its path
expect() {
	want=$1 name=$2
	shift 2
	root="$tmp/$name tree"
	mkdir -p "$root/scripts" "$root/docs/design"
	cp "$here/check-fmt.sh" "$root/scripts/"
	printf 'package design\nfunc  Unformatted(){}\n' >"$root/docs/design/sketch.go"
	(cd "$root" && "$@")
	set +e
	"$root/scripts/check-fmt.sh" >/dev/null 2>&1
	got=$?
	set -e
	if [ "$got" -ne "$want" ]; then
		echo "FAIL $name: exit $got, want $want" >&2
		exit 1
	fi
	echo "ok   $name"
}

expect 0 clean sh -c 'printf "package a\n" >a.go'
expect 1 unformatted sh -c 'printf "package a\nfunc  F(){}\n" >a.go'
expect 1 windows-only sh -c 'mkdir w && printf "package w\nfunc  F(){}\n" >w/w_windows.go'
expect 1 syntax-error sh -c 'printf "package a\nfunc {\n" >a.go'
if [ "$(id -u)" -ne 0 ]; then # root reads everything
	expect 1 unreadable-dir sh -c 'mkdir locked && printf "package l\nfunc  F(){}\n" >locked/l.go && chmod 000 locked'
fi
