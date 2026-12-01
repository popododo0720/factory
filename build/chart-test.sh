#!/usr/bin/env bash
# chart-test.sh IMAGE FACTORY: install charts/factory with helm on the
# cluster kubectl points at (a kind cluster in CI, IMAGE loaded into it), the
# way a person does, and fail unless the server works. Stage 0 check 2's CI
# part.
#
#   - the contrast first: with an image that does not exist, --wait fails
#   - helm install --wait with IMAGE: the server pod is Ready
#   - the pod runs as 65532 with fsGroup (a kind volume is writable by
#     anyone, so only a real cluster proves fsGroup matters)
#   - `kubectl exec … factoryd pair` gives a code; the CLI (FACTORY, a
#     built cmd/factory) connects with it through a port-forward of the
#     factory-api Service, makes an agent and lists it. The port is the one
#     kubectl says it bound, and kubectl is still running after the check:
#     nothing else on the machine answers in its place
#   - the pod is deleted; once Ready again, the same connection (saved file,
#     same local port, a new port-forward) lists the same agent (the
#     database is on the volume)
#
# Needs helm, kubectl, curl. Run from the repository root. The pairing code
# never goes on a command line or into the output.
set -euo pipefail
# The CLI takes these over its saved file: the check is of the connection it
# makes here, not one from the caller's shell.
unset FACTORY_SERVER_URL FACTORY_TOKEN

image=${1:?usage: chart-test.sh IMAGE FACTORY}
factory=${2:?usage: chart-test.sh IMAGE FACTORY}
ns=factory
tmp=$(mktemp -d)
pf=
trap '[ -z "$pf" ] || kill "$pf" 2>/dev/null || true; rm -rf "$tmp"' EXIT
lport=
fail() {
	echo "chart-test: FAIL: $*" >&2
	kubectl get pods -A -o wide >&2 || true
	kubectl -n "$ns" describe pod factory-server-0 >&2 || true
	kubectl -n "$ns" logs factory-server-0 >&2 || true
	exit 1
}
ok() { echo "chart-test: ok: $*"; }

# The contrast: a release whose image does not exist never gets Ready. Its
# own namespaces, so nothing of it touches the real release.
if helm install none charts/factory -n factory-none --create-namespace \
	--set server.image=factoryd:none --set agents.namespace=factory-none-agents \
	--wait --timeout 60s >"$tmp/none" 2>&1; then
	cat "$tmp/none" >&2
	fail "helm install --wait with an image that does not exist succeeded"
fi
# Failed for that reason: its server pod waits on the image, nothing else.
why=$(kubectl -n factory-none get pod factory-server-0 -o jsonpath='{.status.containerStatuses[0].state.waiting.reason}')
case $why in
ErrImagePull | ImagePullBackOff) ;;
*) fail "the contrast's pod waits on '$why', want ErrImagePull or ImagePullBackOff" ;;
esac
ok "contrast: helm install --wait with an image that does not exist fails ($why)"

helm install factory charts/factory -n "$ns" --create-namespace \
	--set server.image="$image" --wait --timeout 180s || fail "helm install --wait"
ok "helm install --wait: $(helm -n "$ns" status factory -o json | jq -r .info.status)"

sc=$(kubectl -n "$ns" get pod factory-server-0 -o jsonpath='{.spec.securityContext.runAsNonRoot} {.spec.securityContext.runAsUser} {.spec.securityContext.fsGroup}')
[ "$sc" = "true 65532 65532" ] || fail "the pod's runAsNonRoot runAsUser fsGroup: $sc"
ok "the pod: runAsNonRoot, user 65532, fsGroup 65532"

# Fixed failure messages: the output holds a pairing code.
kubectl -n "$ns" exec factory-server-0 -- factoryd pair --db /data/factory.db >"$tmp/pair" 2>/dev/null ||
	fail "kubectl exec … factoryd pair failed (output not shown: it may hold a code)"
sed -n 's/^code: *//p' "$tmp/pair" >"$tmp/code"
grep -qE '^[0-9A-Z]{4}-[0-9A-Z]{4}$' "$tmp/code" || fail "pair printed no code"
ok "kubectl exec … factoryd pair printed a code"

# forward [PORT]: a port-forward of the factory-api Service on 127.0.0.1,
# on PORT or one kubectl picks; sets lport once kubectl says it listens
# there, and checks the API answers through it with kubectl still running.
# The one before is gone first.
forward() {
	if [ -n "$pf" ]; then
		kill "$pf" 2>/dev/null || true
		wait "$pf" 2>/dev/null || true
		pf=
	fi
	kubectl -n "$ns" port-forward --address 127.0.0.1 svc/factory-api "${1:-}:8080" >"$tmp/pf" 2>&1 &
	pf=$!
	lport=
	for _ in $(seq 100); do
		lport=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) -> 8080$/\1/p' "$tmp/pf" | head -1)
		[ -n "$lport" ] && break
		kill -0 "$pf" 2>/dev/null || break
		sleep 0.1
	done
	[ -n "$lport" ] || { cat "$tmp/pf" >&2; fail "kubectl port-forward did not say it listens"; }
	[ -z "${1:-}" ] || [ "$lport" = "$1" ] || fail "kubectl port-forward listens on $lport, want $1"
	[ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$lport/api/v1/agents")" = 401 ] ||
		fail "GET /api/v1/agents without a token through the port-forward is not 401"
	kill -0 "$pf" 2>/dev/null || fail "kubectl port-forward exited"
}
forward
ok "factory-api through kubectl port-forward on its port $lport: GET /api/v1/agents without a token is 401"

export FACTORY_CONFIG="$tmp/config.json"
"$factory" connect "http://127.0.0.1:$lport" --name chart-test <"$tmp/code" >/dev/null || fail "factory connect"
"$factory" agent create chart-test --harness pi --model m >/dev/null || fail "factory agent create"
"$factory" agent ls >"$tmp/ls" || fail "factory agent ls"
grep -q chart-test "$tmp/ls" || fail "agent ls does not list the agent it made: $(cat "$tmp/ls")"
ok "factory connect, agent create, agent ls: $(grep chart-test "$tmp/ls")"

uid() { kubectl -n "$ns" get pod factory-server-0 -o jsonpath='{.metadata.uid} {.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true; }
old=$(uid)
kubectl -n "$ns" delete pod factory-server-0 --wait=true >/dev/null
for _ in $(seq 120); do
	now=$(uid)
	[ "${now%% *}" != "${old%% *}" ] && [ "${now##* }" = True ] && break
	sleep 1
done
[ "${now%% *}" != "${old%% *}" ] && [ "${now##* }" = True ] || fail "no new server pod Ready in 120s"
forward "$lport"
"$factory" agent ls >"$tmp/ls" || fail "factory agent ls after the pod came back"
grep -q chart-test "$tmp/ls" || fail "after the pod came back, agent ls lost the agent: $(cat "$tmp/ls")"
ok "the pod deleted and Ready again: the same connection lists the same agent"
