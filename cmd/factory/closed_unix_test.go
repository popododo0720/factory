//go:build unix

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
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

// A child started while the address is held does not inherit its socket
// (#85 r1: a child held the port after the test). The child is this test
// binary: it looks at every descriptor it got for a socket on that port,
// while the parent still holds it, so no other listener can confuse it.
func TestClosedAddrIsNotInherited(t *testing.T) {
	if port := os.Getenv("FACTORY_TEST_HELD_PORT"); port != "" {
		for fd := 3; fd < 1024; fd++ {
			if sa, err := syscall.Getsockname(fd); err == nil {
				if in, ok := sa.(*syscall.SockaddrInet4); ok && strconv.Itoa(in.Port) == port {
					fmt.Printf("descriptor %d is the socket on port %s\n", fd, port)
					os.Exit(3)
				}
			}
		}
		os.Exit(0)
	}
	_, port, err := net.SplitHostPort(strings.TrimPrefix(closedAddr(t), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestClosedAddrIsNotInherited$")
	child.Env = append(os.Environ(), "FACTORY_TEST_HELD_PORT="+port)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("the child: %v: %s", err, out)
	}
}
