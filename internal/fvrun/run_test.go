//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// -run DIR, the run's two locks (U1b): Shared fv-foreground rationale 5
// ("잠금 둘"), 7 (down first: 125; CMD first: down waits), 8 rows 9, 9b,
// 10, 11, 21 (proof/scen.sh). The test plays fv down: it takes the gate,
// then the lock, alone.

// runDir: a run's directory as fv up leaves it, bin/ there.
func runDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(dir+"/bin", 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// alone tries once to take name alone, as fv down does: its descriptor, or
// -1 while another holds it.
func alone(name string) (int, error) {
	fd, err := syscall.Open(name, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return -1, err
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		syscall.Close(fd)
		if err == syscall.EWOULDBLOCK {
			return -1, nil
		}
		return -1, err
	}
	return fd, nil
}

// takeAlone: name, alone, as soon as no one else holds it (bound is the
// failure). The caller closes it.
func takeAlone(name string, until time.Time) (int, error) {
	for {
		fd, err := alone(name)
		if err != nil || fd >= 0 {
			return fd, err
		}
		if time.Now().After(until) {
			return -1, fmt.Errorf("%s is still held", name)
		}
		time.Sleep(time.Millisecond)
	}
}

func mustTakeAlone(t *testing.T, name string) int {
	t.Helper()
	fd, err := takeAlone(name, time.Now().Add(bound))
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

// heldByAnother: name cannot be taken alone now.
func heldByAnother(t *testing.T, name string) bool {
	t.Helper()
	fd, err := alone(name)
	if err != nil {
		t.Fatal(err)
	}
	if fd >= 0 {
		syscall.Close(fd)
		return false
	}
	return true
}

// waitHeld waits until another holds name (bound is the failure): fvrun
// holds the gate while it waits for the lock.
func waitHeld(t *testing.T, name string) {
	t.Helper()
	for until := time.Now().Add(bound); !heldByAnother(t, name); time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("no one took %s in %v", name, bound)
		}
	}
}

// reported: a report line with this prefix comes before the report ends
// (bound is the failure).
func (f *fv) reported(prefix string) bool {
	f.t.Helper()
	until := time.Now().Add(bound)
	for {
		atEnd := f.read()
		for _, l := range f.all {
			if strings.HasPrefix(l, prefix) {
				return true
			}
		}
		if atEnd {
			return false
		}
		if !readable(f.rep, time.Until(until)) {
			f.t.Fatalf("no %q and no end of the report in %v", prefix, bound)
		}
	}
}

// notRun: fvrun exited 125, saying this, and CMD never ran.
func (f *fv) notRun(say string) {
	f.t.Helper()
	f.wantCode(exitNotRun)
	f.nothingLeft()
	if len(f.all) != 0 {
		f.t.Errorf("CMD ran: %q", f.all)
	}
	if !strings.Contains(f.stderr(), say) {
		f.t.Errorf("fvrun said %q, want %q in it", f.stderr(), say)
	}
}

// Row 9: down first. It holds the lock while fvrun waits at it, deletes
// bin/ and lets go: the run is down and CMD does not run.
func TestDownFirst(t *testing.T) {
	dir := runDir(t)
	lock := mustTakeAlone(t, dir+"/.fg.lock")
	f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid")...))
	waitHeld(t, dir+"/.fg.gate") // fvrun is through the gate, at the lock
	if err := os.RemoveAll(dir + "/bin"); err != nil {
		t.Fatal(err)
	}
	syscall.Close(lock)
	f.wait()
	f.notRun("the run is down")
}

// bin/ that is not a directory is a run that is down too (review #117 r1).
func TestBinThatIsNotADirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/bin", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid")...))
	f.notRun("/bin is not a directory")
}

// Row 9b: the lock held past the limit: 125 at the limit, CMD not run.
func TestTheLockHeldPastTheLimit(t *testing.T) {
	dir := runDir(t)
	lock := mustTakeAlone(t, dir+"/.fg.lock")
	defer syscall.Close(lock)
	f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-max", "1"}, fixtureArgv("pid")...))
	f.notRun("/.fg.lock is held")
	if f.elapsed < time.Second {
		t.Errorf("fvrun gave up after %v, before its limit", f.elapsed)
	}
}

