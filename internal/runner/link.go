//go:build unix

package runner

import (
	"bytes"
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
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

// The link: one connection at a time.
//
//	dial      Authorization: Bearer Token, within handshakeWait. 401 ->
//	          ErrRunEnded. Anything else
//	          that fails: wait and dial again, 250ms doubling to 30s, with
//	          jitter. The wait goes back to 250ms only when an ack moves
//	          forward, so a server that closes right after every hello is not
//	          hammered.
//	hello     the server speaks first: an ack of the seq S it has stored for
//	          this pod run. With first, last = spool.Bounds():
//	            pod run is not PodRun                   -> ErrWrongPodRun
//	            S < 0                                   -> drop the connection
//	            S > last, or first > 0 and S < first-1  -> ErrSpoolMismatch
//	            else spool.Acked(S); cursor = S
//	          No hello within handshakeWait: drop the connection.
//	send      while the spool has cursor+1: upload the blobs that record
//	          names and the spool still has, then write that message,
//	          cursor++. An upload is PUT /blobs/<sha256> on the runner port
//	          with the same token, within uploadWait, redirects not
//	          followed; a 2xx deletes the spool's file, 401 -> ErrRunEnded,
//	          anything else drops the connection (and the next one tries
//	          again).
//	          Otherwise wait for spool.Wait() or a delta, taking the Wait
//	          channel before reading the spool. A delta carries the last seq
//	          when it was made, and is written only when that is cursor and
//	          last: right after the record it followed, on the connection it
//	          was made for. Else it is dropped, and so is a delta made with
//	          no connection.
//	receive   ack N: spool.Acked(N); N > last -> ErrSpoolMismatch. turn and
//	          stop go to the turn loop, in order. Others are logged.
//	ping      the runner pings too: without it an idle runner behind a dead
//	          route would never dial again, and the server would end the run
//	          as lost.
const (
	dialMin   = 250 * time.Millisecond
	dialMax   = 30 * time.Second
	writeWait = 10 * time.Second
	pingEvery = 30 * time.Second
	pingWait  = 10 * time.Second
	// uploadWait bounds one blob upload: the server's own bound
	// (gateway.blobReadTimeout).
	uploadWait = 5 * time.Minute
)

// handshakeWait bounds the upgrade, and then the hello. A var for the tests.
var handshakeWait = 10 * time.Second

// testBeforeAck, when set, runs in the reader before an ack is applied: a
// test holds it there to see that the link waits for it.
var testBeforeAck func()

// readLimit: a turn carries input and instructions.
const readLimit = adapter.MaxLineBytes + 4<<10

// helloType marks the hello in link.in; it never crosses the wire.
const helloType = "hello"

// delta is a seq-0 message, the connection it was made for and the last
// seq when the adapter printed it.
type delta struct {
	conn, after int64
	msg         []byte
}

type link struct {
	cfg Config
	sp  *spool
	log *log.Logger

	in     chan runnerwire.ToRunner // hello first, then turn and stop
	failed chan struct{}            // closed when run ends on a fatal error; err is then set
	err    error
	deltas chan delta
	done   chan struct{}
	sent   atomic.Int64 // the cursor of the connection; -1 while none
	conn   atomic.Int64 // the number of the connection that is caught up to send deltas; 0 while none
	conns  int64        // connections so far

	wait  time.Duration
	acked int64 // highest ack seen, for the backoff
}

func newLink(cfg Config, sp *spool, logger *log.Logger) *link {
	l := &link{cfg: cfg, sp: sp, log: logger, in: make(chan runnerwire.ToRunner, 16), failed: make(chan struct{}),
		deltas: make(chan delta, 64), done: make(chan struct{})}
	l.sent.Store(-1)
	return l
}

func (l *link) run(ctx context.Context) {
	defer close(l.done)
	for {
		if err := l.connect(ctx); err != nil {
			l.err = err
			close(l.failed)
			return
		}
		l.wait = min(max(2*l.wait, dialMin), dialMax)
		select {
		case <-ctx.Done():
			return
		case <-time.After(l.wait/2 + rand.N(l.wait/2+1)):
		}
	}
}

// connect runs one connection until it breaks. It returns only fatal errors.
func (l *link) connect(ctx context.Context) error {
	dctx, dialed := context.WithTimeout(ctx, handshakeWait)
	c, resp, err := websocket.Dial(dctx, l.cfg.RunnerURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + l.cfg.Token}},
	})
	dialed() // the context bounds the handshake only
	if resp != nil && resp.StatusCode == http.StatusUnauthorized {
		return ErrRunEnded
	}
	if err != nil {
		if ctx.Err() == nil {
			l.log.Printf("runner port: %v", err)
		}
		return nil
	}
	defer c.CloseNow()
	c.SetReadLimit(readLimit)

	hctx, done := context.WithTimeout(ctx, handshakeWait)
	_, data, err := c.Read(hctx)
	done()
	var hello runnerwire.ToRunner
	if err == nil && (json.Unmarshal(data, &hello) != nil || hello.Type != runnerwire.TypeAck || hello.AckSeq < 0) {
		err = fmt.Errorf("first message is not an ack of a seq: %.100s", data)
	}
	if err != nil {
		l.log.Printf("runner port: no hello: %v", err)
		return nil
	}
	if hello.PodRun != l.cfg.PodRun {
		return fmt.Errorf("%w: the hello is for pod run %q, this runner is set up for %q", ErrWrongPodRun, hello.PodRun, l.cfg.PodRun)
	}
	s := hello.AckSeq
	if first, last := l.sp.Bounds(); s > last || (first > 0 && s < first-1) {
		return fmt.Errorf("%w: the server has seq %d stored, the spool holds %d..%d", ErrSpoolMismatch, s, first, last)
	}
	if err := l.sp.Acked(s); err != nil {
		return err
	}
	l.progress(s)
	select {
	case l.in <- runnerwire.ToRunner{Type: helloType}:
	case <-ctx.Done():
		return nil
	}
	return l.session(ctx, c, s)
}

