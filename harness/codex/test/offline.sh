#!/bin/sh
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
factory=${1:-factory}
"$factory" adapter-test \
  -model-a gpt-5.3-codex \
  -model-b gpt-5.4 \
  -env "CODEX_BIN=$here/test/fake-codex.mjs" \
  ${V:+-v} -- "$here/adapter"
