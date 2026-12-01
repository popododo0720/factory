//go:build !unix

package main

import (
	"net"
	"testing"
)

// closedAddr is an address nothing listens on (closed_unix_test.go keeps
// the port taken; here it is only closed, and another server may take it).
func closedAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}
