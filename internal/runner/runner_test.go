//go:build unix

package runner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/proto/adapter"
)

// A turn's lines arrive numbered from 1 as the adapter printed them, stamped;
// deltas live with seq 0; the adapter's turn_end ends it.
func TestTurnIsRelayed(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "hello <b>"))
	end := srv.waitEnd("tu_1")
	if end.Outcome != adapter.OutcomeCompleted || end.FinalText != "hello <b>" {
		t.Fatalf("turn_end %+v", end)
	}
	want := []string{adapter.EvContext, adapter.EvStepStart, adapter.EvStepEnd, adapter.EvTurnEnd}
	if got := types(srv.events()); !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
	srv.mu.Lock()
	deltas, first := len(srv.deltas), srv.records[0]
	srv.mu.Unlock()
	if deltas != 1 {
		t.Errorf("%d deltas, want 1", deltas)
	}
	if !strings.Contains(string(first.Event), `"system_prompt":"<sys>"`) || first.At.IsZero() {
		t.Errorf("first record %s at %v: the line must pass as printed, stamped", first.Event, first.At)
	}
	srv.noRefusals()
}

// R1: the same turn, told again on the same connection, after a reconnect
// and after a runner restart, reaches the adapter once.
func TestTurnToldAgainRunsOnce(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	stop := p.start()
	srv.tell(turn("tu_1", "a"))
	srv.tell(turn("tu_1", "a"))
	srv.waitEnd("tu_1")
	srv.drop()
	srv.tell(turn("tu_1", "a"))
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	p.start()
	srv.tell(turn("tu_1", "a"))
	srv.tell(turn("tu_2", "b"))
	srv.waitEnd("tu_2")
	if got := p.commands(adapter.CmdTurn); !slices.Equal(got, []string{"tu_1", "tu_2"}) {
		t.Fatalf("adapter got turns %q", got)
	}
	srv.waitEnd("tu_1")
	srv.noRefusals()
}

// R2: stop of a running turn aborts it in the adapter; stop of a turn never
// received ends it at once, and that turn then never runs; stop of an ended
// turn does nothing.
func TestStop(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()

	srv.tell(turn("tu_1", "wait"))
	eventually(t, "step_start", func() bool { return len(srv.events()) == 2 })
	srv.tell(stopTurn("tu_1"))
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeAborted || end.Error != "" {
		t.Fatalf("turn_end %+v", end)
	}

	srv.tell(stopTurn("tu_2"))
	if end := srv.waitEnd("tu_2"); end.Outcome != adapter.OutcomeAborted {
		t.Fatalf("turn_end %+v", end)
	}
	srv.tell(turn("tu_2", "x"))

	n := len(srv.events())
	srv.tell(stopTurn("tu_1"))
	srv.tell(turn("tu_3", "y"))
	srv.waitEnd("tu_3")
	if got := p.commands(adapter.CmdTurn); !slices.Equal(got, []string{"tu_1", "tu_3"}) {
		t.Fatalf("adapter got turns %q", got)
	}
	if got := p.commands(adapter.CmdAbort); !slices.Equal(got, []string{"tu_1"}) {
		t.Fatalf("adapter got aborts %q", got)
	}
	if got := len(srv.events()); got != n+4 { // tu_3's four only
		t.Fatalf("%d records after the stops, want %d", got, n+4)
	}
	srv.noRefusals()
}

// R2: an adapter that does not stop is killed after StopGrace; the turn ends
// aborted, and the next turn runs in a new adapter.
func TestStopKillsAnAdapterThatGoesOn(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "ignore-abort"))
	eventually(t, "step_start", func() bool { return len(srv.events()) == 1 })
	at := time.Now()
	srv.tell(stopTurn("tu_1"))
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeAborted {
		t.Fatalf("turn_end %+v", end)
	}
	if d := time.Since(at); d < p.cfg.StopGrace {
		t.Fatalf("ended after %s, before the grace of %s", d, p.cfg.StopGrace)
	}
	srv.tell(turn("tu_2", "b"))
	if end := srv.waitEnd("tu_2"); end.Outcome != adapter.OutcomeCompleted {
		t.Fatalf("turn_end %+v", end)
	}
}

