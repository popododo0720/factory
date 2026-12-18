#!/bin/sh
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
factory=${1:-factory}
tmp=$(mktemp -d)
trap 'kill $llm 2>/dev/null || true; rm -rf "$tmp"' EXIT

node "$here/test/fake-llm.mjs" > "$tmp/port" &
llm=$!
while [ ! -s "$tmp/port" ]; do sleep 0.1; done
port=$(cat "$tmp/port")

mkdir -p "$tmp/agent"
PI_CODING_AGENT_DIR="$tmp/agent" "$factory" adapter-test \
  -model-a p150a/fake-a \
  -model-b p150a/fake-b \
  -env "PI_OPENAI_BASE_URL=http://127.0.0.1:$port/v1" \
  -env "PI_OPENAI_PROVIDER=p150a" \
  -env "PI_OPENAI_MODELS=fake-a,fake-b" \
  ${V:+-v} -- "$here/adapter"
