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

// holdArg makes the test binary an adapter's holder, as factory's is.
const holdArg = "adapter-test-hold"

var hold []string // Options.Hold of every run: this binary

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == holdArg {
		os.Exit(adapter.Hold(os.Args[2:]))
	}
	self, err := os.Executable()
	if err != nil {
		panic(err)
	}
	hold = []string{self, holdArg}
	dir, err := os.MkdirTemp("", "fakeadapter-")
	if err != nil {
		panic(err)
	}
	fakeBin = filepath.Join(dir, "fakeadapter")
	if out, err := exec.Command("go", "build", "-o", fakeBin, "./fakeadapter").CombinedOutput(); err != nil {
		panic("build fakeadapter: " + err.Error() + "\n" + string(out))
	}
	// The parent's FACTORY_* values must not reach the adapter.
	os.Setenv(adapter.EnvSessionDir, filepath.Join(dir, "wrong-session-dir"))
	os.Setenv(adapter.EnvToken, "parent-token")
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
		Hold:         hold,
	}
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	s := strings.TrimRight(string(p), "\n")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	l.t.Log(s)
	return len(p), nil
}

func wantPass(t *testing.T, argv []string, opt adapter.Options) {
	t.Helper()
	for _, v := range adapter.Conformance(argv, opt) {
		t.Error(v)
	}
}

func TestReferenceAdapterPasses(t *testing.T) {
	t.Parallel()
	wantPass(t, []string{fakeBin}, testOptions(t))
}

// Legal but awkward adapters pass, and in bounded time.
func TestAwkwardAdaptersPass(t *testing.T) {
	for _, mode := range []string{"long-stderr", "grandchild", "blob-like-data"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			wantPass(t, []string{fakeBin, "-break=" + mode}, testOptions(t))
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %s", d)
			}
		})
	}
}

// A slow adapter (a model that thinks) is legal: -step-wait pauses each
// turn twice for that long, and it still passes. The run takes at least the
// two longer pauses of one turn more than with the default (50ms): a whole
// run is longer than two pauses anyway, so only the difference shows them.
func TestSlowAdapterPasses(t *testing.T) {
	t.Parallel()
	run := func(argv ...string) time.Duration {
		start := time.Now()
		wantPass(t, append([]string{fakeBin}, argv...), testOptions(t))
		return time.Since(start)
	}
	fast, slow := run(), run("-step-wait=300ms")
	if d := slow - fast; d < 2*(300-50)*time.Millisecond {
		t.Errorf("-step-wait=300ms took %s, the default %s: the pauses did not happen", slow, fast)
	}
}

// The exit timeout counts from closing stdin, so a short one still passes
// a prompt adapter.
func TestShortExitTimeout(t *testing.T) {
	t.Parallel()
	opt := testOptions(t)
	opt.ExitTimeout = 50 * time.Millisecond
	wantPass(t, []string{fakeBin}, opt)
}

// A relative command is taken from the caller's cwd, not the workspace.
func TestRelativeCommand(t *testing.T) {
	t.Parallel()
	wd, _ := os.Getwd()
	rel, err := filepath.Rel(wd, fakeBin)
	if err != nil || filepath.IsAbs(rel) {
		t.Skip("no relative path to the test binary")
	}
	wantPass(t, []string{rel}, testOptions(t))
}

