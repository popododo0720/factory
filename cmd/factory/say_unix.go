//go:build unix

package main

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// sayChunk is what say writes once the file can take more: POSIX's least
// PIPE_BUF. A pipe that poll calls writable takes that much without
// waiting (Linux: a free page; the BSDs: PIPE_BUF free).
const sayChunk = 512

var errStopped = errors.New("stopped before it was all written")

// say writes s to w unless stop closes first: what w has not taken by then
// is not written, ever (review #162 r2: a write left waiting on a full
// pipe went on after the signal, and the verdict came out once read). A
// file is written only when poll says it takes more, a chunk at a time,
// and stop is looked at before each. Any other writer (no file to poll)
// is written at once. errStopped: stop closed first.
func say(stop <-chan struct{}, w io.Writer, s string) error {
	f, ok := w.(*os.File)
	if !ok {
		_, err := io.WriteString(w, s)
		return err
	}
	// stop, seen by poll: its close ends wake's write end, and wake reads EOF.
	wake, woken, err := os.Pipe()
	if err != nil {
		return err
	}
	defer wake.Close()
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		select {
		case <-stop:
		case <-ended:
		}
		woken.Close()
	}()
	var werr error
	err = control(wake, func(wfd int) error {
		return control(f, func(fd int) error {
			werr = pour(wfd, fd, []byte(s), f.Name())
			return nil
		})
	})
	return errors.Join(err, werr)
}

// control runs do with f's descriptor, which stays open meanwhile.
func control(f *os.File, do func(fd int) error) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var derr error
	if err := raw.Control(func(fd uintptr) { derr = do(int(fd)) }); err != nil {
		return err
	}
	return derr
}

// pour writes b to fd while wake has nothing to read (see say).
func pour(wake, fd int, b []byte, name string) error {
	for len(b) > 0 {
		fds := []unix.PollFd{{Fd: int32(wake), Events: unix.POLLIN}, {Fd: int32(fd), Events: unix.POLLOUT}}
		if _, err := unix.Poll(fds, -1); err == unix.EINTR {
			continue
		} else if err != nil {
			return os.NewSyscallError("poll", err)
		}
		if fds[0].Revents != 0 {
			return errStopped
		}
		n, err := unix.Write(fd, b[:min(len(b), sayChunk)])
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		} else if err != nil {
			return &os.PathError{Op: "write", Path: name, Err: err}
		}
		b = b[n:]
	}
	return nil
}
