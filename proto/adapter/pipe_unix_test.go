//go:build unix

package adapter

import (
	"io"
	"os"
	"testing"
	"time"
)

// Once the group is gone, stdoutUntilGone puts a past deadline on stdout's
// pipe. What is on the pipe then is still read, and the reading ends with
// it, though a process out of the group holds the pipe open (review #187
// r1: SPEC 1 judges every line on the pipe when the group ends).
func TestStdoutPipeReadsWhatIsOnItOnceCut(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close() // held to the end: a process out of the group
	if err := r.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("stdout's pipe takes no deadline: %v", err)
	}
	const on = "a\n{bad\nno newline"
	if _, err := w.Write([]byte(on)); err != nil {
		t.Fatal(err)
	}
	r.SetReadDeadline(time.Now()) // as stdoutUntilGone does once the group is gone
	type read struct {
		b   []byte
		err error
	}
	done := make(chan read, 1)
	go func() {
		b, err := io.ReadAll(&stdoutPipe{f: r})
		done <- read{b, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || string(got.b) != on {
			t.Fatalf("read %q, %v; want %q, the end", got.b, got.err, on)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reading waits for more once cut: it does not end")
	}
}