// Each broken mode must be caught by the rule it breaks, in bounded time.
func TestBrokenAdaptersFail(t *testing.T) {
	cases := map[string]string{
		"no-ready":               adapter.RuleReadyFirst,
		"bad-protocol":           adapter.RuleReadyProtocol,
		"bad-json":               adapter.RuleLineJSON,
		"no-newline":             adapter.RuleLineJSON,
		"unknown-field":          adapter.RuleEventFields,
		"usage-empty":            adapter.RuleEventFields,
		"retry-on-completed":     adapter.RuleTurnOutcome,
		"no-context":             adapter.RuleContextFirst,
		"stale-model":            adapter.RuleContextModel,
		"step-model":             adapter.RuleContextModel,
		"tool-unmatched":         adapter.RuleToolPair,
		"blob-missing":           adapter.RuleBlobFile,
		"blob-symlink":           adapter.RuleBlobFile,
		"blob-too-big":           adapter.RuleBlobFile,
		"blob-big-number":        adapter.RuleBlobFile,
		"double-turn-end":        adapter.RuleTurnEnd,
		"no-steps":               adapter.RuleTurnCompleted,
		"ignore-abort":           adapter.RuleAbort,
		"abort-only-before-step": adapter.RuleAbort,
		"forget-session":         adapter.RuleSessionResume,
		"fresh-each-turn":        adapter.RuleSessionResume,
		"session-elsewhere":      adapter.RuleSessionResume,
		"leak-session":           adapter.RuleSessionIsolated,
		"hex-session-file":       adapter.RuleTurnCompleted,
		"no-exit":                adapter.RuleProcessExit,
		"close-stdout":           adapter.RuleProcessExit,
	}
	for mode, rule := range cases {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			vs := adapter.Conformance([]string{fakeBin, "-break=" + mode}, testOptions(t))
			found := false
			for _, v := range vs {
				t.Log("violation:", v)
				found = found || v.Rule == rule
			}
			if !found {
				t.Errorf("-break=%s: want a %s violation, got %v", mode, rule, vs)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %s", d)
			}
		})
	}
}

// Exiting with stdin still open breaks process.exit, also with a child that
// keeps stdout open, and also after the last turn. It is found quickly.
func TestEarlyExitFails(t *testing.T) {
	for name, argv := range map[string][]string{
		"after turn 1":              {fakeBin, "-exit-after=turn-1"},
		"after the last turn":       {fakeBin, "-exit-after=turn-5"},
		"child holds stdout":        {fakeBin, "-break=grandchild", "-exit-after=turn-1"},
		"child holds stdout at end": {fakeBin, "-break=grandchild", "-exit-after=turn-5"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			vs := adapter.Conformance(argv, testOptions(t))
			found := false
			for _, v := range vs {
				t.Log("violation:", v)
				found = found || v.Rule == adapter.RuleProcessExit
			}
			if !found {
				t.Errorf("want a %s violation, got %v", adapter.RuleProcessExit, vs)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %s", d)
			}
		})
	}
}

// An adapter that never reads stdin cannot hold the checker past the turn
// timeout, even when the command does not fit in the pipe.
func TestUnreadStdinIsBounded(t *testing.T) {
	t.Parallel()
	opt := testOptions(t)
	opt.TurnTimeout = 300 * time.Millisecond
	opt.Models = [2]string{strings.Repeat("m", 1<<20), "b"}
	opt.Log = nil
	start := time.Now()
	vs := adapter.Conformance([]string{fakeBin, "-break=no-read"}, opt)
	if len(vs) == 0 || vs[0].Rule != adapter.RuleTurnEnd {
		t.Errorf("want %s, got %v", adapter.RuleTurnEnd, vs)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestBadSetupFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		argv []string
		env  []string
	}{
		"missing command": {argv: []string{filepath.Join(t.TempDir(), "nope")}},
		"no command":      {},
		"owned env":       {argv: []string{fakeBin}, env: []string{adapter.EnvSessionDir + "=/tmp"}},
		"server env":      {argv: []string{fakeBin}, env: []string{adapter.EnvToken + "=x"}},
		"malformed env":   {argv: []string{fakeBin}, env: []string{"NOEQUALS"}},
	} {
		opt := testOptions(t)
		opt.Env = tc.env
		vs := adapter.Conformance(tc.argv, opt)
		if len(vs) != 1 || vs[0].Rule != adapter.RuleOptions {
			t.Errorf("%s: want one %s violation, got %v", name, adapter.RuleOptions, vs)
		}
	}
}
