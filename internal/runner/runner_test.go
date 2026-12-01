//go:build unix

package runner

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

// A turn's lines arrive numbered from 1 as the adapter printed them, stamped;
// deltas live with seq 0; the adapter's turn_end ends it.
func TestTurnIsRelayed(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.gate(srv)
	p.start()
	srv.tell(turn("tu_1", "pause <b>"))
	end := srv.waitEnd("tu_1")
	if end.Outcome != adapter.OutcomeCompleted || end.FinalText != "pause <b>" {
		t.Fatalf("turn_end %+v", end)
	}
	want := []string{adapter.EvContext, adapter.EvStepStart, adapter.EvStepEnd, adapter.EvTurnEnd}
	if got := types(srv.events()); !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
	srv.mu.Lock()
	order, first := slices.Clone(srv.order), srv.records[0]
	srv.mu.Unlock()
	if !slices.Equal(order, []int64{1, 2, 0, 3, 4}) {
		t.Errorf("received seqs %v, want the delta (0) right after step_start (2)", order)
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
	marks, _ := os.ReadFile(filepath.Join(p.spool, "pr_9", "turns.log"))
	if !strings.Contains(string(marks), "{\"turn\":\"tu_2\",\"stop\":true}\n{\"turn\":\"tu_2\",\"end\":") || strings.Contains(string(marks), "{\"turn\":\"tu_2\"}\n") {
		t.Fatalf("turns.log %q: tu_2 received and stopped in one mark, then its end", marks)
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
	sp.Stop("tu_4")                         // a stop of a turn never received, and nothing after
	sp.close()

	p.start()
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "runner restarted") {
		t.Fatalf("tu_1 %+v", end)
	}
	if end := srv.waitEnd("tu_2"); end.Outcome != adapter.OutcomeAborted {
		t.Fatalf("tu_2 %+v", end)
	}
	srv.waitEnd("tu_3")
	if end := srv.waitEnd("tu_4"); end.Outcome != adapter.OutcomeAborted {
		t.Fatalf("tu_4 %+v", end)
	}
	if got := types(srv.events()); len(got) != 4 || srv.events()[0].TurnID != "tu_3" {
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

// A 401 ends the runner, and the adapter with it; the runner deletes no
// other spool for a server that does not know it.
//
// "ready first": the 401 comes once the adapter is up, which must then be
// reaped. "no ready": the 401 cuts the wait for a ready short.
func TestRefusedTokenEndsTheRunner(t *testing.T) {
	for _, c := range []struct {
		name, mode string
		delay      time.Duration
	}{{"ready first", "ok", 500 * time.Millisecond}, {"no ready", "no-ready", 0}} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(c.delay)
				http.Error(w, "unknown pod token", http.StatusUnauthorized)
			}))
			defer srv.Close()
			p := newPod(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
			p.mode = c.mode
			other, err := openSpool(p.spool, "pr_7", nil)
			if err != nil {
				t.Fatal(err)
			}
			other.close()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			at := time.Now()
			if err := RunAgent(ctx, p.config()); !errors.Is(err, ErrRunEnded) {
				t.Fatalf("RunAgent: %v", err)
			}
			if d := time.Since(at); d > p.cfg.ReadyTimeout/2 {
				t.Fatalf("returned after %s", d)
			}
			if c.mode == "ok" || len(p.pids()) > 0 { // "no ready" may be cut before the adapter wrote its pid
				p.noAdapterLeft()
			}
			if _, err := os.Stat(filepath.Join(p.spool, "pr_7")); err != nil {
				t.Fatalf("pr_7 deleted before any hello: %v", err)
			}
		})
	}
}

