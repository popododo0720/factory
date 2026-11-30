//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func build(t *testing.T, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if out, err := exec.Command("go", "build", "-o", bin, pkg).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	return bin
}

// interrupt starts cmd in a process group of its own, sends SIGINT to the
// group as a terminal's Ctrl-C does, and returns how cmd ended.
func interrupt(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	time.Sleep(500 * time.Millisecond)
	syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		t.Fatal("still running 10 s after SIGINT")
		return nil
	}
}

// Review #61 r1: Ctrl-C ends a connect that waits for the code (130), and
// an adapter-test that waits for its adapter (the signal ends it, as
// before the CLI took signals). The adapter goes with it: here one that
// ends when its stdin closes, checked by its pid (review #61 r2).
func TestCtrlC(t *testing.T) {
	factory := build(t, ".")
	cmd := exec.Command(factory, "connect", "http://127.0.0.1:1")
	cmd.Env = []string{"FACTORY_CONFIG=" + filepath.Join(t.TempDir(), "c.json")}
	stdin, err := cmd.StdinPipe() // open, never written
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	var ee *exec.ExitError
	if err := interrupt(t, cmd); !errors.As(err, &ee) || ee.ExitCode() != exitInterrupted {
		t.Errorf("connect: %v, want exit %d", err, exitInterrupted)
	}

	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd = exec.Command(factory, "adapter-test", "-ready-timeout=60s", "--", "sh", "-c", `echo $$ > "$0"; exec cat >/dev/null`, pidFile)
	start := time.Now()
	if err := interrupt(t, cmd); err == nil {
		t.Error("adapter-test: exit 0")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("adapter-test took %s to stop", d)
	}
	raw, err := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid == 0 {
		t.Fatalf("the adapter did not start: %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the adapter outlived adapter-test")
		}
	}
}

// Review #61 r2: Ctrl-C ends a command whose output nobody reads (a full
// pipe): 130, not a wait for ever.
func TestCtrlCWithStdoutBlocked(t *testing.T) {
	factory := build(t, ".")
	var list strings.Builder
	list.WriteString(`{"devices":[`)
	for i := range 3000 {
		if i > 0 {
			list.WriteString(",")
		}
		fmt.Fprintf(&list, `{"id":"dv_%d","name":"device number %d","created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z"}`, i, i)
	}
	list.WriteString("]}")
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, list.String()) }))
	defer hs.Close()
	for _, args := range [][]string{{"device", "ls"}, {"device", "ls", "--json"}} {
		cmd := exec.Command(factory, args...)
		cmd.Env = []string{"FACTORY_SERVER_URL=" + hs.URL, "FACTORY_TOKEN=t"}
		out, err := cmd.StdoutPipe() // never read
		if err != nil {
			t.Fatal(err)
		}
		var ee *exec.ExitError
		if err := interrupt(t, cmd); !errors.As(err, &ee) || ee.ExitCode() != exitInterrupted {
			t.Errorf("%v: %v, want exit %d", args, err, exitInterrupted)
		}
		out.Close()
	}
}
