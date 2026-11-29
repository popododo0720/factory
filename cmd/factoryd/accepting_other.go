//go:build !unix

package main

import "net"

// accepting: net.FileListener takes no socket here (fd:N is for unix).
func accepting(net.Listener) error { return nil }