// A hello for another pod run (the token is not this pod run's) ends the
// runner before it acks or deletes anything: both spools stay as they were.
func TestWrongPodRunTouchesNoSpool(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	sp, err := openSpool(p.spool, "pr_9", nil)
	if err != nil {
		t.Fatal(err)
	}
	sp.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_1","step":1}`))
	sp.close()
	cfg := p.config()
	cfg.PodRun = "pr_typo"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := RunAgent(ctx, cfg); !errors.Is(err, ErrWrongPodRun) {
		t.Fatalf("RunAgent: %v", err)
	}
	for _, f := range []string{"pr_9/rec/" + recName(1), "pr_typo/turns.log"} {
		if _, err := os.Stat(filepath.Join(p.spool, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// Spools of other pod runs stay, records not sent included: SpoolDir may be
// shared with another agent whose run goes on. Only their own runner sends
// them.
func TestOtherSpoolsStay(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	other, err := openSpool(p.spool, "pr_7", nil)
	if err != nil {
		t.Fatal(err)
	}
	other.Received("tu_7")
	other.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_7","step":1}`))
	other.close()
	stop := p.start()
	srv.tell(turn("tu_1", "a"))
	srv.waitEnd("tu_1")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"pr_7/rec/" + recName(1), "pr_7/turns.log"} {
		if _, err := os.Stat(filepath.Join(p.spool, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	for _, e := range srv.events() {
		if e.TurnID == "tu_7" {
			t.Fatalf("sent pr_7's record: %+v", e)
		}
	}
}

// An adapter that closes stdout before ready, and lives on, fails the turn
// at once and is killed; it cannot hold the runner.
func TestAdapterClosingStdoutFailsTheTurn(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.mode = "close-stdout"
	stop := p.start()
	at := time.Now()
	srv.tell(turn("tu_1", "a"))
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "stdout closed before ready") {
		t.Fatalf("turn_end %+v", end)
	}
	if d := time.Since(at); d > p.cfg.ReadyTimeout {
		t.Fatalf("failed after %s, the ready timeout", d)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	p.noAdapterLeft()
}

// A runner that stops reaps its adapter, also one that closes stdout and
// lives on.
func TestShutdownReapsTheAdapter(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.mode = "linger"
	stop := p.start()
	srv.tell(turn("tu_1", "a"))
	srv.waitEnd("tu_1")
	at := time.Now()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(at); d > 3*p.cfg.ExitGrace+waitDelay {
		t.Fatalf("stopped after %s", d)
	}
	p.noAdapterLeft()
}

// Acks come as fast as the server likes; none of them holds up a turn.
func TestManyAcks(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "a"))
	srv.waitEnd("tu_1")
	for range 2000 {
		srv.tell(runnerwire.ToRunner{Type: runnerwire.TypeAck, AckSeq: 4})
	}
	srv.tell(turn("tu_2", "b"))
	srv.waitEnd("tu_2")
	srv.noRefusals()
}

// An upgrade that never answers is given up after handshakeWait, and dialled
// again.
func TestDialIsBounded(t *testing.T) {
	old := handshakeWait
	handshakeWait = 200 * time.Millisecond
	defer func() { handshakeWait = old }()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c // and never answer
		}
	}()
	p := newPod(t, "ws://"+ln.Addr().String())
	p.start()
	for i := range 2 {
		select {
		case c := <-accepted:
			defer c.Close()
		case <-time.After(5 * time.Second):
			t.Fatalf("%d dials, want 2", i)
		}
	}
}

// A hello with a negative seq is no hello: the connection is dropped, and
// the next one sends the spool.
func TestNegativeHelloIsDropped(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	sp, _ := openSpool(p.spool, "pr_9", nil)
	sp.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_1","step":1}`))
	sp.close()
	n := 0
	srv.hello = func(stored int64) int64 {
		if n++; n == 1 {
			return -1
		}
		return stored
	}
	p.start()
	eventually(t, "record 1", func() bool { return len(srv.events()) == 1 })
	srv.mu.Lock()
	conns := srv.conns
	srv.mu.Unlock()
	if conns < 2 {
		t.Fatalf("%d connections: the negative hello was taken", conns)
	}
}

// A delta made with no connection, queued for one that is gone, or made
// before a record the connection has sent since, is not sent later.
func TestStaleDeltasAreDropped(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	sp, err := openSpool(p.spool, "pr_9", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.close()
	l := newLink(p.config(), sp, log.New(io.Discard, "", 0))
	d := []byte(`{"type":"delta","turn_id":"tu_1","step":1,"channel":"text","text":"x"}`)
	l.live(time.Now(), d) // no connection
	if len(l.deltas) != 0 {
		t.Fatal("a delta with no connection was queued")
	}
	msg, _ := encode(runnerwire.FromRunner{PodRun: "pr_9", At: time.Now(), Event: d})
	l.deltas <- delta{conn: 1, after: 0, msg: msg} // queued before the connection
	ctx, cancel := context.WithCancel(context.Background())
	go l.run(ctx)
	defer func() { cancel(); <-l.done }()
	<-l.in // the hello
	sp.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_1","step":1}`))
	eventually(t, "record 1", func() bool { return len(srv.events()) == 1 })
	conn := l.conn.Load()
	l.deltas <- delta{conn: conn + 1, after: 1, msg: msg} // made for another connection, same cursor
	l.deltas <- delta{conn: conn, after: 0, msg: msg}     // made before record 1
	l.deltas <- delta{conn: conn, after: 1, msg: msg}     // the one that goes
	eventually(t, "the live delta", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return len(srv.deltas) > 0
	})
	time.Sleep(50 * time.Millisecond)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if !slices.Equal(srv.order, []int64{1, 0}) {
		t.Fatalf("received %v, want record 1 and one delta", srv.order)
	}
}

// A gate whose test ends before the delta (here: right after step_start)
// closes the socket it accepted: the adapter reads EOF, not a wait with no
// end (review #118 r1).
func TestGateLeftEarlyCloses(t *testing.T) {
	srv := newFakeServer(t)
	var g net.Conn
	ok := t.Run("ends before the delta", func(st *testing.T) {
		p := newPod(st, srv.url())
		p.gate(srv)
		var err error
		if g, err = dialGate(t, p); err != nil { // t's: open after this subtest
			st.Fatal(err)
		}
		srv.mu.Lock()
		seen := srv.seen
		srv.mu.Unlock()
		seen(2) // step_start reached the server
		b := make([]byte, 1)
		if _, err := io.ReadFull(g, b); err != nil || b[0] != '\n' {
			st.Fatalf("the gate's first line: %q, %v", b, err)
		}
	}) // its cleanup ran
	if !ok { // its own error says why; g, if made, closes as t ends (dialGate)
		return
	}
	b := make([]byte, 1)
	var err error
	eventually(t, "EOF at the gate", func() bool {
		g.SetReadDeadline(time.Now().Add(time.Millisecond)) // a look, not a wait
		_, err = g.Read(b)
		var ne net.Error
		return !errors.As(err, &ne) || !ne.Timeout()
	})
	if err != io.EOF {
		t.Fatalf("after the cleanup the gate read %q, %v; want EOF", b, err)
	}
}

// A gate's cleanup ends while its hook waits in Accept, holding the gate's
// lock, with no adapter dialed: the cleanup closes the listener first, which
// lets the hook go, and only then takes the lock (review #119 r1). The other
// order waits for the lock forever. What the test waits for is gateWaits'.
func TestGateCleanupWhileAccepting(t *testing.T) {
	srv := newFakeServer(t)
	w := newGateWaits()
	accepting := make(chan struct{}, 1)
	go func() {
		w.ended <- t.Run("ends while the hook waits", func(st *testing.T) {
			p := newPod(st, srv.url())
			p.accepting = accepting
			p.gate(srv)
			w.made <- p
			srv.mu.Lock()
			seen := srv.seen
			srv.mu.Unlock()
			close(w.started)
			go func() { seen(2); close(w.hookDone) }() // step_start, and no adapter dials
			<-accepting                                // the hook holds the lock, in Accept
			if os.Getenv(gateBreakEnv) == "after-start" {
				st.Fatal("failed on purpose, the hook in Accept (under test)")
			}
		}) // its cleanup runs here
	}()
	if why := w.wait(); why != "" {
		t.Fatal(why)
	}
}

// gateWaits is what TestGateCleanupWhileAccepting's parent waits for, and
// the one way it waits: twice a failure path waited for something that
// never started, until the package's timeout (review #119 r1, #121 r2).
// The subtest sends or closes each as it gets there.
type gateWaits struct {
	ended    chan bool     // the subtest's result, as it returns
	made     chan *pod     // the gate is made: its listener can be closed
	started  chan struct{} // closed as the hook's goroutine starts
	hookDone chan struct{} // closed as the hook returns
}

func newGateWaits() *gateWaits {
	return &gateWaits{ended: make(chan bool, 1), made: make(chan *pod, 1), started: make(chan struct{}), hookDone: make(chan struct{})}
}

// wait takes the subtest's result first and waits for the hook only once it
// has started. When the subtest does not end within eventually's bound, it
// closes the gate's listener, which lets a hook in Accept go and with it a
// cleanup waiting for the hook's lock, then waits for both. So it returns
// only once nothing the subtest started still runs, with why the run
// failed, or "".
func (w *gateWaits) wait() string {
	var passed bool
	ended := soon(func() bool {
		select {
		case passed = <-w.ended:
			return true
		default:
			return false
		}
	})
	var p *pod
	select {
	case p = <-w.made: // sent before the subtest ends, if at all
	default:
	}
	if !ended {
		if p == nil {
			return "the subtest did not end and made no gate" // nothing here to let go
		}
		p.gateLn.Close()
		<-w.ended
	}
	hookStarted := false
	select {
	case <-w.started:
		hookStarted = true
	default:
	}
	if hookStarted {
		<-w.hookDone // its listener is closed: Accept has returned
	}
	switch {
	case !ended:
		return "the gate's cleanup did not end while its hook waited in Accept: it must close the listener before it takes the lock"
	case !passed && !hookStarted:
		return "the subtest failed before its hook started"
	case !passed:
		return "the subtest failed"
	}
	return ""
}

// Each way TestGateCleanupWhileAccepting can fail ends at once with its own
// diagnosis, not at the package's timeout (review #121 r2): the test binary
// runs it again with one path broken (gateBreakEnv). Its -test.timeout only
// judges a hang.
func TestGateWaitsEndWithTheirDiagnosis(t *testing.T) {
	for _, c := range []struct{ brk, want string }{
		{"setup", "the subtest failed before its hook started"},
		{"after-start", "the subtest failed\n"},
		{"cleanup-order", "the gate's cleanup did not end while its hook waited in Accept"},
	} {
		t.Run(c.brk, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestGateCleanupWhileAccepting$", "-test.count=1", "-test.timeout=1m")
			cmd.Env = append(os.Environ(), gateBreakEnv+"="+c.brk)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(string(out), c.want) ||
				strings.Contains(string(out), "test timed out") || strings.Contains(string(out), "panic:") {
				t.Errorf("broken at %s: %v, want exit 1 and %q:\n%s", c.brk, err, c.want, out)
			}
		})
	}
}

// dialGate's connection stays open while its owner runs and is closed once
// the owner has ended (its cleanup), passed or failed.
func TestDialGateClosesAtItsOwnersEnd(t *testing.T) {
	srv := newFakeServer(t)
	var g net.Conn
	if !t.Run("owner", func(owner *testing.T) {
		p := newPod(owner, srv.url())
		p.gate(srv)
		var err error
		if g, err = dialGate(owner, p); err != nil {
			owner.Fatal(err)
		}
		if err := g.SetReadDeadline(time.Now()); err != nil {
			owner.Fatalf("closed before its owner ended: %v", err)
		}
	}) {
		return
	}
	if _, err := g.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("after its owner ended the connection read %v; want net.ErrClosed", err)
	}
}

