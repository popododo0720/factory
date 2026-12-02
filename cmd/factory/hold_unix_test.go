//go:build unix

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// probe is the adapter of the holder tests: it writes what it sees to the
// file args[0] (what setsid says: EPERM only for a process group's leader;
// whether HUP and TSTP are ignored), starts a child (sleep 300) that keeps
// its descriptors, and then says nothing and reads nothing for ever: an
// adapter that is never ready and does not end when its stdin does.
func probe(args []string) int {
	var b strings.Builder
	_, err := syscall.Setsid()
	fmt.Fprintf(&b, "setsid %v\n", err)
	fmt.Fprintf(&b, "hup-ignored %v\n", ignored(syscall.SIGHUP))
	fmt.Fprintf(&b, "tstp-ignored %v\n", ignored(syscall.SIGTSTP))
	child := exec.Command("sleep", "300")
	if err := child.Start(); err != nil {
		fmt.Fprintf(&b, "child %v\n", err)
	}
	if err := os.WriteFile(args[0]+".tmp", []byte(b.String()), 0o600); err != nil {
		return 1
	}
	if err := os.Rename(args[0]+".tmp", args[0]); err != nil {
		return 1
	}
	for { // not select{}: with nothing else to wait for, Go would end it as a deadlock
		time.Sleep(time.Hour)
	}
}

// ignored: the signal is ignored in this process, as the kernel has it
// (os/signal.Ignored knows only what Go itself ignored). Linux's
// /proc/self/status; elsewhere "unknown".
func ignored(sig syscall.Signal) string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if mask, ok := strings.CutPrefix(line, "SigIgn:"); ok {
			m, err := strconv.ParseUint(strings.TrimSpace(mask), 16, 64)
			if err != nil {
				return "unknown"
			}
			return strconv.FormatBool(m&(1<<(sig-1)) != 0)
		}
	}
	return "unknown"
}

// defaultSignals: HUP and TSTP reach what the tests start with their
// default actions, whatever this test process was started with (nohup
// ignores HUP): a signal this process catches is reset in its children; one
// it ignores stays ignored, and the holder tests would see it so where they
// want the default. Only one that is ignored is caught.
func defaultSignals() {
	for _, s := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTSTP} {
		if ignored(s) == "true" {
			signal.Notify(make(chan os.Signal, 1), s)
		}
	}
}

// life is a pipe whose write end goes to adapter-test as its descriptor 5,
// and from there to the holder, the adapter and what the adapter starts
// (descriptors from 5 on go to the adapter as they did; 3 and 4 do not).
// gone waits for its end: every process that had it has ended.
type life struct{ r, w *os.File }

func newLife(t *testing.T) *life {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	return &life{r, w}
}

// gone: the life ends within d (true), or not (false).
func (l *life) gone(d time.Duration) bool {
	l.w.Close()
	l.r.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, l.r)
	return err == nil
}

// adapterTest is factory adapter-test with these arguments, life on its
// descriptor 5. Started, not waited for.
func startAdapterTest(t *testing.T, factory string, l *life, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(factory, append([]string{"adapter-test"}, args...)...)
	cmd.ExtraFiles = []*os.File{nil, nil, l.w}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

// waitFile waits for the file to be there, and returns what is in it.
func waitFile(t *testing.T, name string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(name); err == nil {
			return string(b)
		}
	}
	t.Fatalf("no %s in 10 s", name)
	return ""
}

func testBinary(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return self
}

// P1a (the adapter's holder, rationale 9 P1a 2): adapter-test ended by
// SIGKILL, or by SIGTERM (which it does not take: the OS ends it), while
// its adapter, which has a child, waits to be ready. The adapter's process
// group is gone within 10 s: its holder ended it when adapter-test's end
// closed its control. (On main both are left: adapter-test ended them in
// its own cleanup, which a signal skips.)
func TestAdapterTestEndedByASignalLeavesNoGroup(t *testing.T) {
	factory := build(t, ".")
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			up := filepath.Join(t.TempDir(), "up")
			l := newLife(t)
			cmd := startAdapterTest(t, factory, l, "-ready-timeout=60s", "--",
				"sh", "-c", `sleep 300 & echo up >"$0"; exec cat`, up)
			waitFile(t, up)
			cmd.Process.Signal(sig)
			cmd.Wait()
			if !l.gone(10 * time.Second) {
				t.Errorf("after %v to adapter-test, its adapter's group is left 10 s later", sig)
			}
		})
	}
}

