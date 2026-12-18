//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/control"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/proto/adapter"
)

// A stale Tell (control-loop rationale, "낡은 Tell", PR #38 r2 and r3): a
// pass has read turn T Running and has not told it yet when T's abort
// commits and the runner's connection is replaced (it lost the network and
// dialed again while the gateway still held the old socket). The pass then
// tells "turn T" to the run, not to the connection it saw. Tell is keyed by
// the run on purpose; what must hold is that the run converges: T ends once,
// with one turn_end, its outcome domain.OnTurnEnd of the first turn_end
// stored (the stop makes it aborted only if the adapter answers so; one that
// finishes first, or answers the abort with completed, makes it completed),
// and the run lives on
// and runs the next queued turn. The real store, gateway, control loop and
// runner, with the interleaving forced at the pass's Tell.
func TestStaleTellConverges(t *testing.T) {
	for _, tc := range []struct {
		name string
		// pending: the replacing connection's hello is held until the stale
		// Tell is done, so the gateway does not list it yet; else it is
		// listed, and the stale "turn T" is written to it.
		pending bool
		input   string // "wait": the test adapter ends the turn only on abort
		// adapterFirst: the stale Tell returns only once the adapter's own
		// turn_end is stored, so the next pass finds T ended, not Running.
		adapterFirst bool
		want         domain.Outcome
	}{
		{"replacement pending, stop first", true, "wait", false, domain.Aborted},
		{"replacement done, stop first", false, "wait", false, domain.Aborted},
		{"replacement done, adapter first", false, "quick", true, domain.Completed},
		// The stop reaches an adapter that had finished its step and not
		// yet sent its turn_end, and it answers "completed": the outcome is
		// the adapter's, not the stop's. Every line it prints is valid; what
		// a turn that broke the protocol ends as is not this test's (R4).
		{"replacement done, stop first, adapter completes", false, "finish-on-abort", false, domain.Completed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tu, next = domain.TurnID("tu_1"), domain.TurnID("tu_2")
			pod := gateway.Pod{Agent: "ag_1", Run: "pr_9"}
			st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			seedRun(t, st, "lead", pod)
			for _, n := range []struct {
				id    domain.TurnID
				input string
			}{{tu, tc.input}, {next, "next"}} {
				if _, _, err := st.CreateTurn(context.Background(), time.Now(), store.NewTurn{ID: n.id, NewSession: domain.SessionID("se_" + n.id), Agent: pod.Agent,
					From: domain.UserPrincipal("dv_1"), Session: domain.NewSession{}, Input: n.input},
					func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
						return json.RawMessage(`{}`), nil
					}); err != nil {
					t.Fatal(err)
				}
			}
			state := func(id domain.TurnID) domain.TurnState {
				tt, err := st.Turn(context.Background(), id)
				if err != nil {
					t.Error(err)
				}
				return tt.State
			}
			ended := func(id domain.TurnID) bool { _, ok := state(id).(domain.Done); return ok }

			var loop *control.Loop
			rec := &heldHello{Store: st}
			gw := gateway.New(rec, func(_ context.Context, bearer string) (gateway.Pod, error) {
				if bearer != "tok" {
					return gateway.Pod{}, errors.New("unknown token")
				}
				return pod, nil
			}, func() { loop.Wake() })
			srv := httptest.NewServer(gw)
			defer srv.Close()
			px := newCutProxy(t, strings.TrimPrefix(srv.URL, "http://"))
			p := newPod(t, "ws://"+px.addr())

			release := make(chan struct{})
			rn := &staleTell{Gateway: gw}
			rn.before = func(want runnerwire.ToRunner) bool {
				if want.TurnID != string(tu) {
					return false
				}
				if _, err := st.AbortTurn(context.Background(), tu, time.Now(), json.RawMessage(`{}`)); err != nil {
					t.Error(err)
				}
				if tc.pending {
					rec.hold.Store(&release)
				}
				hellos := rec.hellos.Load()
				px.cut()
				until(t, "the runner to dial again", func() bool { return rec.hellos.Load() > hellos })
				if !tc.pending {
					until(t, "the new connection listed", func() bool { _, ok := gw.Connected()[pod.Run]; return ok })
				}
				return true
			}
			rn.after = func() {
				switch {
				case tc.pending:
					close(release)
				case tc.adapterFirst:
					until(t, "the adapter's turn_end stored", func() bool { return ended(tu) })
				default:
					// Until the runner has the stale turn, the next pass's
					// "stop" could replace it unsent: wait, so that this case
					// is the one where the adapter starts an aborted turn.
					until(t, "the adapter to start the stale turn", func() bool { return slices.Contains(p.commands(adapter.CmdTurn), string(tu)) })
				}
			}
			loop = control.New(st, rn, noPods{}, control.Config{Limits: domain.Limits{MaxDepth: 3, MaxChildren: 5, MaxRunningPods: 4, MaxAlwaysOnPods: 1, SleepAfterIdle: time.Hour},
				Log: func(err error) { t.Errorf("pass: %v", err) }})
			st.AfterCommit(loop.Wake)
			ctx, cancel := context.WithCancel(context.Background())
			ran := make(chan struct{})
			go func() { loop.Run(ctx); close(ran) }()
			defer func() { cancel(); <-ran }()

			stopRunner := p.start()
			eventually(t, "both turns to end", func() bool { return ended(tu) && ended(next) })
			if !rn.told.Load() {
				t.Fatal("the scenario did not happen: no pass told the turn")
			}
			if err := stopRunner(); err != nil {
				t.Fatal(err)
			}

			for id, want := range map[domain.TurnID]domain.Outcome{tu: tc.want, next: domain.Completed} {
				if d, _ := state(id).(domain.Done); d.Outcome != want {
					t.Errorf("%s ended %q, want %q", id, d.Outcome, want)
				}
			}
			ends := map[domain.TurnID][]string{}
			for _, e := range adapterRecords(t, st) {
				if e.Type == adapter.EvTurnEnd {
					ends[e.Turn] = append(ends[e.Turn], string(e.Payload))
				}
			}
			for _, id := range []domain.TurnID{tu, next} {
				if len(ends[id]) != 1 {
					t.Errorf("%s turn_end records %q, want one", id, ends[id])
				}
			}
			stopped, _, err := st.EventsAfter(context.Background(), 0, store.EventFilter{Types: []string{"pod_stopped"}}, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(stopped) != 0 {
				t.Errorf("the run was ended: %s", stopped[0].Payload)
			}
			// That the forced order is the one this case names:
			started := slices.Contains(p.commands(adapter.CmdTurn), string(tu))
			aborted := slices.Contains(p.commands(adapter.CmdAbort), string(tu))
			if want := !tc.pending; started != want {
				t.Errorf("adapter started %s: %v, want %v (a pending replacement drops the stale Tell, a done one delivers it)", tu, started, want)
			}
			if want := started && !tc.adapterFirst; aborted != want {
				t.Errorf("adapter told to abort %s: %v, want %v", tu, aborted, want)
			}
		})
	}
}

