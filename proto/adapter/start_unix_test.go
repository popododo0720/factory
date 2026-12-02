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
//   - that read ended at the deadline from go: the run took less than 3/2
//     of holdWait, where the exec comes. With a deadline for each wait the
//     read went on to 7/4 of it, and the adapter ran.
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
	start := time.Now()
	vs := adapter.Conformance([]string{fakeBin}, opt)
	took := time.Since(start)
	if len(vs) != 1 || vs[0].Rule != adapter.RuleProcessExit || !strings.Contains(vs[0].Detail, "did not run within") {
		t.Errorf("violations %v, want one %s: it did not run within (joined in time, the why not)", vs, adapter.RuleProcessExit)
	}
	if took >= bound*3/2 {
		t.Errorf("took %s: the read of the why did not end at the deadline, %s from go", took, bound)
	}
	t.Logf("took %s with a deadline of %s", took, bound)
}

// Review #177 r1 (repeat: encode #157 r2): the holder stops right after it
// gave go, as it does when the adapter stops its group then. The start does
// not wait for the holder: the adapter runs and is judged. Before #177 the
// holder said started after the exec, and a stopped one was "did not say
// started within 10s". The holder must have reached that step (its mark),
// and the adapter must have run (its first act makes a mark): a holder
// that ends before it says held passed a check of the violations alone
// (review #183 r1).
func TestAHolderStoppedAfterGo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stopped, ran := filepath.Join(dir, "stopped"), filepath.Join(dir, "ran")
	opt := testOptions(t)
	opt.Hold = []string{hold[0], holdStopArg + stopped}
	start := time.Now()
	vs := adapter.Conformance([]string{"sh", "-c", `: >"$0"; exec "$1"`, ran, fakeBin}, opt)
	t.Logf("took %s: %v", time.Since(start), vs)
	if _, err := os.Stat(stopped); err != nil {
		t.Errorf("the holder did not reach the step after go: %v", err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Errorf("the adapter did not run: %v", err)
	}
	for _, v := range vs {
		if strings.Contains(v.Detail, "cannot start") {
			t.Errorf("violation %v: the start waited for a stopped holder", v)
		}
	}
}
