//go:build unix

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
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
	_, port := heldSocket(t)
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// heldSocket is closedAddr's socket: its descriptor and its port on
// 127.0.0.1, closed when the test ends.
func heldSocket(t *testing.T) (fd, port int) {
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
	return fd, sa.(*syscall.SockaddrInet4).Port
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
// binary, told the socket's descriptor number and address: if it has that
// descriptor and it is a socket bound to that address, it inherited it
// (#91 r1: looking over a range of descriptors for the port missed one
// past the range and took another address's socket for it).
func TestClosedAddrIsNotInherited(t *testing.T) {
	if held := os.Getenv("FACTORY_TEST_HELD"); held != "" {
		var fd, port int
		if _, err := fmt.Sscanf(held, "%d 127.0.0.1:%d", &fd, &port); err != nil {
			fmt.Printf("FACTORY_TEST_HELD %q: %v\n", held, err)
			os.Exit(2)
		}
		sa, err := syscall.Getsockname(fd)
		if in, ok := sa.(*syscall.SockaddrInet4); err == nil && ok && in.Addr == [4]byte{127, 0, 0, 1} && in.Port == port {
			fmt.Printf("descriptor %d is the socket on 127.0.0.1:%d\n", fd, port)
			os.Exit(3)
		}
		os.Exit(0)
	}
	fd, port := heldSocket(t)
	child := exec.Command(os.Args[0], "-test.run=^TestClosedAddrIsNotInherited$")
	child.Env = append(os.Environ(), fmt.Sprintf("FACTORY_TEST_HELD=%d 127.0.0.1:%d", fd, port))
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("the child: %v: %s", err, out)
	}
}
