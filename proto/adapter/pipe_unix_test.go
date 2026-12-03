//go:build unix

package adapter

import (
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Once the group is gone, stdoutUntilGone puts a past deadline on stdout's
// pipe. The pipe is then read until it is first found empty, though a
// process out of the group holds it open, and no further (SPEC 1; review
// #187 r1, r2): what was on it at the cut, and what came before it was
// found empty, is read; what comes after is not.
func TestStdoutPipeReadsUntilEmptyOnceCut(t *testing.T) {
	const before, after, late = "a\n{bad\n", "after the cut\n", "after empty\n"
	r, w := cutPipe(t, before)
	if _, err := w.Write([]byte(after)); err != nil { // before the read finds it empty
		t.Fatal(err)
	}
	s := &stdoutPipe{f: r}
	if got := readAll(t, s); got != before+after {
		t.Fatalf("read %q, want %q, the end", got, before+after)
	}
	if _, err := w.Write([]byte(late)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Read(make([]byte, 64)); n != 0 || err != io.EOF {
		t.Fatalf("a read after the end: %d bytes, %v; want 0, EOF", n, err)
	}
	b := make([]byte, 64) // still on the pipe, unread
	if n, err := r.Read(b); err != nil || string(b[:n]) != late {
		t.Fatalf("the pipe holds %q, %v; want %q", b[:n], err, late)
	}
}

// What is on the pipe when it is cut is read whole, also its last line
// without a newline.
func TestStdoutPipeReadsWhatIsOnItOnceCut(t *testing.T) {
	const on = "a\n{bad\nno newline"
	r, _ := cutPipe(t, on)
	if got := readAll(t, &stdoutPipe{f: r}); got != on {
		t.Fatalf("read %q, want %q, the end", got, on)
	}
}

// TestDrainUntilStates verifies the non-trivial boundary combinations of
// exited, gone, lines, and deadline in drainUntil and stop.
func TestDrainUntilStates(t *testing.T) {
	newSyntheticProc := func(t *testing.T, c *checker) *proc {
		t.Helper()
		mkPipe := func() (*os.File, *os.File) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { r.Close(); w.Close() })
			return r, w
		}
		inR, inW := mkPipe()
		outR, outW := mkPipe()
		errR, errW := mkPipe()
		_ = inR
		_ = outW
		_ = errW
		gone := make(chan struct{})
		var once sync.Once
		return &proc{
			c:      c,
			stdin:  inW,
			outR:   outR,
			errR:   errR,
			lines:  make(chan item),
			quit:   make(chan struct{}),
			exited: make(chan struct{}),
			gone:   gone,
			cut:    true,
			end:    func() { once.Do(func() { close(gone) }) },
		}
	}

	t.Run("exited and gone closed, lines still open at deadline -> exitedStdoutOpen", func(t *testing.T) {
		c := &checker{}
		p := newSyntheticProc(t, c)
		close(p.exited)
		p.end()
		if got := c.drainUntil(p, time.Now().Add(40*time.Millisecond)); got != exitedStdoutOpen {
			t.Fatalf("drainUntil = %v, want %v (exitedStdoutOpen)", got, exitedStdoutOpen)
		}
	})

	t.Run("lines closed while exited and gone open -> stdoutClosed", func(t *testing.T) {
		c := &checker{}
		p := newSyntheticProc(t, c)
		close(p.lines)
		if got := c.drainUntil(p, time.Now().Add(40*time.Millisecond)); got != stdoutClosed {
			t.Fatalf("drainUntil = %v, want %v (stdoutClosed)", got, stdoutClosed)
		}
	})

	t.Run("lines and exited closed while gone open -> exitedGroupOpen", func(t *testing.T) {
		c := &checker{}
		p := newSyntheticProc(t, c)
		close(p.lines)
		close(p.exited)
		if got := c.drainUntil(p, time.Now().Add(40*time.Millisecond)); got != exitedGroupOpen {
			t.Fatalf("drainUntil = %v, want %v (exitedGroupOpen)", got, exitedGroupOpen)
		}
	})

	t.Run("lines, exited, and gone all closed -> ended", func(t *testing.T) {
		c := &checker{}
		p := newSyntheticProc(t, c)
		close(p.lines)
		close(p.exited)
		p.end()
		if got := c.drainUntil(p, time.Now().Add(40*time.Millisecond)); got != ended {
			t.Fatalf("drainUntil = %v, want %v (ended)", got, ended)
		}
	})

	t.Run("stop catches early stdout close before stdin closes", func(t *testing.T) {
		opt := Options{ExitTimeout: 150 * time.Millisecond}
		opt.defaults()
		c := &checker{opt: opt}
		p := newSyntheticProc(t, c)
		close(p.lines)
		c.stop(p)
		if len(c.vs) != 1 || c.vs[0].Rule != RuleProcessExit || !strings.Contains(c.vs[0].Detail, "adapter closed stdout before stdin closed") {
			t.Fatalf("violations = %v, want one %s (adapter closed stdout before stdin closed)", c.vs, RuleProcessExit)
		}
	})
}

// cutPipe is a pipe holding on, cut as stdoutUntilGone cuts stdout's; its
// write end stays open to the test's end, as a process out of the group
// may hold it.
func cutPipe(t *testing.T, on string) (r, w *os.File) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	if err := r.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("stdout's pipe takes no deadline: %v", err)
	}
	if _, err := w.Write([]byte(on)); err != nil {
		t.Fatal(err)
	}
	r.SetReadDeadline(cutDeadline)
	return r, w
}

// readAll reads s to its end; it fails the test if that does not come.
func readAll(t *testing.T, s *stdoutPipe) string {
	t.Helper()
	type read struct {
		b   []byte
		err error
	}
	done := make(chan read, 1)
	go func() {
		b, err := io.ReadAll(s)
		done <- read{b, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("read %q, then %v", got.b, got.err)
		}
		return string(got.b)
	case <-time.After(5 * time.Second):
		t.Fatal("the reading waits for more once cut: it does not end")
		return ""
	}
}
