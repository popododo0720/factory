#!/bin/sh
# Regression tests for check-no-env.sh, each in a throwaway git repository
# holding the script and one tracked file (review #84 r2: the script once
# matched its own comment, which only a tracked copy shows).
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# expect <want exit> <name> <file content>
expect() {
	want=$1 name=$2
	root="$tmp/$name"
	mkdir -p "$root/scripts"
	cp "$here/check-no-env.sh" "$root/scripts/"
	printf '%s\n' "$3" >"$root/values.yaml"
	git -C "$root" init -q
	git -C "$root" add -A
	set +e
	"$root/scripts/check-no-env.sh" >/dev/null 2>&1
	got=$?
	set -e
	if [ "$got" -ne "$want" ]; then
		echo "FAIL $name: exit $got, want $want" >&2
		exit 1
	fi
	echo "ok   $name"
}

a=192 b=168 d=home
expect 0 examples "api: http://192.0.2.10:30999, other: 10.0.0.5, host: factory.example.com"
expect 1 address "node: $a.$b.1.20"
expect 1 domain "dns: omni.$d.arpa"
expect 1 domain-upper "dns: omni.$(echo $d | tr a-z A-Z).arpa"