func (l *link) progress(seq int64) {
	if seq > l.acked {
		l.acked, l.wait = seq, 0
	}
}

// session runs one connection. It returns only once its reader and pinger
// have: an ack read on this connection is applied before the link is done,
// so nothing of this runner touches the spool after RunAgent closed it and
// gave up the lock.
func (l *link) session(ctx context.Context, c *websocket.Conn, cursor int64) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fatal := make(chan error, 1)
	// The reader keeps the highest ack in acked and pokes the writer; the
	// poke never blocks, and a poke the writer missed is covered by the next.
	var acked atomic.Int64
	poke := make(chan struct{}, 1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var m runnerwire.ToRunner
			if err := json.Unmarshal(data, &m); err != nil {
				l.log.Printf("runner port: unreadable message: %.100s", data)
				continue
			}
			switch m.Type {
			case runnerwire.TypeAck:
				if _, last := l.sp.Bounds(); m.AckSeq > last {
					fatal <- fmt.Errorf("%w: ack %d, the spool ends at %d", ErrSpoolMismatch, m.AckSeq, last)
					return
				}
				if testBeforeAck != nil {
					testBeforeAck()
				}
				if err := l.sp.Acked(m.AckSeq); err != nil {
					fatal <- err
					return
				}
				for cur := acked.Load(); m.AckSeq > cur && !acked.CompareAndSwap(cur, m.AckSeq); cur = acked.Load() {
				}
				select { // the backoff state belongs to the link goroutine
				case poke <- struct{}{}:
				default:
				}
			case runnerwire.TypeTurn, runnerwire.TypeStop:
				select {
				case l.in <- m:
				case <-ctx.Done():
					return
				}
			default:
				l.log.Printf("runner port: ignoring a %q message", m.Type)
			}
		}
	}()
	go func() {
		defer wg.Done()
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			pctx, done := context.WithTimeout(ctx, pingWait)
			err := c.Ping(pctx)
			done()
			if err != nil {
				cancel()
				return
			}
		}
	}()
	write := func(b []byte) bool {
		wctx, done := context.WithTimeout(ctx, writeWait)
		defer done()
		return c.Write(wctx, websocket.MessageText, b) == nil
	}
	for drained := false; !drained; { // deltas made before this connection caught up are stale
		select {
		case <-l.deltas:
		default:
			drained = true
		}
	}
	l.conns++
	conn := l.conns
	l.sent.Store(cursor)
	l.conn.Store(conn)
	defer func() { l.conn.Store(0); l.sent.Store(-1) }()
	for ctx.Err() == nil {
		grew := l.sp.Wait()
		msg, ok, err := l.sp.Message(cursor + 1)
		if err != nil {
			return err
		}
		if ok {
			if err := l.upload(ctx, msg); errors.Is(err, ErrRunEnded) {
				return err
			} else if err != nil {
				if ctx.Err() == nil {
					l.log.Printf("runner port: %v", err)
				}
				break
			}
			if !write(msg) {
				break
			}
			cursor++
			l.sent.Store(cursor)
			continue
		}
		select {
		case <-ctx.Done():
		case <-grew:
		case <-poke:
			l.progress(acked.Load())
		case d := <-l.deltas:
			if _, last := l.sp.Bounds(); d.conn == conn && d.after == cursor && cursor == last && !write(d.msg) {
				cancel()
			}
		}
	}
	cancel()
	wg.Wait() // the reader has sent its fatal error, if it had one
	select {
	case err := <-fatal:
		return err
	default:
		return nil
	}
}

