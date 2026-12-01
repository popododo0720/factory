//go:build unix

package main

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

// closedAddr is an address that refuses every connection for the whole
// test: a socket bound to a port and never listening. The port stays
// taken, so no other server (a test's httptest server, another package's)
// can get it, as one did when the port was only closed (a 200 from
// "something that is not factoryd" where the server was down, CI of #82).
// No SO_REUSEADDR: a listener that sets it could still bind a port whose
// socket does not listen if both set it. Close-on-exec, set under
// ForkLock as package net does: a child the test starts (the factory
// binary) must not inherit the socket and hold the port past the test.
func closedAddr(t *testing.T) string {
	t.Helper()
	syscall.ForkLock.RLock()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", sa.(*syscall.SockaddrInet4).Port)
}

// The address refuses a connection, and no listener can take its port
// while the test runs (a closed port could be given to the next one).
func TestClosedAddrStaysRefused(t *testing.T) {
	addr := strings.TrimPrefix(closedAddr(t), "http://")
	if c, err := net.Dial("tcp", addr); err == nil || !errors.Is(err, syscall.ECONNREFUSED) {
		if c != nil {
			c.Close()
		}
		t.Fatalf("dial %s: %v, want connection refused", addr, err)
	}
	if ln, err := net.Listen("tcp", addr); err == nil {
		ln.Close()
		t.Fatalf("listen %s: the port was free", addr)
	}
}

// A child started meanwhile does not inherit the socket: once the test
// that made the address ends, its port is free (#85 r1: a child held it).
func TestClosedAddrIsNotInherited(t *testing.T) {
	var addr string
	var child *exec.Cmd
	t.Run("hold", func(t *testing.T) {
		addr = strings.TrimPrefix(closedAddr(t), "http://")
		child = exec.Command("sleep", "5")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
	})
	defer func() { child.Process.Kill(); child.Wait() }()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen %s after the test that held it: %v (the child holds the socket)", addr, err)
	}
	ln.Close()
}
