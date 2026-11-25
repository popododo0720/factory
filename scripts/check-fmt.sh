#!/bin/sh
# Lists Go files that gofmt would change and fails if there are any, or if
# gofmt cannot read one. docs/design holds copies of design sketches that are
# never built and are kept exactly as written, so it is left out.
set -eu
cd "$(dirname "$0")/.."
out="$(find . \( -path ./.git -o -path ./docs/design \) -prune -o -type f -name '*.go' -print0 | xargs -0 -r gofmt -l)" || {
	echo "gofmt failed" >&2
	exit 1
}
if [ -n "$out" ]; then
	echo "not gofmt-formatted (run gofmt -w on them):"
	echo "$out"
	exit 1
fi