// upload puts the blobs that record msg names on the server, so that the
// record finds them there: the turn loop moves a record's blobs into the
// spool before it spools the record. A blob the spool no longer has is on
// the server already: the link deletes one only after its upload.
func (l *link) upload(ctx context.Context, msg []byte) error {
	var m runnerwire.FromRunner
	if err := json.Unmarshal(msg, &m); err != nil {
		return fmt.Errorf("spool: a record: %w", err)
	}
	for _, name := range blobsOf(m.Event) {
		if sent, err := l.put(ctx, name); err != nil {
			return err
		} else if !sent {
			continue
		}
		if err := l.sp.Uploaded(name); err != nil {
			return err
		}
	}
	return nil
}

// blobClient does not follow redirects: a 3xx to a PUT has not stored it,
// and a followed one is a GET whose 2xx would pass for the upload.
var blobClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// put uploads blob name from the spool; sent is false when the spool does
// not have it.
func (l *link) put(ctx context.Context, name string) (sent bool, err error) {
	f, err := l.sp.OpenBlob(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("spool blob %s is not a regular file", name)
	}
	u, err := blobURL(l.cfg.RunnerURL, name)
	if err != nil {
		return false, err
	}
	ctx, done := context.WithTimeout(ctx, uploadWait)
	defer done()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, f)
	if err != nil {
		return false, err
	}
	req.ContentLength = fi.Size()
	req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	res, err := blobClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("blob %s: %w", name, err)
	}
	defer res.Body.Close()
	why, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return false, ErrRunEnded
	case res.StatusCode/100 != 2:
		return false, fmt.Errorf("blob %s: %s: %s", name, res.Status, bytes.TrimSpace(why))
	}
	return true, nil
}

// blobURL is where blob name goes: the runner port, http for ws and https
// for wss, at /blobs/<name>.
func blobURL(runnerURL, name string) (string, error) {
	u, err := url.Parse(runnerURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return "", fmt.Errorf("the runner port address %q is not ws:// or wss://", runnerURL)
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = "/blobs/"+name, "", "", ""
	return u.String(), nil
}

// live hands a delta to the connection, or drops it (SPEC §4: deltas may be
// dropped). With no connection it would only go stale.
func (l *link) live(at time.Time, raw []byte) {
	conn := l.conn.Load()
	if conn == 0 {
		return
	}
	b, err := encode(runnerwire.FromRunner{PodRun: l.cfg.PodRun, Seq: 0, At: at, Event: raw})
	if err != nil {
		return
	}
	_, last := l.sp.Bounds()
	select {
	case l.deltas <- delta{conn: conn, after: last, msg: b}:
	default:
	}
}

// flush waits up to d for the connection to have sent every record.
func (l *link) flush(d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, last := l.sp.Bounds(); last == 0 || l.sent.Load() >= last {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