// A test makes a gate connection only through dialGate, which closes it as
// its owner ends: a test that dialed the gate itself left the connection
// open when it failed (review #118 r1, #119 r1). The gate's address is
// read in three places only: gate writes it, dialGate dials it, and
// testAdapter, the adapter process, whose connection ends with it.
func TestGateConnectionsAreMadeByDialGate(t *testing.T) {
	files, _ := filepath.Glob("*_test.go")
	src := map[string]string{}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src[name] = string(b)
	}
	for _, at := range gateAddressReads(t, src) {
		t.Errorf("%s: a gate's address is read here: connect with dialGate(owner, p), which closes the connection as owner ends", at)
	}
}

// gateAddressReads is where src (file name: Go source) has a string whose
// value, as the compiler reads it (strconv.Unquote: escapes and raw strings
// too), names the gate's address file, outside the functions that may.
// The value, not the spelling: "\x2egate" is ".gate" (review #121 r2).
func gateAddressReads(t *testing.T, src map[string]string) []string {
	allowed := map[string]bool{"gate": true, "dialGate": true, "testAdapter": true,
		"gateAddressReads": true, "TestGateAddressReadsAreFoundByValue": true} // they name it to find it
	fset := token.NewFileSet()
	var at []string
	for _, name := range slices.Sorted(maps.Keys(src)) {
		f, err := parser.ParseFile(fset, name, src[name], 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, _ := d.(*ast.FuncDecl)
			ast.Inspect(d, func(n ast.Node) bool {
				l, ok := n.(*ast.BasicLit)
				if !ok || l.Kind != token.STRING {
					return true
				}
				v, err := strconv.Unquote(l.Value)
				if err != nil {
					t.Fatalf("%s: %v", fset.Position(l.Pos()), err)
				}
				if strings.Contains(v, ".gate") && (fn == nil || !allowed[fn.Name.Name]) {
					at = append(at, fset.Position(l.Pos()).String())
				}
				return true
			})
		}
	}
	return at
}

