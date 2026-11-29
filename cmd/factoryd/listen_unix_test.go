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

// given is an fd:N for a copy of ln's socket, for serve to take.
func given(t *testing.T, ln *net.TCPListener) string {
	t.Helper()
	f, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return "fd:" + strconv.Itoa(fd)
}

// serveOn runs serve on the two addresses and returns its exit code and
// what it printed, once it exits; it fails the test if serve says it serves.
func serveOn(t *testing.T, api, runner string) (int, string) {
	t.Helper()
	var errb strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // one that serves stops
	defer cancel()
	code := run(ctx, []string{"serve", "--db", filepath.Join(t.TempDir(), "factory.db"), "--api-addr", api, "--runner-addr", runner,
		"--blob-dir", t.TempDir(), "--config", config(t, goodConfig)}, io.Discard, &errb)
	if strings.Contains(errb.String(), " on ") {
		t.Errorf("serve said it serves: %s", errb.String())
	}
	return code, errb.String()
}

func tcpListen(t *testing.T) *net.TCPListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.(*net.TCPListener)
}

// Review #47 r3: a socket that is bound and does not listen is refused,
// before serve says it serves.
func TestServeRefusesASocketThatDoesNotListen(t *testing.T) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		syscall.Close(fd)
		t.Fatal(err)
	}
	if code, out := serveOn(t, given(t, tcpListen(t)), "fd:"+strconv.Itoa(fd)); code == 0 || !strings.Contains(out, "does not listen") {
		t.Errorf("exit %d: %s", code, out)
	}
}

// Review #47 r3: one socket given as both ports is refused: the public API
// and the pods' port would answer on one address. Two copies of it have two
// fd numbers.
func TestServeRefusesOneSocketForBothPorts(t *testing.T) {
	ln := tcpListen(t)
	if code, out := serveOn(t, given(t, ln), given(t, ln)); code == 0 || !strings.Contains(out, "one socket") {
		t.Errorf("exit %d: %s", code, out)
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
