//go:build unix

package e2e

import (
	"io"
	"net"
	"testing"
	"time"
)

// Review #47 r1: a connection whose dial is in flight when the server stops
// reaches that server, not one that took its port after it stopped. point("")
// (called before a stop) waits for the dial; after it, the old address is
// never dialed again.
func TestFrontStopWaitsForADial(t *testing.T) {
	serve := func(ln net.Listener, says string) {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				c.Write([]byte(says))
				c.Close()
			}
		}()
	}
	a, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serve(a, "a")
	f := newFront(t)
	f.point(a.Addr().String())
	dialing, release := make(chan struct{}), make(chan struct{})
	dial := f.dial
	f.dial = func(addr string) (net.Conn, error) {
		close(dialing)
		<-release
		return dial(addr)
	}
	read := func() string {
		c, err := net.Dial("tcp", f.ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		b, _ := io.ReadAll(c)
		return string(b)
	}
	first := make(chan string, 1)
	go func() { first <- read() }()
	<-dialing

	pointed := make(chan struct{})
	go func() { f.point(""); close(pointed) }()
	select {
	case <-pointed:
		t.Fatal(`point("") returned while a dial to the old server was in flight`)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-pointed
	if got := <-first; got != "a" {
		t.Errorf("the connection in flight reached %q, want the server that was up", got)
	}

	// The stopped server's port, taken by another.
	addr := a.Addr().String()
	a.Close()
	b, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	serve(b, "b")
	if got := read(); got != "" {
		t.Errorf("after the stop a connection reached %q", got)
	}
}