// staleTell is the gateway as the loop sees it, with before and after run
// around the first "turn" a pass tells that before takes (returns true for).
type staleTell struct {
	*gateway.Gateway
	told   atomic.Bool
	before func(runnerwire.ToRunner) bool
	after  func()
}

func (s *staleTell) Tell(run domain.PodRunID, want runnerwire.ToRunner) {
	first := want.Type == runnerwire.TypeTurn && !s.told.Load() && s.before(want) // one loop: no other Tell runs meanwhile
	s.told.Store(s.told.Load() || first)
	s.Gateway.Tell(run, want)
	if first {
		s.after()
	}
}

// heldHello is the store as the gateway sees it. It counts hellos (a batch
// of no records) and, while hold is set, holds each until it is closed.
type heldHello struct {
	*store.Store
	hellos atomic.Int32
	hold   atomic.Pointer[chan struct{}]
}

func (h *heldHello) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (int64, error) {
	if len(events) == 0 {
		h.hellos.Add(1)
		if c := h.hold.Load(); c != nil {
			<-*c
		}
	}
	return h.Store.AppendAdapterEvents(ctx, agent, run, events)
}

// until is eventually for the loop's goroutine, which must not stop the test.
func until(t *testing.T, what string, ok func() bool) {
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Errorf("timed out waiting for %s", what)
}

type noPods struct{}

func (noPods) EndPodRun(context.Context, domain.PodRunID, domain.TurnID, string) error {
	return errors.New("test: no run ends here")
}

func (noPods) NewPodRun(context.Context, domain.AgentID, string) (domain.PodRunID, string, error) {
	return "", "", errors.New("test: no run is made here")
}

// cutProxy forwards TCP to the gateway. cut closes the runner's side of the
// newest connection and leaves the gateway's side open, as a network that
// dropped: the runner dials again while the gateway still holds the old one.
type cutProxy struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn // the runner's sides, then the gateway's
	last  net.Conn
}

func newCutProxy(t *testing.T, target string) *cutProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	px := &cutProxy{ln: ln}
	t.Cleanup(func() {
		ln.Close()
		px.mu.Lock()
		defer px.mu.Unlock()
		for _, c := range px.conns {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			px.mu.Lock()
			px.conns, px.last = append(px.conns, c, u), c
			px.mu.Unlock()
			go io.Copy(u, c) // neither copy closes the other side
			go io.Copy(c, u)
		}
	}()
	return px
}

func (px *cutProxy) addr() string { return px.ln.Addr().String() }

func (px *cutProxy) cut() {
	px.mu.Lock()
	defer px.mu.Unlock()
	px.last.Close()
}
