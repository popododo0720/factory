package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
			sigs := make(chan os.Signal, 1)
			if hooked {
				p.interrupts = func() (<-chan os.Signal, func()) { return sigs, func() {} }
			}
			var errs strings.Builder
			var once sync.Once
			e := p.env
			e.stdout = &strings.Builder{}
			e.stderr = writerFunc(func(b []byte) (int, error) {
				if signal {
					once.Do(func() { cancel(); sigs <- os.Interrupt })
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

// Review #73 r1: a signal that has come but not yet reached the command
// when it ends on its own is 130: run takes it after it unhooks.
func TestASignalOnItsWay(t *testing.T) {
	srv, _ := fake(t, http.StatusOK, "application/json", `{"devices":[]}`)
	p := connected(t, srv)
	sigs := make(chan os.Signal, 1)
	p.interrupts = func() (<-chan os.Signal, func()) {
		return sigs, func() { sigs <- os.Interrupt } // it reaches sigs as the signals are unhooked
	}
	if code, _, errs := cli(t, p, "device", "ls"); code != exitInterrupted {
		t.Errorf("exit %d: %s", code, errs)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// Review #73 r1, r2: interrupted once the request has reached the server,
// connect and agent create say what they say when the answer is lost: it
// may have happened. Interrupted before anything went out, they do not.
func TestInterruptedWhileAWriteIsOut(t *testing.T) {
	got := make(chan struct{}, 1)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // then the server sees the client go
		got <- struct{}{}
		<-r.Context().Done()
	}))
	defer hs.Close()
	for _, c := range []struct {
		p    *testProc
		args []string
		says string
	}{
		{testEnv(t), []string{"connect", hs.URL, "--code", "C"}, "the code may be used up"},
		{connected(t, hs.URL), []string{"agent", "create", "k", "--harness", "pi", "--model", "m"}, "the agent may have been made"},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-got; cancel() }()
		if code, _, errs := cliCtx(ctx, c.p, c.args...); code != exitInterrupted || !strings.Contains(errs, c.says) {
			t.Errorf("%v reached: exit %d, stderr %q", c.args, code, errs)
		}
		ctx, cancel = context.WithCancel(context.Background())
		cancel()
		if code, _, errs := cliCtx(ctx, c.p, c.args...); code != exitInterrupted || strings.Contains(errs, c.says) {
			t.Errorf("%v not sent: exit %d, stderr %q", c.args, code, errs)
		}
	}
	select {
	case <-got:
		t.Error("a request that was not to go out reached the server")
	default:
	}
}