// gateAddressReads sees a string's value however it is spelled, and lets
// the functions that may read the address.
func TestGateAddressReadsAreFoundByValue(t *testing.T) {
	src := map[string]string{"x_test.go": "package x\n" +
		"func a(p *pod) { os.ReadFile(p.cmdLog + \".gate\") }\n" +
		"func b(p *pod) { os.ReadFile(p.cmdLog + \"\\x2egate\") }\n" +
		"func c(p *pod) { os.ReadFile(p.cmdLog + `.gate`) }\n" +
		"func d(p *pod) { os.ReadFile(p.cmdLog + \"\\u002egate\") }\n" +
		"var e = \".gate\"\n" +
		"func dialGate(p *pod) { os.ReadFile(p.cmdLog + \".gate\") }\n" +
		"func f(p *pod) { os.ReadFile(p.cmdLog + \".log\") }\n"}
	got := gateAddressReads(t, src)
	want := []string{"x_test.go:2:41", "x_test.go:3:41", "x_test.go:4:41", "x_test.go:5:41", "x_test.go:6:9"}
	if !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}

// A link that is stopped while its reader applies an ack is done only once
// that ack is applied: no runner touches a spool after it gave up the lock.
func TestLinkWaitsForItsAck(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	sp, err := openSpool(p.spool, "pr_9", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.close()
	sp.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_1","step":1}`))
	sp.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_1","step":2}`))
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	testBeforeAck = func() { once.Do(func() { close(held); <-release }) }
	defer func() { testBeforeAck = nil }()
	var released sync.Once
	defer released.Do(func() { close(release) })

	l := newLink(p.config(), sp, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithCancel(context.Background())
	go l.run(ctx)
	select {
	case <-held:
	case <-time.After(15 * time.Second):
		t.Fatal("no ack read")
	}
	cancel()
	select {
	case <-l.done:
		t.Fatal("the link was done while its reader still had an ack to apply")
	case <-time.After(200 * time.Millisecond):
	}
	released.Do(func() { close(release) })
	select {
	case <-l.done:
	case <-time.After(15 * time.Second):
		t.Fatal("the link never finished")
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