// R3: an adapter that exits mid-turn gets its turn a failed turn_end from
// the runner, and the next turn starts it again.
func TestAdapterExitMidTurn(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "exit"))
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "adapter exited") {
		t.Fatalf("turn_end %+v", end)
	}
	srv.tell(turn("tu_2", "b"))
	if end := srv.waitEnd("tu_2"); end.Outcome != adapter.OutcomeCompleted {
		t.Fatalf("turn_end %+v", end)
	}
}

// A runner that stops ends its running turn and sends that turn_end.
func TestShutdownEndsTheRunningTurn(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	stop := p.start()
	srv.tell(turn("tu_1", "ignore-abort"))
	eventually(t, "step_start", func() bool { return len(srv.events()) == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if ends := srv.turnEnds("tu_1"); len(ends) != 1 || ends[0].Outcome != adapter.OutcomeFailed || !strings.Contains(ends[0].Error, "runner stopped") {
		t.Fatalf("turn_end %+v", ends)
	}
}

// R3: a runner that starts and finds a received turn without turn_end (the
// last process died) ends it at the first hello: failed, or aborted when it
// was told to stop. An end noted without its record gets that seq.
func TestRestartEndsOpenTurns(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	sp, err := openSpool(p.spool, "pr_9", nil)
	if err != nil {
		t.Fatal(err)
	}
	sp.Received("tu_1")
	sp.Received("tu_2")
	sp.Stop("tu_2")
	sp.Received("tu_3")
	sp.note(turnMark{Turn: "tu_3", End: 1}) // died between the note and the record
	sp.close()

	p.start()
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "runner restarted") {
		t.Fatalf("tu_1 %+v", end)
	}
	if end := srv.waitEnd("tu_2"); end.Outcome != adapter.OutcomeAborted {
		t.Fatalf("tu_2 %+v", end)
	}
	srv.waitEnd("tu_3")
	if got := types(srv.events()); len(got) != 3 || srv.events()[0].TurnID != "tu_3" {
		t.Fatalf("records %+v: tu_3's noted seq 1 first", srv.events())
	}
}

// R4: a line with another turn's id, or one adapter.CheckLine refuses, is
// not sent; the turn ends failed and the next turn runs in a new adapter.
func TestBrokenLineFailsTheTurn(t *testing.T) {
	for _, c := range []struct{ input, rule string }{
		{"wrong-id", adapter.RuleTurnID},
		{"twice", adapter.RuleLineJSON},
	} {
		t.Run(c.input, func(t *testing.T) {
			srv := newFakeServer(t)
			p := newPod(t, srv.url())
			p.start()
			srv.tell(turn("tu_1", c.input))
			if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "adapter broke "+c.rule) {
				t.Fatalf("turn_end %+v", end)
			}
			srv.tell(turn("tu_2", "b"))
			srv.waitEnd("tu_2")
			if got := types(srv.events()); got[0] != adapter.EvTurnEnd {
				t.Fatalf("records %q: the broken line was sent", got)
			}
			srv.noRefusals()
		})
	}
}

// A turn told while another runs (a server bug) fails at once and does not
// reach the adapter.
func TestSecondTurnFails(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "wait"))
	eventually(t, "step_start", func() bool { return len(srv.events()) == 2 })
	srv.tell(turn("tu_2", "b"))
	if end := srv.waitEnd("tu_2"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "server bug") {
		t.Fatalf("turn_end %+v", end)
	}
	if got := p.commands(adapter.CmdTurn); !slices.Equal(got, []string{"tu_1"}) {
		t.Fatalf("adapter got turns %q", got)
	}
}

