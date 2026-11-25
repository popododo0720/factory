#!/bin/sh
# Lists Go files that gofmt would change and fails if there are any, or if
# the file search or gofmt fails. docs/design holds copies of design sketches
# that are never built and are kept exactly as written, so it is left out.
set -eu
cd "$(dirname "$0")/.."
list="$(mktemp)"
trap 'rm -f "$list"' EXIT
# The search and gofmt run apart: in a pipe, a failed find would be lost.
find . \( -path ./.git -o -path ./docs/design \) -prune -o -type f -name '*.go' -print0 >"$list" || {
	echo "find failed: some Go files could not be listed (see above)" >&2
	exit 1
}
out="$(xargs -0 -r gofmt -l <"$list")" || {
	echo "gofmt failed" >&2
	exit 1
}
if [ -n "$out" ]; then
	echo "not gofmt-formatted (run gofmt -w on them):"
	echo "$out"
	exit 1
fi
