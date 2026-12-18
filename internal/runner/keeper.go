//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

type KeeperConfig struct {
	RunnerURL string
	Token     string
	LoginID   string
	Keeper    []string
	Log       io.Writer
	ExitGrace time.Duration
}

type keeperState struct {
	mu     sync.Mutex
	queue  [][]byte
	last   []byte
	notify chan struct{}
}

func (k *keeperState) push(b []byte) {
	k.mu.Lock()
	k.last = b
	k.queue = append(k.queue, b)
	k.mu.Unlock()
	select {
	case k.notify <- struct{}{}:
	default:
	}
}

func (k *keeperState) seedReconnect() {
	k.mu.Lock()
	if len(k.queue) == 0 && len(k.last) > 0 {
		k.queue = append(k.queue, k.last)
	}
	k.mu.Unlock()
}

func (k *keeperState) next() ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.queue) == 0 {
		return nil, false
	}
	return k.queue[0], true
}

func (k *keeperState) acked() {
	k.mu.Lock()
	if len(k.queue) > 0 {
		k.queue = k.queue[1:]
	}
	k.mu.Unlock()
}

func RunKeeper(ctx context.Context, cfg KeeperConfig) error {
	if !adapter.ValidID(cfg.LoginID) {
		return fmt.Errorf("runner: login id %q is not an id", cfg.LoginID)
	}
	if cfg.Token == "" {
		return errors.New("runner: keeper token is empty")
	}
	if len(cfg.Keeper) == 0 || cfg.Keeper[0] == "" {
		return errors.New("runner: keeper command is empty")
	}
	target, err := keeperURL(cfg.RunnerURL)
	if err != nil {
		return err
	}
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	cfg.ExitGrace = orDefault(cfg.ExitGrace, 10*time.Second)
	logger := log.New(cfg.Log, "factory-runner: ", log.LstdFlags)

	state := &keeperState{notify: make(chan struct{}, 1)}
	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()
	wsFailed := make(chan error, 1)
	wsDone := make(chan struct{})
	go func() {
		defer close(wsDone)
		if err := runKeeperLink(wsCtx, target, cfg.Token, state, logger); err != nil {
			wsFailed <- err
		}
	}()

	var (
		ch   *child
		wait time.Duration
	)
	reap := func(d time.Duration) {
		if ch != nil {
			ch.reap(d)
			ch = nil
		}
	}
	defer func() {
		reap(cfg.ExitGrace)
		wsCancel()
		<-wsDone
	}()

	for {
		if ch == nil {
			c, err := startChild(cfg.Keeper, "", "", "", cfg.Log)
			if err != nil {
				logger.Printf("keeper start: %v", err)
				wait = backoffSleep(ctx, wait, wsFailed)
				if ctx.Err() != nil {
					return nil
				}
				continue
			}
			ch = c
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-wsFailed:
			return err
		case l, ok := <-ch.lines:
			if !ok {
				logger.Printf("keeper exited (%s); restarting", exitText(ch.exit))
				reap(0)
				wait = backoffSleep(ctx, wait, wsFailed)
				if ctx.Err() != nil {
					return nil
				}
				select {
				case err := <-wsFailed:
					return err
				default:
				}
				continue
			}
			if l.err != nil {
				logger.Printf("keeper stdout: %v; restarting", l.err)
				ch.discard()
				ch = nil
				wait = backoffSleep(ctx, wait, wsFailed)
				continue
			}
			kl, err := adapter.CheckKeeperLine(l.raw)
			if err != nil {
				logger.Printf("keeper invalid line: %v; restarting", err)
				ch.discard()
				ch = nil
				wait = backoffSleep(ctx, wait, wsFailed)
				continue
			}
			rep := runnerwire.KeeperReport{
				Type:       kl.Type,
				Credential: kl.Credential,
				ValidUntil: kl.ValidUntil,
				Why:        kl.Why,
			}
			b, err := json.Marshal(rep)
			if err != nil {
				return err
			}
			wait = 0
			state.push(b)
		}
	}
}

func keeperURL(runnerURL string) (string, error) {
	u, err := url.Parse(runnerURL)
	if err != nil {
		return "", fmt.Errorf("runner: invalid runner URL: %w", err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" || u.Hostname() == "" {
		return "", fmt.Errorf("runner: runner URL %q must be ws:// or wss://", runnerURL)
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = "/keeper", "", "", ""
	return u.String(), nil
}

func backoffSleep(ctx context.Context, prev time.Duration, fatal <-chan error) time.Duration {
	next := min(max(2*prev, dialMin), dialMax)
	d := next/2 + rand.N(next/2+1)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case err := <-fatal:
		_ = err
	case <-t.C:
	}
	return next
}

func runKeeperLink(ctx context.Context, target, token string, state *keeperState, logger *log.Logger) error {
	var wait time.Duration
	for {
		connected, err := connectKeeperOnce(ctx, target, token, state, logger)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			wait = 0
		}
		wait = min(max(2*wait, dialMin), dialMax)
		t := time.NewTimer(wait/2 + rand.N(wait/2+1))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

func connectKeeperOnce(ctx context.Context, target, token string, state *keeperState, logger *log.Logger) (bool, error) {
	dctx, dialed := context.WithTimeout(ctx, handshakeWait)
	c, resp, err := websocket.Dial(dctx, target, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	dialed()
	if resp != nil && resp.StatusCode == http.StatusUnauthorized {
		return false, ErrRunEnded
	}
	if err != nil {
		if ctx.Err() == nil {
			logger.Printf("keeper link: %v", err)
		}
		return false, nil
	}
	defer c.CloseNow()
	c.SetReadLimit(readLimit)

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			if _, _, err := c.Read(sctx); err != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-t.C:
			}
			pctx, done := context.WithTimeout(sctx, pingWait)
			err := c.Ping(pctx)
			done()
			if err != nil {
				cancel()
				return
			}
		}
	}()

	state.seedReconnect()
	for sctx.Err() == nil {
		msg, ok := state.next()
		if ok {
			wctx, done := context.WithTimeout(sctx, writeWait)
			err := c.Write(wctx, websocket.MessageText, msg)
			done()
			if err != nil {
				cancel()
				break
			}
			state.acked()
			continue
		}
		select {
		case <-sctx.Done():
		case <-state.notify:
		}
	}
	cancel()
	wg.Wait()
	return true, nil
}
