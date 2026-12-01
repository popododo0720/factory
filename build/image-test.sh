#!/usr/bin/env bash
# image-test.sh IMAGE [RUNNER_IMAGE HARNESS_IMAGE FACTORY_CLI]: run the
# factoryd image the way the chart and an operator do, and fail unless it
# works. With the stage 3 images (build/runner.Dockerfile,
# build/fakeadapter.Dockerfile) and a factory CLI binary, also run an agent
# pod made of them, as compute.BuildPod makes it (build/podspec), against
# that server:
#
#   - each image runs as 65532, has no shell, and its programs (every ELF
#     file, whatever its mode or links) are only its own Go mains (the
#     runner and build/cp; the adapter)
#   - `factory adapter-test` passes against the adapter inside its image
#   - the init container's command, run in the runner image on an empty
#     directory, leaves exactly the runner there, executable
#   - the harness container's command, environment, mounts and working
#     directory, run in the harness image with that directory, connect to
#     the server and run a turn to completed, whose blob the server holds
#     with the adapter's bytes: the stream is followed until the server
#     closes it, no clock
#
#   - runs as 65532, and has no shell (`sh` cannot start in it)
#   - `serve` with the chart's flags opens the api and the runner port;
#     the api answers 401 without a token
#   - `factoryd pair` through `docker exec` (no shell, as `kubectl exec`)
#     prints a code and a link on --public-url, and that code pairs a device
#     whose token reads GET /api/v1/devices
#
# Needs docker, curl and jq; with the stage 3 images also go and python3.
# The pairing code and the token never go on a
# command line or into the output.
set -euo pipefail

image=${1:?usage: image-test.sh IMAGE [RUNNER_IMAGE HARNESS_IMAGE FACTORY_CLI]}
runner_image=${2:-} harness_image=${3:-} cli=${4:-}
if [ -n "$runner_image" ] && { [ -z "$harness_image" ] || [ -z "$cli" ]; }; then
	echo "usage: image-test.sh IMAGE [RUNNER_IMAGE HARNESS_IMAGE FACTORY_CLI]" >&2
	exit 2
fi
here=$(cd "$(dirname "$0")" && pwd)
# A made-up address (RFC 2606): this repository holds no deployment's values.
public=http://factory.example:30080
name=factoryd-image-test-$$
agent=$name-agent
net=$name-net
tmp=$(mktemp -d)
# The pod's directories hold files the container user (65532) made, which
# this user cannot remove: a container of a pinned busybox removes them, as
# root.
busybox=busybox:1.37.0-musl@sha256:f6a95d611e0a8780fabdb2aec43e31275b2720dfefa3e41b16835bfc42454478
cleanup() {
	docker rm -f "$name" "$agent" >/dev/null 2>&1 || true
	docker network rm "$net" >/dev/null 2>&1 || true
	if [ -d "$tmp/pod" ]; then
		docker run --rm --user 0 --network none -v "$tmp:/t" "$busybox" rm -rf /t/pod >/dev/null 2>&1 || true
	fi
	rm -rf "$tmp"
}
trap cleanup EXIT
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
if [ -z "$runner_image" ]; then
	echo "image-test: PASS $image"
	exit 0
fi

# --- stage 3: the runner and harness images, as an agent pod --------------

# programs IMAGE: every ELF file in the image's file system, whatever its
# mode (a bit for the group alone runs it too) and under each of its names
# (a hard link is listed by its own name), with the Go main it was built
# from, or "not-go". A multi-call binary (busybox) is not-go, whatever it is
# named. The archive is read as tar members, not as text.
programs() {
	local c d
	c=$(docker create "$1") || fail "docker create $1"
	d=$(mktemp -d "$tmp/x.XXXX")
	docker export "$c" >"$d/fs.tar" || fail "docker export $1"
	docker rm "$c" >/dev/null
	python3 -I - "$d/fs.tar" "$d" <<-'PY' | while IFS=$'\t' read -r path file; do
		import sys, tarfile
		with tarfile.open(sys.argv[1]) as t:
		    for n, m in enumerate(t.getmembers()):
		        if not (m.isreg() or m.islnk()):
		            continue
		        data = t.extractfile(m).read()
		        if data[:4] != b"\x7fELF":
		            continue
		        out = f"{sys.argv[2]}/elf{n}"
		        open(out, "wb").write(data)
		        print(f"/{m.name.removeprefix('./')}\t{out}")
	PY
		echo "$path $(go version -m "$file" 2>/dev/null | awk '$1 == "path" {print $2}' | grep . || echo not-go)"
	done | sort
	[ "${PIPESTATUS[0]}" = 0 ] || fail "reading $1's file system"
	rm -rf "$d"
}
for img in "$runner_image" "$harness_image"; do
	user=$(docker image inspect -f '{{.Config.User}}' "$img")
	[ "$user" = 65532:65532 ] || fail "$img: user is '$user', want 65532:65532"
	if docker run --rm --network none --entrypoint sh "$img" -c true >/dev/null 2>&1; then
		fail "$img: a shell runs in the image"
	fi
