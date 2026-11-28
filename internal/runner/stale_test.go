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

// A stale Tell (control-loop rationale, "낡은 Tell", PR #38 r2): a pass has
// read turn T Running and has not told it yet when T's abort commits and the
// runner's connection is replaced (it lost the network and dialed again
// while the gateway still held the old socket). The pass then tells "turn T"
// to the run, not to the connection it saw. Tell is keyed by the run on
// purpose; what must hold is that the run converges: T ends aborted, with
// one turn_end, and the run lives on. The real store, gateway, control loop
// and runner, with the interleaving forced at the pass's Tell.
func TestStaleTellConverges(t *testing.T) {
	for _, tc := range []struct {
		name string
		// pending: the replacing connection's hello is held until the stale
		// Tell is done, so the gateway does not list it yet; else it is
		// listed, and the stale "turn T" is written to it.
		pending bool
	}{{"replacement pending", true}, {"replacement done", false}} {
		t.Run(tc.name, func(t *testing.T) {
			const tu = domain.TurnID("tu_1")
			pod := gateway.Pod{Agent: "ag_1", Run: "pr_9"}
			st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			seedRun(t, st, "lead", pod)
			if _, _, err := st.CreateTurn(context.Background(), time.Now(), store.NewTurn{ID: tu, NewSession: "se_1", Agent: pod.Agent,
				From: domain.UserPrincipal("dv_1"), Session: domain.NewSession{}, Input: "wait"}, // the test adapter waits for abort
				func(domain.Agent, domain.Turn) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }); err != nil {
				t.Fatal(err)
			}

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
			rn.before = func() {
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
			}
			rn.after = func() {
				if tc.pending {
					close(release)
					return
				}
				// Until the runner has the stale turn, the next pass's
				// "stop" could replace it unsent: wait, so that this case
				// is the one where the adapter starts an aborted turn.
				until(t, "the adapter to start the stale turn", func() bool { return slices.Contains(p.commands(adapter.CmdTurn), string(tu)) })
			}
			loop = control.New(st, rn, noPods{}, control.Config{Limits: domain.Limits{MaxDepth: 3, MaxChildren: 5, MaxRunningPods: 4, MaxAlwaysOnPods: 1, SleepAfterIdle: time.Hour},
				Log: func(err error) { t.Errorf("pass: %v", err) }})
			st.AfterCommit(loop.Wake)
			ctx, cancel := context.WithCancel(context.Background())
			ran := make(chan struct{})
			go func() { loop.Run(ctx); close(ran) }()
			defer func() { cancel(); <-ran }()

			stopRunner := p.start()
			eventually(t, "the turn to end", func() bool {
				tt, err := st.Turn(context.Background(), tu)
				if err != nil {
					t.Fatal(err)
				}
				_, done := tt.State.(domain.Done)
				return done
			})
			if !rn.told.Load() {
				t.Fatal("the scenario did not happen: no pass told the turn")
			}
			if err := stopRunner(); err != nil {
				t.Fatal(err)
			}

			tt, err := st.Turn(context.Background(), tu)
			if err != nil {
				t.Fatal(err)
			}
			if d := tt.State.(domain.Done); d.Outcome != domain.Aborted {
				t.Errorf("turn ended %q, want %q", d.Outcome, domain.Aborted)
			}
			var ends []string
			for _, e := range adapterRecords(t, st) {
				if e.Type == adapter.EvTurnEnd {
					ends = append(ends, string(e.Payload))
				}
			}
			if len(ends) != 1 {
				t.Errorf("turn_end records %q, want one", ends)
			}
			stopped, _, err := st.EventsAfter(context.Background(), 0, store.EventFilter{Types: []string{"pod_stopped"}}, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(stopped) != 0 {
				t.Errorf("the run was ended: %s", stopped[0].Payload)
			}
			if started := slices.Contains(p.commands(adapter.CmdTurn), string(tu)); started == tc.pending {
				t.Errorf("adapter started the turn: %v; the pending replacement drops the stale Tell, the done one delivers it", started)
			}
		})
	}
}

// staleTell is the gateway as the loop sees it, with before and after run
// around the first "turn" a pass tells.
type staleTell struct {
	*gateway.Gateway
	told          atomic.Bool
	before, after func()
}

func (s *staleTell) Tell(run domain.PodRunID, want runnerwire.ToRunner) {
	first := want.Type == runnerwire.TypeTurn && s.told.CompareAndSwap(false, true)
	if first {
		s.before()
	}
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
