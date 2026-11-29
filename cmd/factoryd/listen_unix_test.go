//go:build unix

package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// serve takes over the listening sockets it is given as fd:N and answers
// on them; once it has stopped, they are still its starter's: their
// addresses are not free for another process.
func TestServeOnGivenSockets(t *testing.T) {
	var lns []net.Listener
	var addrs []string
	for range 2 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		f, err := ln.(*net.TCPListener).File()
		if err != nil {
			t.Fatal(err)
		}
		fd, err := syscall.Dup(int(f.Fd())) // serve closes the one it is given
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		lns, addrs = append(lns, ln), append(addrs, "fd:"+strconv.Itoa(fd))
	}
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"serve", "--db", filepath.Join(t.TempDir(), "factory.db"), "--api-addr", addrs[0], "--runner-addr", addrs[1],
			"--blob-dir", t.TempDir(), "--config", config(t, goodConfig)}, io.Discard, pw)
		pw.Close()
	}()
	lines := bufio.NewReader(pr)
	for i, prefix := range []string{"factoryd: api on ", "factoryd: runner port on "} {
		line, _ := lines.ReadString('\n')
		if got, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); !ok || got != lns[i].Addr().String() {
			t.Fatalf("line %q, want %s%s", line, prefix, lns[i].Addr())
		}
	}
	go io.Copy(io.Discard, lines)
	for _, u := range []string{"http://" + lns[0].Addr().String() + "/api/v1/agents", "http://" + lns[1].Addr().String() + "/"} {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s: %d, want 401", u, resp.StatusCode)
		}
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve exited %d", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}
	for _, ln := range lns {
		if l, err := net.Listen("tcp", ln.Addr().String()); err == nil {
			l.Close()
			t.Errorf("%s was free after the server stopped", ln.Addr())
		}
	}
}

func TestServeRefusesABadFD(t *testing.T) {
	var errb strings.Builder
	code := run(context.Background(), []string{"serve", "--db", filepath.Join(t.TempDir(), "factory.db"), "--api-addr", "fd:x", "--runner-addr", "127.0.0.1:0",
		"--blob-dir", t.TempDir(), "--config", config(t, goodConfig)}, io.Discard, &errb)
	if code == 0 || !strings.Contains(errb.String(), "want fd:N") {
		t.Errorf("exit %d: %s", code, errb.String())
	}
}
