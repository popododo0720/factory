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
	holdSlowArg = "adapter-test-hold-slow:"           // + a duration: join and exec each take it
	holdStopArg = "adapter-test-hold-stops-after-go:" // + a path: the holder makes it, then stops itself, once it gave go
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
	case strings.HasPrefix(arg, holdStopArg):
		mark := strings.TrimPrefix(arg, holdStopArg)
		adapter.SetHoldStep(func(step string) {
			if step == adapter.StepGone {
				os.WriteFile(mark, nil, 0o600)
				syscall.Kill(os.Getpid(), syscall.SIGSTOP) // itself: the checker's wake continues it
			}
		})
	default:
		return
	}
	os.Exit(adapter.Hold(os.Args[2:]))
}

// Review #177 r1: after go, the start has one deadline, holdWait from go,
// for joined and the why together. Each of the two here takes 3/4 of it.
// What is checked, apart (review #183 r1):
//   - joined came in time: the start failed in the read of the why ("did
//     not run within"), not in the wait for joined;
//   - that read ended at the deadline from go (SetStartDeadline gives
//     it): not before (review #185 r1: a read that expired at once gave the
//     same violation, in less than 3/2 of holdWait), and less than 1/2 of
//     holdWait after, where the exec comes. With a deadline for each wait
//     the read went on to 7/4 of it, and the adapter ran.
//
// That the adapter never runs is not checked: the deadline bounds the
// checker's wait, and an exec between it and the cleanup's end of the group
// runs until that end (launch; review #183 r1). Not parallel: holdWait is
// the package's.
func TestTheStartAfterGoHasOneDeadline(t *testing.T) {
	const bound = 2 * time.Second
	defer adapter.SetHoldWait(bound)()
	opt := testOptions(t)
	opt.Hold = []string{hold[0], holdSlowArg + (bound * 3 / 4).String()}
	var until time.Time
	defer adapter.SetStartDeadline(func(u time.Time) { until = u })()
	vs := adapter.Conformance([]string{fakeBin}, opt)
	ended := time.Now()
	if len(vs) != 1 || vs[0].Rule != adapter.RuleProcessExit || !strings.Contains(vs[0].Detail, "did not run within") {
		t.Errorf("violations %v, want one %s: it did not run within (joined in time, the why not)", vs, adapter.RuleProcessExit)
	}
	switch after := ended.Sub(until); {
	case until.IsZero():
		t.Fatal("the start set no deadline after go")
	case after < 0:
		t.Errorf("the run ended %s before the deadline: the read of the why ended early", -after)
	case after >= bound/2:
		t.Errorf("the run ended %s after the deadline: the read of the why did not end at it", after)
	default:
		t.Logf("the run ended %s after the deadline of %s from go", after, bound)
	}
}

// Review #177 r1 (repeat: encode #157 r2): the holder stops right after it
// gave go, as it does when the adapter stops its group then. The start does
// not wait for the holder: the adapter runs and is judged. Before #177 the
// holder said started after the exec, and a stopped one was "did not say
// started within 10s". The holder must have reached that step (its mark)
// and be stopped there: the adapter's first act waits until its parent,
// the holder, is in state T (ps), and only then makes its mark and runs.
// A holder that ends before it says held passed a check of the violations
// alone (review #183 r1), and one that made the mark and did not stop
// passed the marks alone (review #185 r1).
func TestAHolderStoppedAfterGo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stopped, ran := filepath.Join(dir, "stopped"), filepath.Join(dir, "ran")
	opt := testOptions(t)
	opt.Hold = []string{hold[0], holdStopArg + stopped}
	start := time.Now()
	// At most about 1s of polls: the ready timeout is 2s.
	script := `i=0
until ps -o stat= -p "$PPID" | grep -q '^T'; do
	i=$((i + 1)); [ "$i" -lt 100 ] || exit 3; sleep 0.01
done
: >"$0"; exec "$1"`
	vs := adapter.Conformance([]string{"sh", "-c", script, ran, fakeBin}, opt)
	t.Logf("took %s: %v", time.Since(start), vs)
	if _, err := os.Stat(stopped); err != nil {
		t.Errorf("the holder did not reach the step after go: %v", err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Errorf("the adapter did not run once its holder was stopped: %v", err)
	}
	for _, v := range vs {
		if strings.Contains(v.Detail, "cannot start") {
			t.Errorf("violation %v: the start waited for a stopped holder", v)
		}
	}
}
