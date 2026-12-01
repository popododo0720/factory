#!/bin/sh
# Fails if a tracked file names this deployment's home network: its private
# address range or its local domain (the pattern below; this file must not
# spell them out, or it finds itself). Those values live outside the
# repository (Shared stage0-omni rationale 0); examples use RFC 5737
# addresses (192.0.2.x) or .example names. Names match in any case (DNS
# does not tell them apart). The pattern is narrow on purpose:
# 10.x addresses already stand for "another machine" in tests.
set -eu
cd "$(dirname "$0")/.."
found=$(git grep -niIE '192\.168\.|home\.arpa' -- . || [ $? = 1 ]) # 1: no match
if [ -n "$found" ]; then
	printf '%s\n' "$found"
	echo "check-no-env: a home network value is in the repository: move it to the environment's files outside it" >&2
	exit 1
fi