// Waiting for the lock ends at a signal: 130, CMD not run (each try asks
// why first, rationale 13-12).
func TestASignalWhileWaitingForTheLock(t *testing.T) {
	dir := runDir(t)
	lock := mustTakeAlone(t, dir+"/.fg.lock")
	defer syscall.Close(lock)
	f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid")...))
	waitHeld(t, dir+"/.fg.gate")
	f.cmd.Process.Signal(syscall.SIGTERM)
	f.wait()
	f.wantCode(exitStopped)
	f.nothingLeft()
	if len(f.all) != 0 {
		t.Errorf("CMD ran: %q", f.all)
	}
}

// Row 10 and 5 "잠금 둘": CMD first. CMD has the lock as its descriptor 3,
// the gate is free, and down's lock waits until CMD is done.
func TestCMDFirstDownWaits(t *testing.T) {
	dir := runDir(t)
	f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "waitfile", dir+"/go")...))
	p := f.pid()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/3", p)); err != nil || l != real+"/.fg.lock" {
		t.Errorf("CMD's descriptor 3 is %q (%v), want the run's lock", l, err)
	}
	if heldByAnother(t, dir+"/.fg.gate") {
		t.Error("the gate is held while CMD runs: down could not queue new commands")
	}
	if !heldByAnother(t, dir+"/.fg.lock") {
		t.Error("down took the lock while CMD runs")
	}
	if err := os.WriteFile(dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.wait()
	f.wantCode(0)
	f.nothingLeft()
	if heldByAnother(t, dir+"/.fg.lock") {
		t.Error("the lock is held after fvrun and CMD are done")
	}
}

// 5 "잠금 둘": the lock is shared: two commands run in one run at once.
func TestTwoCommandsShareTheRun(t *testing.T) {
	dir := runDir(t)
	a := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "waitfile", dir+"/go")...))
	a.pid()
	b := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid")...))
	b.pid() // while the first runs
	b.wait()
	b.wantCode(0)
	if err := os.WriteFile(dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a.wait()
	a.wantCode(0)
}

// Row 11: KILL to fvrun. The kernel kills CMD, and the lock is free as soon
// as CMD is gone: no one holds it.
func TestKillToFvrunFreesTheLock(t *testing.T) {
	dir := runDir(t)
	f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("pid", "hang")...))
	p := f.pid()
	f.cmd.Process.Kill()
	f.wait()
	f.waitGone(p)
	if heldByAnother(t, dir+"/.fg.lock") {
		t.Error("the lock is held after fvrun was killed and CMD is gone")
	}
}

// Row 21: down is not starved by a stream of new commands. Each command
// waits until the next one has started (up to 2 s), so the lock is never
// free between them; down takes the gate, then the lock. With the gate,
// the commands that come after down wait at it, the one that runs ends, and
// down has the run: the commands after it do not run. Without the gate,
// down would wait for the whole stream.
func TestDownIsNotStarved(t *testing.T) {
	dir := runDir(t)
	const n = 40
	begin, stop, down := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	defer close(stop) // a failure before begin: down does not wait for it (review #117 r1)
	go func() {
		select {
		case <-begin:
		case <-stop:
			return
		}
		until := time.Now().Add(bound)
		gate, err := takeAlone(dir+"/.fg.gate", until)
		if err != nil {
			down <- err
			return
		}
		defer syscall.Close(gate)
		lock, err := takeAlone(dir+"/.fg.lock", until)
		if err != nil {
			down <- err
			return
		}
		defer syscall.Close(lock)
		down <- os.RemoveAll(dir + "/bin")
	}()
	var ran []*fv
	for k := 0; k < n; k++ {
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir}, fixtureArgv("me", "started", "waitfor", fmt.Sprintf("%s/started.%d", dir, k+1), "2s")...))
		if !f.reported("started ") {
			f.wait()
			if k <= 3 {
				t.Fatalf("command %d did not start before down began: %s", k, f.stderr())
			}
			f.notRun("the run is down")
			break
		}
		ran = append(ran, f)
		if err := os.WriteFile(fmt.Sprintf("%s/started.%d", dir, k), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if k == 3 {
			close(begin)
		}
	}
	if err := <-down; err != nil {
		t.Fatalf("down: %v (after %d commands)", err, len(ran))
	}
	if len(ran) == n {
		t.Errorf("all %d commands ran before down had the run: it waited for the whole stream", n)
	}
	for _, f := range ran {
		f.wait()
		f.wantCode(0)
	}
}
