package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The two regressions of review #136 that need Linux to be shown: a PID
// namespace of the test's own (to give a stranger a number that was the
// adapter's), and ptrace (to hold a start between its fork and its exec).
// Each runs in a helper process (this test binary again), skipped where
// the system does not allow it. They ask only what adapter-test does, so
// they run against any build of it.

// helper runs this test again in a process of its own, with env set, under
// the command wrap (if any), and returns its output; skip, when the helper
// says it cannot run here.
func helper(t *testing.T, test string, env []string, wrap ...string) string {
	t.Helper()
	argv := append(wrap, testBinary(t), "-test.run=^"+test+"$", "-test.v", "-test.count=1")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if s := string(out); strings.Contains(s, "--- SKIP") {
		t.Skipf("the helper cannot run here:\n%s", s)
	}
	if err != nil {
		t.Errorf("the helper: %v", err)
	}
	return string(out)
}

const strangerEnv = "FACTORY_TEST_STRANGER" // set: this process is the helper, in its own PID namespace; the factory to run

// Review #136 r2 block 1 (and r3 block 1): adapter-test must not end a
// stranger's process group that got the number of the adapter's ended one.
// In a PID namespace of the test's own: an adapter that says ready and
// exits, under adapter-test -v whose stderr nobody reads (so it waits).
// Once the adapter is reaped (and its holder, where there is one), a
// stranger (a process that leads a group of its own) is given each of
// their numbers. Then SIGTERM to adapter-test. Every stranger lives.
// (77674bf ended the stranger with SIGKILL: kill(-number) after the reap.)
func TestNoStrangersGroupIsEnded(t *testing.T) {
	if factory := os.Getenv(strangerEnv); factory != "" {
		strangers(t, factory)
		return
	}
	if err := exec.Command("unshare", "-Urpf", "--mount-proc", "true").Run(); err != nil {
		t.Skipf("no PID namespace of this test's own (unshare -Urpf): %v", err)
	}
	t.Parallel()
	out := helper(t, "TestNoStrangersGroupIsEnded", []string{strangerEnv + "=" + build(t, ".")}, "unshare", "-Urpf", "--mount-proc")
	t.Log(out)
}

func strangers(t *testing.T, factory string) {
	if f, err := os.OpenFile("/proc/sys/kernel/ns_last_pid", os.O_WRONLY, 0); err != nil {
		t.Skipf("cannot choose the next number: %v", err)
	} else {
		f.Close()
	}
	pids := filepath.Join(t.TempDir(), "pids")
	// A stderr nobody reads, full: adapter-test -v waits on it.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fd := int(w.Fd())
	syscall.SetNonblock(fd, true)
	for {
		if _, err := syscall.Write(fd, make([]byte, 4096)); err != nil {
			break
		}
	}
	syscall.SetNonblock(fd, false)
	cli := exec.Command(factory, "adapter-test", "-v", "-ready-timeout=1h", "--", "sh", "-c",
		`echo "$$ $PPID" >"$0.tmp"; mv "$0.tmp" "$0"; echo '{"type":"ready","protocol":1}'`, pids)
	cli.Stderr = w
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	cliDone := make(chan error, 1)
	go func() { cliDone <- cli.Wait() }()
	defer cli.Process.Kill()
	var adapterPid, parent int
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(pids); err == nil {
			fmt.Sscan(string(b), &adapterPid, &parent)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the adapter did not start in 10 s")
		}
	}
	numbers := map[string]int{"the adapter's": adapterPid}
	if parent != cli.Process.Pid {
		numbers["its holder's"] = parent
	}
	gone := func(pid int) bool { _, err := os.Stat("/proc/" + strconv.Itoa(pid)); return err != nil }
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if gone(adapterPid) && gone(parent) || parent == cli.Process.Pid && gone(adapterPid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not reaped in 10 s: %v", numbers)
		}
	}
	select {
	case err := <-cliDone:
		t.Fatalf("adapter-test ended before the strangers came: %v", err)
	default:
	}
	type stranger struct {
		cmd  *exec.Cmd
		done chan error
	}
	strangers := map[string]stranger{}
	for what, n := range numbers {
		for try := 0; ; try++ {
			if try == 50 {
				t.Fatalf("could not give a stranger the number %d", n)
			}
			if err := os.WriteFile("/proc/sys/kernel/ns_last_pid", []byte(strconv.Itoa(n-1)), 0); err != nil {
				t.Fatal(err)
			}
			s := exec.Command("sleep", "300")
			s.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			if s.Process.Pid == n {
				st := stranger{s, make(chan error, 1)}
				go func() { st.done <- s.Wait() }()
				defer s.Process.Kill()
				strangers[what] = st
				break
			}
			s.Process.Kill()
			s.Wait()
		}
	}
	time.Sleep(500 * time.Millisecond)
	cli.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-cliDone:
		t.Logf("adapter-test ended: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("adapter-test still runs 20 s after SIGTERM")
	}
	time.Sleep(500 * time.Millisecond)
	for what, s := range strangers {
		select {
		case err := <-s.done:
			t.Errorf("a stranger leading group %d (%s number) was ended: %v", s.cmd.Process.Pid, what, err)
		default:
			t.Logf("a stranger leading group %d (%s number) lives", s.cmd.Process.Pid, what)
		}
	}
}