done
mod=github.com/popododo0720/factory
got=$(programs "$runner_image" | tr '\n' ';')
[ "$got" = "/factory-runner $mod/cmd/factory-runner;/usr/bin/cp $mod/build/cp;" ] ||
	fail "$runner_image: programs are '$got', want the runner and build/cp only"
ok "runner image: user 65532, no shell, programs: $got"
got=$(programs "$harness_image" | tr '\n' ';')
[ "$got" = "/usr/local/bin/fakeadapter $mod/proto/adapter/fakeadapter;" ] ||
	fail "$harness_image: programs are '$got', want the adapter only"
ok "harness image: user 65532, no shell, programs: $got"

# The adapter command is the harness image's entrypoint; the config names
# the same command (compute.Harness.Adapter).
# Arrays pass through NUL-separated, an argument each, as exec gets them.
adapter=$(docker image inspect -f '{{json .Config.Entrypoint}}' "$harness_image")
mapfile -t -d '' adaptercmd < <(jq -j '.[] | ., "\u0000"' <<<"$adapter")
cp "$cli" "$tmp/factory" && chmod 755 "$tmp/factory"
docker run --rm --network none -v "$tmp/factory:/opt/factory:ro" --entrypoint /opt/factory "$harness_image" \
	adapter-test -- "${adaptercmd[@]}" >"$tmp/conformance" 2>&1 ||
	{ cat "$tmp/conformance" >&2; fail "factory adapter-test failed against the adapter in $harness_image"; }
ok "$(tail -1 "$tmp/conformance")"

# An agent and a pod run, as the server's control loop will make them.
docker network create "$net" >/dev/null
docker network connect --alias factoryd "$net" "$name"
status=$(curl -s -o "$tmp/agent" -w '%{http_code}' -H @"$tmp/auth" -H 'Content-Type: application/json' \
	--data-binary '{"name":"image-test","harness":"pi","model":"m1","instructions":"be brief","lifetime":{"type":"standing","pod":"on_demand"}}' \
	"http://$api/api/v1/agents")
[ "$status" = 201 ] || fail "POST /api/v1/agents: $status, want 201"
ag=$(jq -r .id "$tmp/agent")
# Fixed failure message: the output holds the pod token.
docker exec "$name" factoryd pod-run --db=/data/factory.db --agent "$ag" >"$tmp/podrun" 2>/dev/null ||
	fail "factoryd pod-run failed (output not shown: it holds a token)"
run=$(sed -n 's/^FACTORY_POD_RUN=//p' "$tmp/podrun")

