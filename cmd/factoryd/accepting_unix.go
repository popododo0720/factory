//go:build unix

package main

import (
	"errors"
	"net"
	"syscall"
)

// accepting: ln's socket listens. A socket that is only bound is taken by
// net.FileListener as well, and would refuse every connection.
func accepting(ln net.Listener) error {
	sc, ok := ln.(syscall.Conn)
	if !ok {
		return nil
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	var on int
	var gerr error
	if err := rc.Control(func(fd uintptr) { on, gerr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN) }); err != nil {
		return err
	}
	if gerr != nil {
		return gerr
	}
	if on == 0 {
		return errors.New("the socket does not listen")
	}
	return nil
}