const heldEnv = "FACTORY_TEST_HELD" // set: this process is the helper; "FACTORY WHICH SIGNAL"

// Review #136 r3 block 2: a start that is held between its fork and its
// exec while adapter-test is ended does not run the adapter after that, or
// leave it. adapter-test runs as a ptrace tracee of a helper, with an
// adapter that marks that it ran and then waits. One start is held at its
// birth (stopped before one instruction of its own, so before its exec):
// "1" adapter-test's start of its first process (1622a0b: the adapter;
// here the holder), "1.1" that process's start of its first (here the
// process that becomes the adapter). "1.1x" holds that process at its
// second exec instead: the adapter's program is loaded and has not run.
// Then the signal goes to adapter-test, and the held start is let go only
// after adapter-test has ended. (1622a0b: the adapter ran after
// adapter-test had ended, and was left.)
func TestAHeldStartIsNotLeft(t *testing.T) {
	if arg := os.Getenv(heldEnv); arg != "" {
		holdAStart(t, strings.Fields(arg))
		return
	}
	factory := build(t, ".")
	for _, which := range []string{"1", "1.1", "1.1x"} {
		for _, sig := range []string{"KILL", "TERM"} {
			t.Run(which+" "+sig, func(t *testing.T) {
				t.Parallel()
				out := helper(t, "TestAHeldStartIsNotLeft", []string{heldEnv + "=" + factory + " " + which + " " + sig})
				t.Log(out)
			})
		}
	}
}