# The pod compute.BuildPod makes for it.
(cd "$here/.." && go run ./build/podspec -runner-image "$runner_image" -harness-image "$harness_image" \
	-adapter "$adapter" -runner-url ws://factoryd:8081 -agent "$ag" -pod-run "$run") >"$tmp/pod.json" ||
	fail "build/podspec failed"
spec() { jq -r ".spec$1" "$tmp/pod.json"; }
# argv PATH: a command or args array as the kubelet passes it to exec, an
# argument each, NUL-separated: $$ is a literal $ (no $(VAR) is expanded:
# the pod's commands name none).
argv() { jq -j "$1"'[] | gsub("\\$\\$"; "$"), "\u0000"' "$tmp/pod.json"; }
[ "$(spec '.initContainers | length')" = 1 ] && [ "$(spec '.containers | length')" = 1 ] ||
	fail "the pod has $(spec '.initContainers | length') init containers and $(spec '.containers | length') containers, want 1 and 1"
[ "$(spec '.initContainers[0].image')" = "$runner_image" ] && [ "$(spec '.containers[0].image')" = "$harness_image" ] ||
	fail "the pod's images are not the runner and harness images"

# Its volumes as directories, a directory per volume and subPath, 0777: an
# emptyDir is, and so is a claim's volume root on local-path and kind (the
# kubelet makes a subPath with the mode of the volume's root). A root-owned
# 0755 root, as other storage has, is not what this checks: that needs the
# pod's fsGroup (Shared stage3-pods rationale 4, S2c).
mkdir "$tmp/pod"
mounts() { # CONTAINER-PATH: docker -v options for that container's mounts
	# Fields apart by US (0x1f): a tab is white space to read, and an empty
	# subPath between two would vanish.
	jq -r "$1"'.volumeMounts[] | [.name, (.subPath // ""), .mountPath, (.readOnly // false | tostring)] | join("\u001f")' "$tmp/pod.json" |
		while IFS=$'\x1f' read -r vol sub at ro; do
			d="$tmp/pod/$vol${sub:+/$sub}"
			mkdir -p "$d" && chmod 0777 "$tmp/pod/$vol" "$d"
			printf -- '-v\n%s:%s%s\n' "$d" "$at" "$([ "$ro" = true ] && echo :ro)"
		done
}
mapfile -t initv < <(mounts '.spec.initContainers[0]')
# The pod's fsGroup, when it has one, is a supplementary group of every
# container's processes, as the kubelet gives it.
groups=()
fsgroup=$(spec '.securityContext.fsGroup // empty')
[ -z "$fsgroup" ] || groups=(--group-add "$fsgroup")
mapfile -t agentv < <(mounts '.spec.containers[0]')

# The init container, in the runner image, on the empty runner directory.
mapfile -t -d '' initcmd < <(argv '.spec.initContainers[0].command')
[ -z "$(ls -A "$tmp/pod/runner")" ] || fail "the runner directory is not empty before the init container"
docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges "${groups[@]}" "${initv[@]}" \
	--entrypoint "${initcmd[0]}" "$runner_image" "${initcmd[@]:1}" ||
	fail "the init container's command (${initcmd[*]}) failed in $runner_image"
got=$(cd "$tmp/pod/runner" && ls -A)
[ "$got" = factory-runner ] || fail "the runner directory holds '$got' after the init container, want factory-runner"
[ -x "$tmp/pod/runner/factory-runner" ] || fail "the copied runner is not executable"
ok "init container (${initcmd[*]}) in the runner image put the runner, executable, in the empty directory"

# The harness container: the pod's command, environment (values as the
# kubelet expands them: $$ is $; the token from the pod run, as its secret
# holds it), mounts and working directory, in the harness image.
{
	jq -r '.spec.containers[0].env[] | select(.value != null) | "\(.name)=\(.value | gsub("\\$\\$"; "$"))"' "$tmp/pod.json"
	grep '^FACTORY_TOKEN=' "$tmp/podrun"
} >"$tmp/env"
mapfile -t -d '' cmd < <(argv '.spec.containers[0].command')
docker run -d --name "$agent" --network "$net" --cap-drop ALL --security-opt no-new-privileges \
	"${groups[@]}" "${agentv[@]}" --env-file "$tmp/env" -w "$(spec '.containers[0].workingDir')" \
	--entrypoint "${cmd[0]}" "$harness_image" "${cmd[@]:1}" >/dev/null ||
	fail "the harness container did not start"

# A turn: the server queues it until the runner is in, the stream closes
# once the turn is done (curl's limit is a failure bound, not a wait).
input='through the images'
status=$(curl -s -o "$tmp/turn" -w '%{http_code}' -H @"$tmp/auth" -H 'Content-Type: application/json' \
	--data-binary "$(jq -nc --arg i "$input" '{input: $i}')" "http://$api/api/v1/agents/$ag/turns")
[ "$status" = 201 ] || fail "POST /api/v1/agents/$ag/turns: $status, want 201"
turn=$(jq -r .id "$tmp/turn")
curl -sN --max-time 120 -H @"$tmp/auth" "http://$api/api/v1/turns/$turn/stream" >"$tmp/stream" ||
	{ docker logs "$agent" >&2 2>&1; fail "the turn's stream did not end"; }
curl -s -H @"$tmp/auth" "http://$api/api/v1/turns/$turn" >"$tmp/turn"
state=$(jq -c '.state | {type, outcome}' "$tmp/turn")
[ "$state" = '{"type":"done","outcome":"completed"}' ] ||
	{ docker logs "$agent" >&2 2>&1; fail "the turn ended $(jq -c .state "$tmp/turn"), want completed"; }
# The adapter's file in the blob directory reached the server: a tool_end
# result's saved.blob is its sha256 (fv turns-blob), and the server's blob
# directory holds that file with the bytes the fake adapter wrote (the
# turn's input).
blob=$(sed -n 's/^data: //p' "$tmp/stream" | jq -rn '[inputs | .. | objects | .saved?.blob? // empty | strings] | first // ""')
[[ $blob =~ ^[0-9a-f]{64}$ ]] || fail "the turn's records name no blob"
docker cp "$name:/data/blobs/${blob:0:2}/$blob" - 2>/dev/null | tar -xOf - >"$tmp/blob" ||
	fail "the server holds no blob $blob"
printf '%s' "$input" | cmp -s - "$tmp/blob" || fail "the server's blob $blob is not the adapter's bytes"
ok "a turn through the pod (runner from the runner image, adapter from the harness image, fsGroup ${fsgroup:-none}) completed: $state, blob $blob"
echo "image-test: PASS $image $runner_image $harness_image"
