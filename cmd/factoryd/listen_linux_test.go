package main

import (
	"bufio"
	"context"
	"io"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Review #47 r3: a runner port that stops by itself (here: its socket shut
// down from outside, which wakes its accept with an error) ends serve with
// that error, not a server that lives on without it.
func TestServeEndsWhenTheRunnerPortStops(t *testing.T) {
	rln := tcpListen(t)
	pr, pw := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- run(context.Background(), []string{"serve", "--db", filepath.Join(t.TempDir(), "factory.db"), "--api-addr", "127.0.0.1:0", "--runner-addr", given(t, rln),
			"--blob-dir", t.TempDir(), "--config", config(t, goodConfig)}, io.Discard, pw)
		pw.Close()
	}()
	lines := bufio.NewScanner(pr)
	for lines.Scan() && !strings.HasPrefix(lines.Text(), "factoryd: runner port on ") {
	}
	out := make(chan string, 1)
	go func() {
		var b strings.Builder
		for lines.Scan() {
			b.WriteString(lines.Text() + "\n")
		}
		out <- b.String()
	}()
	f, err := rln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Shutdown(int(f.Fd()), syscall.SHUT_RDWR); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if msg := <-out; code == 0 || !strings.Contains(msg, "runner port") {
			t.Errorf("exit %d: %s", code, msg)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve lives on without its runner port")
	}
}
