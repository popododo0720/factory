package deploycheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeKubectl answers both ways of asking: a SelfSubjectAccessReview
// (kubectl create -f -), the question echoed back with FAKE_STATUS as its
// status, and kubectl auth can-i, FAKE_CANI on stdout with exit FAKE_CANI_RC
// (what kubectl prints for the same answer). FAKE_CREATE_RC, FAKE_ECHO
// (another question) and FAKE_RAW (not JSON) bend the review's answer.
const fakeKubectl = `#!/usr/bin/env bash
in=$(cat)
printf '%s\n' "$*" >>"$FAKE_LOG"
case $1 in
auth) printf '%s\n' "$FAKE_CANI"; exit "${FAKE_CANI_RC:-0}" ;;
create)
	if [ -n "${FAKE_CREATE_RC:-}" ]; then echo 'The connection to the server was refused' >&2; exit "$FAKE_CREATE_RC"; fi
	if [ -n "${FAKE_RAW:-}" ]; then printf '%s\n' "$FAKE_RAW"; exit 0; fi
	echo 'Warning: a warning on stderr' >&2
	jq -c --argjson s "$FAKE_STATUS" --arg echo "${FAKE_ECHO:-}" \
		'(if $echo == "" then . else .spec.resourceAttributes.verb = $echo end) | . + {status: $s}' <<<"$in" ;;
*) exit 9 ;;
esac
`

// TestAccess: build/access.sh, which chart-test.sh asks the server's
// rights with, says yes or no only for an answer with no evaluation error,
// and that answer must be to the question asked (review #101 r2: kubectl
// auth can-i prints "no - <evaluation error>" and exits 1, which an older
// check took for a refusal).
func TestAccess(t *testing.T) {
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("no %s (%v): build/access.sh needs it in CI", bin, err)
			}
			t.Skipf("no %s (%v)", bin, err)
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "build", "access.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fakeKubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	const evalErr = `clusterrole.rbac.authorization.k8s.io "x" not found`
	for _, c := range []struct {
		name string
		env  []string
		args []string
		want string // "yes", "no", or a prefix of an error
	}{
		{"allowed", []string{`FAKE_STATUS={"allowed":true}`, "FAKE_CANI=yes"}, nil, "yes"},
		{"refused", []string{`FAKE_STATUS={"allowed":false,"reason":""}`, "FAKE_CANI=no", "FAKE_CANI_RC=1"}, nil, "no"},
		{"refused with a reason", []string{`FAKE_STATUS={"allowed":false,"denied":true,"reason":"by policy"}`, "FAKE_CANI=no", "FAKE_CANI_RC=1"}, nil, "no"},
		// The past mistake: an evaluation error read as a refusal.
		{"an evaluation error is no refusal", []string{`FAKE_STATUS={"allowed":false,"evaluationError":"` + strings.ReplaceAll(evalErr, `"`, `\"`) + `"}`, "FAKE_CANI=no - " + evalErr, "FAKE_CANI_RC=1"}, nil, "error: evaluationError: " + evalErr},
		{"an evaluation error is no yes", []string{`FAKE_STATUS={"allowed":true,"evaluationError":"partial"}`, "FAKE_CANI=yes"}, nil, "error: evaluationError: partial"},
		{"the API not reached", []string{"FAKE_CREATE_RC=1", "FAKE_CANI=no", "FAKE_CANI_RC=1"}, nil, "error: kubectl: The connection"},
		{"an answer to another question", []string{`FAKE_STATUS={"allowed":false}`, "FAKE_ECHO=list", "FAKE_CANI=no", "FAKE_CANI_RC=1"}, nil, "error: an answer to another question"},
		{"no allowed", []string{`FAKE_STATUS={}`, "FAKE_CANI=no", "FAKE_CANI_RC=1"}, nil, "error: {}"},
		{"allowed and denied", []string{`FAKE_STATUS={"allowed":true,"denied":true}`, "FAKE_CANI=no", "FAKE_CANI_RC=1"}, nil, "error: "},
		{"not a review", []string{"FAKE_RAW=no", "FAKE_CANI=no", "FAKE_CANI_RC=1"}, nil, "error: not a review: no"},
		{"not in a namespace", []string{`FAKE_STATUS={"allowed":false}`, "FAKE_CANI=no", "FAKE_CANI_RC=1"}, []string{"", "list", "nodes"}, "no"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := c.args
			if args == nil {
				args = []string{"factory-agents", "create", "pods", "exec"}
			}
			log := filepath.Join(t.TempDir(), "log")
			cmd := exec.Command("bash", append([]string{"-c", `. "$0"; access "$@"`, script, "system:serviceaccount:factory:factory-server"}, args...)...)
			cmd.Env = append(os.Environ(), append([]string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_LOG=" + log}, c.env...)...)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("access: %v", err)
			}
			got := strings.TrimSuffix(string(out), "\n")
			if c.want == "yes" || c.want == "no" {
				if got != c.want {
					t.Errorf("access said %q, want %q", got, c.want)
				}
			} else if !strings.HasPrefix(got, c.want) || strings.Contains(got, "\n") {
				t.Errorf("access said %q, want one line starting %q", got, c.want)
			}
			asked, _ := os.ReadFile(log)
			if want := "create --as=system:serviceaccount:factory:factory-server --validate=false -o json -f -\n"; string(asked) != want {
				t.Errorf("kubectl was called %q, want %q: one review, as the server's account", asked, want)
			}
		})
	}
}

// TestRightsAreAskedThroughAccess: no script reads kubectl auth can-i's
// text for a right; build/access.sh reads the review's fields. The can-i
// text took an evaluation error for a refusal three times (reviews #84 r1,
// #101 r1, r2).
func TestRightsAreAskedThroughAccess(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, dir := range []string{"build", "scripts", ".claude", ".github"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(b), "\n") {
				if strings.Contains(line, "auth can-i") && !strings.HasPrefix(strings.TrimSpace(line), "#") {
					t.Errorf("%s:%d asks kubectl auth can-i, whose \"no\" may be an evaluation error: use access (build/access.sh)", path, i+1)
				}
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}
