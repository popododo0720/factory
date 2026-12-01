#!/usr/bin/env bash
# image-test.sh IMAGE: run the factoryd image the way the chart and an
# operator do, and fail unless it works.
#
#   - runs as 65532, and has no shell (`sh` cannot start in it)
#   - `serve` with the chart's flags opens the api and the runner port;
#     the api answers 401 without a token
#   - `factoryd pair` through `docker exec` (no shell, as `kubectl exec`)
#     prints a code and a link on --public-url, and that code pairs a device
#     whose token reads GET /api/v1/devices
#
# Needs docker, curl and jq. The pairing code and the token never go on a
# command line or into the output.
set -euo pipefail

image=${1:?usage: image-test.sh IMAGE}
# A made-up address (RFC 2606): this repository holds no deployment's values.
public=http://factory.example:30080
name=factoryd-image-test-$$
tmp=$(mktemp -d)
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
fail() { echo "image-test: FAIL: $*" >&2; docker logs "$name" >&2 2>&1 || true; exit 1; }
ok() { echo "image-test: ok: $*"; }

user=$(docker image inspect -f '{{.Config.User}}' "$image")
[ "$user" = 65532:65532 ] || fail "image user is '$user', want 65532:65532"
ok "user $user"
if docker run --rm --entrypoint sh "$image" -c true >/dev/null 2>&1; then
	fail "a shell runs in the image"
fi
ok "no shell"

# The chart's config.json and flags (charts/factory: config-configmap,
# server-statefulset). The container user must be able to read the file.
mkdir "$tmp/config"
printf '%s\n' '{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":8,"sleepAfterIdle":"10m"}}' >"$tmp/config/config.json"
chmod 755 "$tmp/config" && chmod 644 "$tmp/config/config.json"

docker run -d --name "$name" \
	-v "$tmp/config:/etc/factory:ro" \
	-p 127.0.0.1::8080 -p 127.0.0.1::8081 \
	"$image" serve \
	--db=/data/factory.db --blob-dir=/data/blobs \
	--api-addr=:8080 --runner-addr=:8081 \
	--config=/etc/factory/config.json --public-url="$public" >/dev/null

for _ in $(seq 50); do
	logs=$(docker logs "$name" 2>&1)
	if grep -q 'factoryd: api on' <<<"$logs" && grep -q 'factoryd: runner port on' <<<"$logs"; then break; fi
	[ "$(docker inspect -f '{{.State.Running}}' "$name")" = true ] || fail "serve exited"
	sleep 0.2
done
grep -q 'factoryd: runner port on' <<<"$logs" || fail "serve did not open both ports in 10s"
ok "serve: $(grep -E 'factoryd: (api|runner port) on' <<<"$logs" | tr '\n' ' ')"

api=$(docker port "$name" 8080/tcp | head -1)
runner=$(docker port "$name" 8081/tcp | head -1)
code=$(curl -s -o /dev/null -w '%{http_code}' "http://$api/api/v1/agents")
[ "$code" = 401 ] || fail "GET /api/v1/agents without a token: $code, want 401"
ok "api $api: GET /api/v1/agents without a token is 401"
(exec 3<>"/dev/tcp/${runner%:*}/${runner##*:}") || fail "runner port $runner does not accept"
ok "runner port $runner accepts"

# Fixed failure messages: the output holds a pairing code.
docker exec "$name" factoryd pair --db=/data/factory.db --public-url="$public" >"$tmp/pair" 2>/dev/null ||
	fail "factoryd pair through docker exec failed (output not shown: it may hold a code)"
pcode=$(sed -n 's/^code: *//p' "$tmp/pair")
[[ $pcode =~ ^[0-9A-Z]{4}-[0-9A-Z]{4}$ ]] || fail "pair printed no code"
plink=$(sed -n 's/^link: *//p' "$tmp/pair")
[ "$plink" = "$public/#pair=$pcode" ] || fail "pair's link is not $public/#pair=<the printed code>"
ok "factoryd pair through docker exec printed a code and the link $public/#pair=<that code>"

printf '%s' "$pcode" | jq -Rc '{code: ., name: "image-test"}' >"$tmp/body"
status=$(curl -s -o "$tmp/paired" -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @"$tmp/body" "http://$api/api/v1/pair")
[ "$status" = 201 ] || fail "POST /api/v1/pair: $status, want 201"
jq -r '"Authorization: Bearer " + .token' "$tmp/paired" >"$tmp/auth"
status=$(curl -s -o /dev/null -w '%{http_code}' -H @"$tmp/auth" "http://$api/api/v1/devices")
[ "$status" = 200 ] || fail "GET /api/v1/devices with the paired token: $status, want 200"
ok "the code paired a device and its token reads GET /api/v1/devices"

docker exec "$name" factoryd help >/dev/null || fail "factoryd is not on PATH for exec"
echo "image-test: PASS $image"
