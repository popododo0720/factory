//go:build unix

package adapter_test

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
)

// Holders with a step made slow, or stopped at one (adapter.SetHoldStep).
// The word is the test binary's first argument, in the holder and in the
// process that becomes the adapter (Hold passes it on), as holdArg is.
const (
	holdSlowArg = "adapter-test-hold-slow:"          // + a duration: join and exec each take it
	holdStopArg = "adapter-test-hold-stops-after-go" // the holder stops itself once it gave go
	// + a directory: once it said the adapter's exit, the holder ends the
	// group only when the file wrote is there (10s at most)
	holdExitedArg = "adapter-test-hold-exited-waits:"
)

func init() {
	if len(os.Args) < 2 {
		return
	}
	switch arg := os.Args[1]; {
	case strings.HasPrefix(arg, holdSlowArg):
		d, err := time.ParseDuration(strings.TrimPrefix(arg, holdSlowArg))
		if err != nil {
			panic(err)
		}
		adapter.SetHoldStep(func(step string) {
			if step == adapter.StepJoin || step == adapter.StepExec {
				time.Sleep(d)
			}
		})
	case strings.HasPrefix(arg, holdExitedArg):
		wrote := filepath.Join(strings.TrimPrefix(arg, holdExitedArg), "wrote")
		adapter.SetHoldStep(func(step string) {
			for until := time.Now().Add(10 * time.Second); step == adapter.StepExited && time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
				if _, err := os.Stat(wrote); err == nil {
					return
				}
			}
		})
	case arg == holdStopArg:
		adapter.SetHoldStep(func(step string) {
			if step == adapter.StepGone {
				syscall.Kill(os.Getpid(), syscall.SIGSTOP) // itself: the checker's wake continues it
			}
		})
	default:
		return
	}
	os.Exit(adapter.Hold(os.Args[2:]))
}

// Review #177 r1: after go, the start has one deadline, holdWait from go,
// for joined and the why together. Each of the two here takes 3/4 of it:
// joined comes in time, and the why ends after the deadline. The adapter
// must not run (its first act makes a mark). With a deadline for each
// wait, it ran at 3/2 of holdWait. Not parallel: holdWait is the package's.
func TestTheStartAfterGoHasOneDeadline(t *testing.T) {
	const bound = 2 * time.Second
	defer adapter.SetHoldWait(bound)()
	mark := filepath.Join(t.TempDir(), "ran")
	opt := testOptions(t)
	opt.Hold = []string{hold[0], holdSlowArg + (bound * 3 / 4).String()}
	start := time.Now()
	vs := adapter.Conformance([]string{"sh", "-c", `: >"$0"; exec "$1"`, mark, fakeBin}, opt)
	took := time.Since(start)
	if len(vs) != 1 || vs[0].Rule != adapter.RuleProcessExit || !strings.Contains(vs[0].Detail, "cannot start") {
		t.Errorf("violations %v, want one %s: cannot start", vs, adapter.RuleProcessExit)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("the adapter ran after the start's deadline")
	}
	t.Logf("took %s with a deadline of %s", took, bound)
}

// Review #177 r1 (repeat: encode #157 r2): the holder stops right after it
// gave go, as it does when the adapter stops its group then. The start does
// not wait for the holder: the adapter runs and is judged. Before #177 the
// holder said started after the exec, and a stopped one was "did not say
// started within 10s".
func TestAHolderStoppedAfterGo(t *testing.T) {
	t.Parallel()
	opt := testOptions(t)
	opt.Hold = []string{hold[0], holdStopArg}
	start := time.Now()
	vs := adapter.Conformance([]string{fakeBin}, opt)
	t.Logf("took %s: %v", time.Since(start), vs)
	for _, v := range vs {
		if strings.Contains(v.Detail, "cannot start") {
			t.Errorf("violation %v: the start waited for a stopped holder", v)
		}
	}
}
