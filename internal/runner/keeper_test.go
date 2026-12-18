//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

func TestAgentWritesCredentialFile(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	credPath := filepath.Join(t.TempDir(), "creds", "credential.json")
	p.cfg.CredentialFile = credPath
	p.start()

	wantCred := `{"access_token":"tok_123"}`
	srv.tell(runnerwire.ToRunner{
		Type:       runnerwire.TypeCredential,
		LoginID:    "lg_1",
		Credential: json.RawMessage(wantCred),
	})
	eventually(t, "credential file written", func() bool {
		b, err := os.ReadFile(credPath)
		return err == nil && string(b) == wantCred
	})
	info, err := os.Stat(credPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("credential mode = %o, want 0600", mode)
	}

	srv.tell(turn("tu_1", "after cred"))
	end := srv.waitEnd("tu_1")
	if end.Outcome != adapter.OutcomeCompleted {
		t.Fatalf("turn after credential failed: %+v", end)
	}
	srv.noRefusals()
}

func TestRunKeeperStreamsAndReconnects(t *testing.T) {
	var (
		mu      sync.Mutex
		conns   int
		reports []runnerwire.KeeperReport
		curConn *websocket.Conn
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/keeper" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer ktok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns++
		curConn = c
		mu.Unlock()
		defer func() {
			c.CloseNow()
			mu.Lock()
			if curConn == c {
				curConn = nil
			}
			mu.Unlock()
		}()
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var rep runnerwire.KeeperReport
			if err := json.Unmarshal(data, &rep); err != nil {
				t.Errorf("bad keeper report: %v", err)
				return
			}
			mu.Lock()
			reports = append(reports, rep)
			mu.Unlock()
		}
	}))
	defer srv.Close()

	wsURL := "ws" + srv.URL[len("http"):]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	script := `printf '{"type":"needs_login","why":"expired"}\n'; sleep 0.05; printf '{"type":"credential","credential":{"tok":"v2"},"valid_until":"2099-01-01T00:00:00Z"}\n'; exec sleep 30`
	done := make(chan error, 1)
	go func() {
		done <- RunKeeper(ctx, KeeperConfig{
			RunnerURL: wsURL,
			Token:     "ktok",
			LoginID:   "lg_1",
			Keeper:    []string{"/bin/sh", "-c", script},
			Log:       &syncBuf{},
			ExitGrace: time.Second,
		})
	}()

	eventually(t, "initial 2 reports", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reports) >= 2
	})

	mu.Lock()
	c := curConn
	mu.Unlock()
	if c != nil {
		c.Close(websocket.StatusGoingAway, "drop")
	}

	eventually(t, "reconnect and resend last report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return conns >= 2 && len(reports) >= 3
	})

	mu.Lock()
	got := append([]runnerwire.KeeperReport(nil), reports...)
	mu.Unlock()
	if got[0].Type != adapter.KeeperNeedsLogin || got[0].Why != "expired" {
		t.Fatalf("first report = %+v", got[0])
	}
	if got[1].Type != adapter.KeeperCredential || string(got[1].Credential) != `{"tok":"v2"}` {
		t.Fatalf("second report = %+v", got[1])
	}
	last := got[len(got)-1]
	if last.Type != adapter.KeeperCredential || string(last.Credential) != `{"tok":"v2"}` {
		t.Fatalf("resent report = %+v", last)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunKeeper returned %v, want nil", err)
		}
	case <-time.After(waitBound):
		t.Fatal("RunKeeper did not stop on cancel")
	}
}

func TestRunKeeperExitsOn401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	wsURL := "ws" + srv.URL[len("http"):]
	err := RunKeeper(context.Background(), KeeperConfig{
		RunnerURL: wsURL,
		Token:     "bad",
		LoginID:   "lg_1",
		Keeper:    []string{"/bin/sh", "-c", "sleep 30"},
		Log:       &syncBuf{},
		ExitGrace: 200 * time.Millisecond,
	})
	if !errors.Is(err, ErrRunEnded) {
		t.Fatalf("RunKeeper err = %v, want ErrRunEnded", err)
	}
}
