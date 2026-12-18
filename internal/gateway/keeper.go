package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/proto/adapter"
)

type KeeperAuth func(ctx context.Context, bearer string) (domain.Login, error)

type KeeperStore interface {
	SetLoginCredential(ctx context.Context, now time.Time, id domain.LoginID, cred []byte, validUntil time.Time) error
	SetLoginNeedsHuman(ctx context.Context, now time.Time, id domain.LoginID, why string) error
}

type keeperConn struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type KeeperGateway struct {
	st          KeeperStore
	auth        KeeperAuth
	wake        func()
	now         func() time.Time
	pingEvery   time.Duration
	pingTimeout time.Duration

	mu      sync.Mutex
	conns   map[domain.LoginID]*keeperConn
	serving sync.WaitGroup
}

func NewKeeperGateway(st KeeperStore, auth KeeperAuth, wake func()) *KeeperGateway {
	if wake == nil {
		wake = func() {}
	}
	return &KeeperGateway{
		st:          st,
		auth:        auth,
		wake:        wake,
		now:         time.Now,
		pingEvery:   pingEvery,
		pingTimeout: pingTimeout,
		conns:       map[domain.LoginID]*keeperConn{},
	}
}

func (k *KeeperGateway) Connected() map[domain.LoginID]bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make(map[domain.LoginID]bool, len(k.conns))
	for id := range k.conns {
		out[id] = true
	}
	return out
}

func (k *KeeperGateway) Wait() { k.serving.Wait() }

func (k *KeeperGateway) add(id domain.LoginID, kc *keeperConn) {
	k.mu.Lock()
	old := k.conns[id]
	k.conns[id] = kc
	k.mu.Unlock()
	k.wake()
	if old != nil {
		old.cancel()
		<-old.done
	}
}

func (k *KeeperGateway) remove(id domain.LoginID, kc *keeperConn) {
	k.mu.Lock()
	removed := false
	if k.conns[id] == kc {
		delete(k.conns, id)
		removed = true
	}
	k.mu.Unlock()
	if removed {
		k.wake()
	}
}

func (k *KeeperGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.serving.Add(1)
	defer k.serving.Done()
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		http.Error(w, "no keeper token", http.StatusUnauthorized)
		return
	}
	login, err := k.auth(r.Context(), bearer)
	if err != nil {
		http.Error(w, "unknown keeper token", http.StatusUnauthorized)
		return
	}
	hw := &hijacked{ResponseWriter: w}
	aw := http.ResponseWriter(hw)
	if !canHijack(w) {
		aw = w
	}
	c, err := websocket.Accept(aw, r, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(readLimit)

	ctx, cancel := context.WithCancel(r.Context())
	kc := &keeperConn{
		cancel: func() {
			cancel()
			if hw.conn != nil {
				_ = hw.conn.Close()
			}
		},
		done: make(chan struct{}),
	}
	var work sync.WaitGroup
	defer func() {
		kc.cancel()
		work.Wait()
		_ = c.CloseNow()
		close(kc.done)
		k.remove(login.ID, kc)
	}()

	k.add(login.ID, kc)
	work.Add(1)
	go func() {
		defer work.Done()
		t := time.NewTicker(k.pingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if _, err := k.auth(ctx, bearer); err != nil {
				_ = c.Close(websocket.StatusPolicyViolation, "keeper token revoked")
				return
			}
			pctx, done := context.WithTimeout(ctx, k.pingTimeout)
			err := c.Ping(pctx)
			done()
			if err != nil {
				_ = c.CloseNow()
				return
			}
		}
	}()

	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			_ = c.Close(websocket.StatusPolicyViolation, "text messages only")
			return
		}
		kl, err := adapter.CheckKeeperLine(data)
		if err != nil {
			_ = c.Close(websocket.StatusPolicyViolation, reason(err))
			return
		}
		switch kl.Type {
		case adapter.KeeperCredential:
			vu, err := time.Parse(time.RFC3339, kl.ValidUntil)
			if err != nil {
				_ = c.Close(websocket.StatusPolicyViolation, reason(err))
				return
			}
			if err := k.st.SetLoginCredential(ctx, k.now().UTC(), login.ID, kl.Credential, vu.UTC()); err != nil {
				_ = c.Close(websocket.StatusInternalError, reason(err))
				return
			}
		case adapter.KeeperNeedsLogin:
			if err := k.st.SetLoginNeedsHuman(ctx, k.now().UTC(), login.ID, kl.Why); err != nil {
				_ = c.Close(websocket.StatusInternalError, reason(err))
				return
			}
		}
		k.wake()
	}
}
