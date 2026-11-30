package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// Review #62 r1: the exit code is decided after the error is printed. A
// context that ends while stderr takes the error (a signal that came then)
// is 130, not the error's code (4 here: unavailable). Without a signal the
// error's code stands. In both ways run can go: interrupts hooked or not.
func TestTheCodeIsDecidedAfterPrinting(t *testing.T) {
	srv, _ := fake(t, http.StatusServiceUnavailable, "application/json", `{"error":{"code":"unavailable","message":"busy"}}`)
	for _, hooked := range []bool{false, true} {
		for _, signal := range []bool{false, true} {
			ctx, cancel := context.WithCancel(context.Background())
			p := connected(t, srv)
			if hooked {
				p.interrupts = func(c context.Context) (context.Context, context.CancelFunc) { return c, func() {} }
			}
			var errs strings.Builder
			var once sync.Once
			e := p.env
			e.stdout = &strings.Builder{}
			e.stderr = writerFunc(func(b []byte) (int, error) {
				if signal {
					once.Do(cancel)
				}
				return errs.Write(b)
			})
			want := exitNoAnswer
			if signal {
				want = exitInterrupted
			}
			if code := run(ctx, []string{"device", "ls"}, e); code != want || !strings.Contains(errs.String(), "unavailable: busy") {
				t.Errorf("hooked %v, signal %v: exit %d, want %d; stderr %q", hooked, signal, code, want, errs.String())
			}
			cancel()
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
