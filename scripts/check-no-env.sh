#!/bin/sh
# Fails if a tracked file names this deployment's home network: its address
# range (192.168.) or its local domain (home.arpa). Those values live outside
# the repository (Shared stage0-omni rationale 0); examples use RFC 5737
# addresses (192.0.2.x) or .example names. The pattern is narrow on purpose:
# 10.x addresses already stand for "another machine" in tests.
set -eu
cd "$(dirname "$0")/.."
found=$(git grep -nIE '192\.168\.|home\.arpa' -- . || [ $? = 1 ]) # 1: no match
if [ -n "$found" ]; then
	printf '%s\n' "$found"
	echo "check-no-env: a home network value is in the repository: move it to the environment's files outside it" >&2
	exit 1
fi
