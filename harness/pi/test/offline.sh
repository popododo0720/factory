#!/bin/sh
# Offline conformance run: the real adapter and real pi against a scripted
# OpenAI-compatible endpoint (test/fake-llm.mjs). No login, no network.
#   harness/pi/test/offline.sh [path to factory binary]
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
cat > "$tmp/agent/models.json" <<JSON
{"providers": {"fake": {"baseUrl": "http://127.0.0.1:$port/v1", "api": "openai-completions", "apiKey": "fake",
  "models": [{"id": "fake-a"}, {"id": "fake-b"}]}}}
JSON

PI_CODING_AGENT_DIR="$tmp/agent" "$factory" adapter-test -model-a fake/fake-a -model-b fake/fake-b ${V:+-v} -- "$here/adapter"
