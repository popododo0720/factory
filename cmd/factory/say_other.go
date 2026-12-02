//go:build !unix

package main

import "io"

// say writes s to w aside and returns when it is written or stop closes.
// Here a write that waits is not taken back: what it holds may still come
// out after stop (say_unix.go does not let it).
func say(stop <-chan struct{}, w io.Writer, s string) error {
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, s)
		written <- err
	}()
	select {
	case err := <-written:
		return err
	case <-stop:
		return nil
	}
}