// An adapter that never prints ready fails the turn waiting for it.
func TestAdapterWithoutReadyFailsTheTurn(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.mode = "no-ready"
	p.cfg.ReadyTimeout = 200 * time.Millisecond
	p.start()
	srv.tell(turn("tu_1", "a"))
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "did not start") {
		t.Fatalf("turn_end %+v", end)
	}
}

// After a reconnect the runner continues from the server's hello: records
// the server lost are sent again, the others are not.
func TestResendFromTheHello(t *testing.T) {
	srv := newFakeServer(t)
	srv.noAck = true
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "a"))
	srv.waitEnd("tu_1")
	srv.mu.Lock()
	srv.records, srv.noAck = srv.records[:2], false // the server lost 3 and 4
	srv.mu.Unlock()
	srv.drop()
	eventually(t, "the resend", func() bool { return len(srv.events()) == 4 })
	srv.mu.Lock()
	sends := slices.Clone(srv.sends)
	srv.mu.Unlock()
	if !slices.Equal(sends, []int64{1, 2, 3, 4, 3, 4}) {
		t.Fatalf("sent %v: want 1..4, then 3, 4 again", sends)
	}
	srv.noRefusals()
}

// The runner sends nothing before the server's hello.
func TestNothingBeforeHello(t *testing.T) {
	early := make(chan error, 1)
	url := newServerFor(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 300*time.Millisecond)
		_, data, err := c.Read(ctx)
		cancel()
		if err == nil {
			early <- errors.New("got " + string(data))
		} else {
			early <- nil
		}
	}))
	p := newPod(t, url)
	sp, _ := openSpool(p.spool, "pr_9", nil)
	sp.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_1","step":1}`))
	sp.close()
	p.start()
	if err := <-early; err != nil {
		t.Fatal(err)
	}
}

// A hello this spool cannot continue from ends the runner: the server has
// more than the spool ever held, or records the spool already dropped are
// missing on the server.
func TestHelloMismatchEndsTheRunner(t *testing.T) {
	for _, c := range []struct {
		name  string
		hello int64
	}{{"server ahead", 9}, {"gap", 0}} {
		t.Run(c.name, func(t *testing.T) {
			srv := newFakeServer(t)
			p := newPod(t, srv.url())
			sp, _ := openSpool(p.spool, "pr_9", nil)
			for range 3 {
				sp.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_1","step":1}`))
			}
			sp.Acked(2) // seq 3 is left
			sp.close()
			srv.hello = func(int64) int64 { return c.hello }
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := RunAgent(ctx, p.config()); !errors.Is(err, ErrSpoolMismatch) {
				t.Fatalf("RunAgent: %v", err)
			}
		})
	}
}

func TestRefusedTokenEndsTheRunner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unknown pod token", http.StatusUnauthorized)
	}))
	defer srv.Close()
	p := newPod(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := RunAgent(ctx, p.config()); !errors.Is(err, ErrRunEnded) {
		t.Fatalf("RunAgent: %v", err)
	}
}

// The reference adapter (proto/adapter/fakeadapter) under the runner: a
// session continues into the next turn.
func TestReferenceAdapter(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fakeadapter")
	if out, err := exec.Command("go", "build", "-o", bin, "../../proto/adapter/fakeadapter").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	t.Setenv(adapter.EnvSessionDir, t.TempDir())
	t.Setenv(adapter.EnvBlobDir, t.TempDir())
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.adapter = []string{bin}
	p.start()
	srv.tell(turn("tu_1", "remember walrus"))
	srv.waitEnd("tu_1")
	srv.tell(turn("tu_2", "what was it?"))
	if end := srv.waitEnd("tu_2"); end.Outcome != adapter.OutcomeCompleted || !strings.Contains(end.FinalText, "walrus") {
		t.Fatalf("turn_end %+v", end)
	}
	srv.noRefusals()
}