// P1a 7a: the adapter leads its process group (setsid, which fails with
// EPERM for a group's leader and only for it, says so; no getpgrp: Go has
// none on illumos) and cannot setsid out of it; its child is gone after adapter-test ends, by
// SIGINT, SIGKILL or its ready timeout (review round 2-3 of the holder's
// design: an adapter that does not lead its group can setsid, and the
// children it starts then are out of reach). 7d: what adapter-test was
// started with ignored, HUP and TSTP, the adapter has ignored; and not
// when not.
func TestTheAdapterLeadsItsGroup(t *testing.T) {
	factory := build(t, ".")
	for _, c := range []struct {
		end    string
		ignore bool
	}{{"SIGINT", false}, {"SIGKILL", true}, {"ready timeout", false}} {
		t.Run(c.end, func(t *testing.T) {
			t.Parallel()
			seen := filepath.Join(t.TempDir(), "seen")
			l := newLife(t)
			timeout := "60s"
			if c.end == "ready timeout" {
				timeout = "2s"
			}
			args := []string{"adapter-test", "-ready-timeout=" + timeout, "--", testBinary(t), probeArg, seen}
			cmd := exec.Command(factory, args...)
			if c.ignore { // HUP and TSTP ignored when adapter-test starts
				cmd = exec.Command("sh", append([]string{"-c", `trap '' HUP TSTP; exec "$@"`, "sh", factory}, args...)...)
			}
			cmd.ExtraFiles = []*os.File{nil, nil, l.w}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
			got := waitFile(t, seen)
			ign := strconv.FormatBool(c.ignore)
			if runtime.GOOS != "linux" {
				ign = "unknown"
			}
			want := fmt.Sprintf("setsid %v\nhup-ignored %s\ntstp-ignored %s\n", syscall.EPERM, ign, ign)
			if got != want {
				t.Errorf("the adapter saw:\n%s\nwant:\n%s", got, want)
			}
			switch c.end {
			case "SIGINT":
				cmd.Process.Signal(syscall.SIGINT)
			case "SIGKILL":
				cmd.Process.Kill()
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatalf("adapter-test still runs 20 s after %s", c.end)
			}
			if !l.gone(10 * time.Second) {
				t.Errorf("after %s, the adapter's child is left 10 s later", c.end)
			}
		})
	}
}

// P1a 7b: an adapter that stops its own process group (and so its holder):
// adapter-test FAILs at its ready timeout, and nothing of the group is left
// (adapter-test continues the holder when it closes its control).
func TestAnAdapterThatStopsItsGroup(t *testing.T) {
	factory := build(t, ".")
	l := newLife(t)
	var out strings.Builder
	cmd := exec.Command(factory, "adapter-test", "-ready-timeout=1s", "--", "sh", "-c", "sleep 300 & kill -STOP 0")
	cmd.Stdout = &out
	cmd.ExtraFiles = []*os.File{nil, nil, l.w}
	start := time.Now()
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(out.String(), "FAIL ready.first") {
		t.Errorf("adapter-test: %v, %q; want exit 1, FAIL ready.first", err, out.String())
	}
	// The checker continues the stopped holder when it closes its control
	// (wake), so the group ends at once. A cleanup that waited for it to
	// end gave up after its 5 s (and the group woke only once adapter-test
	// had exited and left it orphaned): 1 s + 5 s.
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s: the cleanup waited for a holder that stayed stopped", d)
	}
	if !l.gone(10 * time.Second) {
		t.Error("the stopped group is left 10 s later")
	}
}

// P1a 7c: a ready timeout shorter than a holder takes to start is the
// adapter's FAIL, not adapter-test's exit 2 (the holder has a wait of its
// own, holdWait).
func TestAReadyTimeoutShorterThanTheHolder(t *testing.T) {
	factory := build(t, ".")
	var out strings.Builder
	cmd := exec.Command(factory, "adapter-test", "-ready-timeout=1ms", "--", "sh", "-c", "exec cat")
	cmd.Stdout = &out
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(out.String(), "FAIL ready.first") {
		t.Errorf("adapter-test: %v, %q; want exit 1, FAIL ready.first", err, out.String())
	}
}

// P1a 5: adapter-test's descriptors 3 and 4 do not reach the adapter (the
// holder and the process that becomes the adapter use those numbers for
// their pipes, close-on-exec); 5 does, as before.
func TestAdapterTestsDescriptors3And4(t *testing.T) {
	factory := build(t, ".")
	fakeadapter := build(t, "../../proto/adapter/fakeadapter")
	seen := filepath.Join(t.TempDir(), "seen")
	var files [3]*os.File
	for i := range files {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		files[i] = w
	}
	cmd := exec.Command(factory, "adapter-test", "--", "sh", "-c",
		`for n in 3 4 5; do if (: <&$n) 2>/dev/null; then echo $n; fi; done >>"$1"; exec "$0"`, fakeadapter, seen)
	cmd.ExtraFiles = files[:]
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("adapter-test: %v\n%s", err, out)
	}
	fives := 0
	sc := bufio.NewScanner(strings.NewReader(waitFile(t, seen)))
	for sc.Scan() {
		if sc.Text() != "5" {
			t.Errorf("an adapter had descriptor %s of adapter-test's", sc.Text())
		}
		fives++
	}
	if fives == 0 {
		t.Error("no adapter had descriptor 5")
	}
}

// P1a 7e (Linux): the factory file is removed while adapter-test runs; the
// adapters started after that have their holder all the same
// (/proc/self/exe), and the run PASSes.
func TestAdapterTestsFileRemoved(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/self/exe is Linux's")
	}
	built := build(t, ".")
	fakeadapter := build(t, "../../proto/adapter/fakeadapter")
	// Copied by cp, not written here: a fork of another test while this
	// process held the file open for writing would make its exec fail
	// with "text file busy" (rationale 10).
	factory := filepath.Join(t.TempDir(), "factory")
	if out, err := exec.Command("cp", built, factory).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	var out strings.Builder
	cmd := exec.Command(factory, "adapter-test", "--", fakeadapter)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(factory); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil || !strings.Contains(out.String(), "PASS ") {
		t.Errorf("adapter-test with its file removed: %v\n%s", err, out.String())
	}
}
