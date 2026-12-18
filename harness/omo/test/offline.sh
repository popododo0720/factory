#!/bin/sh
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
factory=${1:-factory}
"$factory" adapter-test \
  -model-a openai/gpt-5 \
  -model-b anthropic/claude-sonnet-4-5 \
  -env "OPENCODE_BIN=$here/test/fake-opencode.mjs" \
  ${V:+-v} -- "$here/adapter"
"$factory" adapter-test \
  -model-a gemini-3-pro \
  -model-b gemini-3-flash \
  -env "AGY_BIN=$here/test/fake-agy.mjs" \
  ${V:+-v} -- "$here/adapter-agy"
