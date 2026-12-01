# shellcheck shell=bash
# access ACCOUNT NS VERB RESOURCE [SUBRESOURCE]: the API server's own answer
# to "may ACCOUNT VERB RESOURCE in NS" ("" = not in a namespace), from a
# SelfSubjectAccessReview made with kubectl --as and read by its fields.
# Prints "yes" (allowed, no evaluation error), "no" (not allowed, no
# evaluation error) or "error: …" for anything else: an error reaching the
# API, an evaluation error, an answer to another question. An evaluation
# error is no refusal: kubectl auth can-i prints "no - <the error>" for it
# and exits 1 like a refusal (reviews #84 r1, #101 r1, r2), so its text is
# not what is read. --validate=false: kubectl's schema check lists CRDs,
# which the account may not (and need not) do; the answer's echoed question
# is compared instead. Sourced by build/chart-test.sh; needs kubectl and jq.
# TestAccess (internal/deploycheck) runs it against a stand-in kubectl.
access() {
	local q err out
	q=$(jq -nc --arg ns "$2" --arg verb "$3" --arg res "$4" --arg sub "${5:-}" '
		{verb: $verb, resource: $res}
		+ (if $ns == "" then {} else {namespace: $ns} end)
		+ (if $sub == "" then {} else {subresource: $sub} end)') || { echo "error: jq"; return; }
	err=$(mktemp)
	out=$(jq -nc --argjson q "$q" '{apiVersion: "authorization.k8s.io/v1", kind: "SelfSubjectAccessReview", spec: {resourceAttributes: $q}}' |
		kubectl create --as="$1" --validate=false -o json -f - 2>"$err") ||
		{ echo "error: kubectl: $(cat "$err") $out"; rm -f "$err"; return; }
	rm -f "$err"
	jq -r --argjson q "$q" '
		if .kind != "SelfSubjectAccessReview" or .spec.resourceAttributes != $q then "error: an answer to another question: \(.)"
		elif (.status.evaluationError // "") != "" then "error: evaluationError: \(.status.evaluationError)"
		elif .status.allowed == true and .status.denied != true then "yes"
		elif .status.allowed == false then "no"
		else "error: \(.status)" end' <<<"$out" 2>/dev/null || echo "error: not a review: $out"
}