// holdAStart is the helper of TestAHeldStartIsNotLeft: the tracer.
func holdAStart(t *testing.T, arg []string) {
	runtime.LockOSThread() // a tracer is a thread
	factory, which, atExec := arg[0], strings.TrimSuffix(arg[1], "x"), strings.HasSuffix(arg[1], "x")
	var want []int
	for _, s := range strings.Split(which, ".") {
		n, _ := strconv.Atoi(s)
		want = append(want, n)
	}
	sig := map[string]syscall.Signal{"KILL": syscall.SIGKILL, "TERM": syscall.SIGTERM}[arg[2]]
	mark := filepath.Join(t.TempDir(), "mark")
	cli := exec.Command(factory, "adapter-test", "-ready-timeout=1h", "--", "sh", "-c", `echo ran >>"$0"; exec sleep 300`, mark)
	cli.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	if err := cli.Start(); err != nil {
		t.Skipf("cannot trace: %v", err)
	}
	pid := cli.Process.Pid
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, syscall.WALL, nil); err != nil {
		t.Fatal(err)
	}
	if err := syscall.PtraceSetOptions(pid, syscall.PTRACE_O_TRACEFORK|syscall.PTRACE_O_TRACEVFORK|syscall.PTRACE_O_TRACECLONE|syscall.PTRACE_O_TRACEEXEC); err != nil {
		t.Skipf("cannot trace: %v", err)
	}
	syscall.PtraceCont(pid, 0)

	procs := map[int]bool{pid: true}              // processes of the traced tree
	procOf := map[int]int{pid: pid}               // thread -> its process
	line := map[int][]int{pid: {}}                // process -> which start made it (nil: not a start)
	starts, execs := map[int]int{}, map[int]int{} // process -> its starts so far, its execs so far
	born, early := map[int]bool{}, map[int]bool{}
	held, heldStopped := 0, false
	var sent time.Time
	var cliEnd, heldEnd *syscall.WaitStatus
	cont := func(p int, s syscall.Signal) { syscall.PtraceCont(p, int(s)) }

	// serve continues every tracee that stops, but one, for d.
	serve := func(d time.Duration, but int) {
		for end := time.Now().Add(d); time.Now().Before(end); {
			var ws syscall.WaitStatus
			p, err := syscall.Wait4(-1, &ws, syscall.WALL|syscall.WNOHANG, nil)
			if err != nil || p == 0 {
				time.Sleep(500 * time.Microsecond)
				continue
			}
			switch {
			case ws.Exited() || ws.Signaled():
				if p == held {
					heldEnd = &ws
				}
				delete(procs, p)
			case p == but:
			case ws.TrapCause() == syscall.PTRACE_EVENT_FORK || ws.TrapCause() == syscall.PTRACE_EVENT_VFORK:
				if n, err := syscall.PtraceGetEventMsg(p); err == nil {
					procs[int(n)] = true
				}
				cont(p, 0)
			case ws.TrapCause() > 0 || ws.StopSignal() == syscall.SIGSTOP:
				cont(p, 0)
			default:
				cont(p, ws.StopSignal())
			}
		}
	}

	deadline := time.Now().Add(40 * time.Second)
	for cliEnd == nil {
		if time.Now().After(deadline) {
			for p := range procs {
				syscall.Kill(p, syscall.SIGKILL)
			}
			t.Fatalf("not reached in 40 s: starts %v, held %d, signal sent %v", line, held, !sent.IsZero())
		}
		var ws syscall.WaitStatus
		p, err := syscall.Wait4(-1, &ws, syscall.WALL|syscall.WNOHANG, nil)
		if err != nil || p == 0 {
			time.Sleep(500 * time.Microsecond)
			continue
		}
		switch ev := ws.TrapCause(); {
		case ws.Exited() || ws.Signaled():
			if p == pid {
				cliEnd = &ws
			}
			if p == held {
				heldEnd = &ws
			}
			delete(procs, p)
		case ev == syscall.PTRACE_EVENT_FORK || ev == syscall.PTRACE_EVENT_VFORK || ev == syscall.PTRACE_EVENT_CLONE:
			n, _ := syscall.PtraceGetEventMsg(p)
			nw, me := int(n), procOf[p]
			if ev == syscall.PTRACE_EVENT_CLONE && !aStart(nw) {
				procOf[nw] = me // a thread
			} else {
				procOf[nw], procs[nw] = nw, true
				if aStart(nw) { // not the os package's probe of the kernel (its exit signal is 0)
					starts[me]++
					line[nw] = append(slices.Clone(line[me]), starts[me])
					if slices.Equal(line[nw], want) && !atExec {
						held = nw
					}
				}
			}
			born[nw] = true
			if early[nw] { // its first stop came before this event
				delete(early, nw)
				born[nw] = false
				if nw == held {
					heldStopped = true
				} else {
					cont(nw, 0)
				}
			}
			cont(p, 0)
		case ev == syscall.PTRACE_EVENT_EXEC:
			execs[p]++
			if atExec && slices.Equal(line[p], want) && execs[p] == 2 {
				held, heldStopped = p, true // loaded, not run: it stays in this stop
			} else {
				cont(p, 0)
			}
		case ev > 0:
			cont(p, 0)
		case ws.StopSignal() == syscall.SIGSTOP && !born[p] && procOf[p] == 0:
			early[p] = true
		case ws.StopSignal() == syscall.SIGSTOP && born[p]:
			born[p] = false // the first stop of a new tracee
			if p == held {
				heldStopped = true
			} else {
				cont(p, 0)
			}
		default:
			cont(p, ws.StopSignal()) // a signal of the tracee's own
		}
		if heldStopped && sent.IsZero() {
			sent = time.Now()
			syscall.Kill(pid, sig)
		}
	}
	t.Logf("adapter-test ended (%v) %s after SIG%s; start %s was held all that time", *cliEnd, time.Since(sent).Round(time.Millisecond), arg[2], arg[1])
	if atExec {
		serve(time.Second, held)
	}
	if heldEnd == nil {
		if err := syscall.PtraceDetach(held); err != nil {
			t.Logf("the held start (%d) is gone already: %v", held, err)
		}
	} else {
		t.Logf("the held start was ended while held: %v", *heldEnd)
	}
	serve(4*time.Second, 0)
	var left []string
	for p := range procs {
		if st, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p)); err == nil {
			if f := strings.Fields(string(st[strings.LastIndexByte(string(st), ')')+1:])); len(f) > 0 && f[0] != "Z" {
				cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p))
				left = append(left, fmt.Sprintf("%d %s", p, strings.ReplaceAll(string(cmdline), "\x00", " ")))
				syscall.Kill(p, syscall.SIGKILL)
			}
		}
	}
	if _, err := os.Stat(mark); err == nil {
		t.Errorf("the adapter ran after adapter-test had ended")
	}
	if len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

// aStart: the new process p was started to run something (its exit signal
// is SIGCHLD), not Go's probe of the kernel (os.StartProcess's first
// clone, whose exit signal is 0): /proc/p/stat, field 38.
func aStart(p int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p))
	if err != nil {
		return false
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return len(f) > 35 && f[35] == strconv.Itoa(int(syscall.SIGCHLD))
}
