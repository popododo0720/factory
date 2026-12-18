#!/bin/sh
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
factory=${1:-factory}
"$factory" adapter-test \
  -model-a claude-sonnet-4-5 \
  -model-b claude-opus-4-6 \
  -env "CLAUDE_BIN=$here/test/fake-claude.mjs" \
  ${V:+-v} -- "$here/adapter"
