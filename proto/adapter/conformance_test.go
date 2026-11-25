package adapter_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fakeadapter-")
	if err != nil {
		panic(err)
	}
	fakeBin = filepath.Join(dir, "fakeadapter")
	if out, err := exec.Command("go", "build", "-o", fakeBin, "./fakeadapter").CombinedOutput(); err != nil {
		panic("build fakeadapter: " + err.Error() + "\n" + string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func testOptions(t *testing.T) adapter.Options {
	return adapter.Options{
		ReadyTimeout: 2 * time.Second,
		TurnTimeout:  10 * time.Second,
		AbortTimeout: 5 * time.Second,
		ExitTimeout:  2 * time.Second,
		Log:          testLog{t},
	}
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func TestReferenceAdapterPasses(t *testing.T) {
	t.Parallel()
	if vs := adapter.Conformance([]string{fakeBin}, testOptions(t)); len(vs) != 0 {
		for _, v := range vs {
			t.Error(v)
		}
	}
}

// Each broken mode must be caught by the rule it breaks.
func TestBrokenAdaptersFail(t *testing.T) {
	cases := map[string]string{
		"no-ready":        adapter.RuleReadyFirst,
		"bad-protocol":    adapter.RuleReadyProtocol,
		"bad-json":        adapter.RuleLineJSON,
		"unknown-field":   adapter.RuleEventFields,
		"no-context":      adapter.RuleContextFirst,
		"stale-model":     adapter.RuleContextModel,
		"tool-unmatched":  adapter.RuleToolPair,
		"blob-missing":    adapter.RuleBlobFile,
		"double-turn-end": adapter.RuleTurnEnd,
		"ignore-abort":    adapter.RuleAbort,
		"forget-session":  adapter.RuleSessionResume,
		"leak-session":    adapter.RuleSessionIsolated,
		"no-exit":         adapter.RuleProcessExit,
	}
	for mode, rule := range cases {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			vs := adapter.Conformance([]string{fakeBin, "-break=" + mode}, testOptions(t))
			found := false
			for _, v := range vs {
				t.Log("violation:", v)
				found = found || v.Rule == rule
			}
			if !found {
				t.Errorf("-break=%s: want a %s violation, got %v", mode, rule, vs)
			}
		})
	}
}

func TestMissingCommandFails(t *testing.T) {
	t.Parallel()
	if vs := adapter.Conformance([]string{filepath.Join(t.TempDir(), "nope")}, testOptions(t)); len(vs) == 0 {
		t.Fatal("a command that does not exist passed")
	}
}
