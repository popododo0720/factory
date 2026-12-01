#!/usr/bin/env bash
# ci-tools.sh DIR TOOL...: put pinned helm, kind or kubectl in DIR, each
# checked against its sha256 before it runs. The pins are here alone; CI
# adds DIR to PATH.
set -euo pipefail
dir=${1:?usage: ci-tools.sh DIR helm|kind|kubectl...}
shift
mkdir -p "$dir"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
get() { # get URL SHA256 FILE
	curl -fsSL --retry 3 -o "$tmp/$3" "$1"
	echo "$2  $tmp/$3" | sha256sum -c --quiet - || { echo "ci-tools: $1: sha256 mismatch" >&2; exit 1; }
}
for t in "$@"; do
	case $t in
	helm)
		get https://get.helm.sh/helm-v4.3.2-linux-amd64.tar.gz \
			d1c0278d46beab79582d7e50f5b3dc206944ba8e577cde618513fd07daa53983 helm.tar.gz
		tar -xzf "$tmp/helm.tar.gz" -C "$tmp" linux-amd64/helm
		install -m 755 "$tmp/linux-amd64/helm" "$dir/helm"
		;;
	kind)
		get https://github.com/kubernetes-sigs/kind/releases/download/v0.33.0/kind-linux-amd64 \
			aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d kind
		install -m 755 "$tmp/kind" "$dir/kind"
		;;
	kubectl)
		get https://dl.k8s.io/release/v1.36.4/bin/linux/amd64/kubectl \
			8b8f088da2dab964f853b38464033b1be15ede2839eca751482357c45abdd05a kubectl
		install -m 755 "$tmp/kubectl" "$dir/kubectl"
		;;
	*) echo "ci-tools: unknown tool $t" >&2; exit 2 ;;
	esac
done
