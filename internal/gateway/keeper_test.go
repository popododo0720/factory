package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

func TestDeliverBeforeTurnAndDeduplicate(t *testing.T) {
	f := newFixture(t)
	r := f.connect(t)
	eventually(t, "listed", func() bool { return len(f.gw.Connected()) == 1 })
	vu := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	cred1 := runnerwire.ToRunner{
		Type:       runnerwire.TypeCredential,
		LoginID:    "lg_1",
		Credential: json.RawMessage(`{"tok":"c1"}`),
		ValidUntil: &vu,
	}
	turn1 := runnerwire.ToRunner{
		Type:      runnerwire.TypeTurn,
		TurnID:    "tu_1",
		SessionID: "se_1",
		Input:     "hi",
		Model:     "m",
	}

	f.gw.Deliver(pod.Run, cred1)
	f.gw.Tell(pod.Run, turn1)

	nextMsg := func(rn *runner) runnerwire.ToRunner {
		t.Helper()
		m, err := rn.next()
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	got := []runnerwire.ToRunner{nextMsg(r), nextMsg(r)}
	if got[0].Type != runnerwire.TypeCredential || string(got[0].Credential) != `{"tok":"c1"}` {
		t.Fatalf("first message = %+v, want credential", got[0])
	}
	if got[1].Type != runnerwire.TypeTurn || got[1].TurnID != "tu_1" {
		t.Fatalf("second message = %+v, want turn tu_1", got[1])
	}

	cred2 := cred1
	cred2.Credential = json.RawMessage(`{"tok":"c2"}`)
	f.gw.Deliver(pod.Run, cred1)
	gotDupCheck := make(chan runnerwire.ToRunner, 1)
	go func() { gotDupCheck <- nextMsg(r) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case m := <-gotDupCheck:
		t.Fatalf("duplicate Deliver wrote a message: %+v", m)
	default:
	}
	f.gw.Deliver(pod.Run, cred2)
	got2 := <-gotDupCheck
	if got2.Type != runnerwire.TypeCredential || string(got2.Credential) != `{"tok":"c2"}` {
		t.Fatalf("updated credential = %+v", got2)
	}

	r2 := f.connect(t)
	r.gone()
	eventually(t, "r2 listed", func() bool { return len(f.gw.Connected()) == 1 })
	f.gw.Deliver(pod.Run, cred2)
	gotReconn := nextMsg(r2)
	if gotReconn.Type != runnerwire.TypeCredential || string(gotReconn.Credential) != `{"tok":"c2"}` {
		t.Fatalf("reconnected runner did not receive credential: %+v", gotReconn)
	}
}

type fakeKeeperStore struct {
	mu         sync.Mutex
	credCalls  int
	needsCalls int
	lastLogin  domain.LoginID
	lastCred   []byte
	lastValid  time.Time
	lastWhy    string
}

func (s *fakeKeeperStore) SetLoginCredential(_ context.Context, _ time.Time, id domain.LoginID, cred []byte, vu time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credCalls++
	s.lastLogin = id
	s.lastCred = append([]byte(nil), cred...)
	s.lastValid = vu
	return nil
}

func (s *fakeKeeperStore) SetLoginNeedsHuman(_ context.Context, _ time.Time, id domain.LoginID, why string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.needsCalls++
	s.lastLogin = id
	s.lastWhy = why
	return nil
}

func TestKeeperGatewayLifecycle(t *testing.T) {
	st := &fakeKeeperStore{}
	var wakes atomic.Int32
	kgw := NewKeeperGateway(st, func(_ context.Context, bearer string) (domain.Login, error) {
		if bearer != "kt_1" {
			return domain.Login{}, errors.New("bad token")
		}
		return domain.Login{ID: "lg_1", Harness: "pi", Group: "claude"}, nil
	}, func() { wakes.Add(1) })
	srv := httptest.NewServer(kgw)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer bad"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token dial = (%v, %v), want 401", resp, err)
	}

	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer kt_1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()

	if got := kgw.Connected(); !reflect.DeepEqual(got, map[domain.LoginID]bool{"lg_1": true}) {
		t.Fatalf("Connected = %+v, want lg_1=true", got)
	}

	msgCred := `{"type":"credential","credential":{"tok":"x"},"valid_until":"2099-02-01T00:00:00Z"}`
	if err := c.Write(ctx, websocket.MessageText, []byte(msgCred)); err != nil {
		t.Fatal(err)
	}
	msgNeeds := `{"type":"needs_login","why":"reauth"}`
	if err := c.Write(ctx, websocket.MessageText, []byte(msgNeeds)); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		cc, nc := st.credCalls, st.needsCalls
		st.mu.Unlock()
		if cc == 1 && nc == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st.mu.Lock()
	if st.credCalls != 1 || string(st.lastCred) != `{"tok":"x"}` || st.needsCalls != 1 || st.lastWhy != "reauth" {
		t.Fatalf("store state = %+v", st)
	}
	st.mu.Unlock()
	if wakes.Load() < 3 {
		t.Fatalf("wakes = %d, want >= 3", wakes.Load())
	}
	_ = adapter.KeeperCredential

	_ = c.Close(websocket.StatusNormalClosure, "bye")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(kgw.Connected()) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("Connected after close = %+v, want empty", kgw.Connected())
}
