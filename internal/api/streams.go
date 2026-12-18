package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
)

// Stream and Follow (Shared 2026-11-26-send-stream, B2). The database is the
// queue: no record is held in memory between streams. Each stream keeps one
// cursor, the id to read after, reads a page of records after it, and when
// there are none waits for Wake (the store's AfterCommit), a timed pass, a
// keepalive, its end, or the server's.

const (
	// recordPage is how many records one read returns at most (the store
	// also ends a page at 1 MiB of payloads).
	recordPage = 32
	// writeWithin: a stream that cannot write one event in this time is
	// closed. Its client comes back with Last-Event-ID.
	writeWithin = 10 * time.Second
)

// Read again this often without a Wake: another process (a factoryd command
// on the same file) wakes no one. Keepalive: a comment line after this long
// without writing, shorter than an ingress's usual idle limit (60 s).
// Variables so tests can shorten them.
var (
	pollEvery      = time.Second
	keepAliveEvery = 15 * time.Second
)

// maxTypes is how many names ?types may hold: each is one bound value of
// the store's read.
const maxTypes = 32

// feed is what wakes and ends the streams of a Service. closed is done once
// the server shuts down.
type feed struct {
	mu      sync.Mutex
	changed chan struct{}
	closed  context.Context
	close   context.CancelFunc
}

func newFeed() feed {
	ctx, cancel := context.WithCancel(context.Background())
	return feed{changed: make(chan struct{}), closed: ctx, close: cancel}
}

// Changed returns a channel that is closed at the next Wake. A stream takes
// it BEFORE it reads, so that a commit between the read and the wait is not
// lost.
func (s *Service) Changed() <-chan struct{} {
	s.feed.mu.Lock()
	defer s.feed.mu.Unlock()
	return s.feed.changed
}

// Wake tells every open stream to read again. Never blocks; it is the
// store's AfterCommit.
func (s *Service) Wake() {
	s.feed.mu.Lock()
	close(s.feed.changed)
	s.feed.changed = make(chan struct{})
	s.feed.mu.Unlock()
}

// CloseStreams ends every open stream: the server is shutting down
// (http.Server.RegisterOnShutdown). Shutdown does not wait for a stream to
// end on its own. Safe to call more than once.
func (s *Service) CloseStreams() { s.feed.close() }

// RecordQuery asks for the records after After that the caller may see,
// or, with Back, those below Before (0: from the newest), newest first
// (GET /records?before=, rationale 4-8).
type RecordQuery struct {
	After  int64
	Before int64
	Back   bool
	Turn   domain.TurnID   // "" = of every agent (Follow); set = that turn's (Stream)
	Agents *store.AgentSet // nil = any; else its agents', up to its AsOf (Service.AgentSet)
	Types  []string        // empty = all
}

// Records is one page: up to limit records after q.After that pass
// domain.CanSeeRecord, in id order (with q.Back: below q.Before, newest
// first), and next, where to read on. The one read
// rule of Stream, Follow and GET /records. The human only for now, who may
// see every record, so the World it is checked against is empty; an agent's
// read brings the tree.
func (s *Service) Records(ctx context.Context, by domain.Principal, q RecordQuery, limit int) ([]domain.Event, int64, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return nil, 0, err
	}
	if !isUser {
		if q.Turn != "" {
			if _, err := s.Turn(ctx, by, q.Turn); err != nil {
				return nil, 0, err
			}
		} else if q.Agents == nil {
			set, err := s.AgentSet(ctx, by, caller, true)
			if err != nil {
				return nil, 0, err
			}
			q.Agents = set
		}
	}
	read, from := s.st.EventsAfter, q.After
	if q.Back {
		read, from = s.st.EventsBefore, q.Before
	}
	evs, next, err := read(ctx, from, store.EventFilter{Turn: q.Turn, Agents: q.Agents, Types: q.Types}, limit)
	if err != nil {
		return nil, 0, err
	}
	out := evs[:0]
	var world domain.World
	if !isUser {
		ids := make([]domain.AgentID, 0, len(evs)+1)
		ids = append(ids, caller)
		agents := map[domain.AgentID]domain.Agent{}
		for _, e := range evs {
			if e.Agent != "" {
				ids = append(ids, e.Agent)
				agents[e.Agent] = domain.Agent{ID: e.Agent}
			}
		}
		tree, err := s.st.AgentAncestry(ctx, ids...)
		if err != nil {
			return nil, 0, err
		}
		world = domain.World{Tree: tree, Agents: agents}
	}
	for _, e := range evs {
		if domain.CanSeeRecord(by, e, world) {
			out = append(out, e)
		}
	}
	return out, next, nil
}

// LastRecord is the newest record id: where a Follow without Last-Event-ID
// starts.
func (s *Service) LastRecord(ctx context.Context, by domain.Principal) (int64, error) {
	if _, _, err := callerPrincipal(by); err != nil {
		return 0, err
	}
	return s.st.LastEventID(ctx)
}

// ---- HTTP ------------------------------------------------------------------------

// GET /api/v1/turns/{id}/stream: the records of one turn, from the first
// (or after Last-Event-ID); closed once the turn is done and all is sent.
func (h *handler) streamTurn(w http.ResponseWriter, r *http.Request) {
	h.stream(w, r, domain.TurnID(r.PathValue("id")))
}

// GET /api/v1/follow: every record the caller may see, from now (or after
// Last-Event-ID), filtered by ?types=a,b. Never ends on its own.
func (h *handler) follow(w http.ResponseWriter, r *http.Request) { h.stream(w, r, "") }

// stream is the one handler of both. Everything that can fail is checked
// before the first byte, and answered as an ErrorResponse.
func (h *handler) stream(w http.ResponseWriter, r *http.Request, turn domain.TurnID) {
	// A GET has no body. One that declares a body is refused without
	// waiting for it: the server would read it, to reuse the connection,
	// before it answers, where neither the stream's end nor the server's
	// shutdown would stop it. So the read fails at once and the connection
	// closes.
	if r.ContentLength != 0 {
		http.NewResponseController(w).SetReadDeadline(time.Now())
		w.Header().Set("Connection", "close")
		writeError(w, r, invalid("a stream request has no body"))
		return
	}
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// The stream ends with the request or the server, whatever it is doing:
	// a write in progress fails at once (its deadline is moved to now), and
	// no read or write starts after.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(h.svc.feed.closed, cancel)()
	q := RecordQuery{Turn: turn}
	if turn == "" {
		vs, err := query(r)
		if err == nil {
			q.Types, err = typesFrom(vs)
		}
		if err != nil {
			writeError(w, r, err)
			return
		}
	}
	cur, set, err := lastEventID(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	switch {
	case turn != "":
		if _, err := h.svc.Turn(ctx, by, turn); err != nil {
			writeError(w, r, err)
			return
		}
	case !set:
		// The cursor is taken before the answer opens: a client that reads
		// the lists after that misses nothing.
		if cur, err = h.svc.LastRecord(ctx, by); err != nil {
			writeError(w, r, err)
			return
		}
	}
	rc := http.NewResponseController(w)
	// Stopped, and waited for, before the handler returns: the connection
	// may serve another request.
	defer afterFunc(ctx, func() { rc.SetWriteDeadline(time.Now()) })()
	hd := w.Header()
	hd.Set("Content-Type", "text/event-stream")
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Accel-Buffering", "no") // an nginx ingress would hold it back
	w.WriteHeader(http.StatusOK)
	send := func(text string) bool {
		rc.SetWriteDeadline(time.Now().Add(writeWithin))
		if ctx.Err() != nil { // after: an end from now on moves the deadline back
			return false
		}
		if _, err := fmt.Fprint(w, text); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !send(":\n\n") {
		return
	}
	token := bearerToken(r)
	keepAlive := time.NewTimer(keepAliveEvery)
	defer keepAlive.Stop()
	// A revoked device's streams close: RevokeDevice's commit wakes every
	// stream, and each checks its token again, AFTER it read and before it
	// sends: what it read was committed before the token was still good.
	// While it sends, a wake has it check again before the next record.
	authorized := func() bool {
		_, err := h.svc.Authenticate(ctx, token)
		return err == nil
	}
	for {
		changed := h.svc.Changed() // 1. before reading
		done := false              // 2. before reading: Done before the read, and nothing read, is all
		if turn != "" {
			t, err := h.svc.Turn(ctx, by, turn)
			if err != nil {
				return
			}
			_, done = t.State.(domain.Done)
		}
		reqQ := RecordQuery{After: cur, Turn: q.Turn, Types: q.Types}
		if !isUser && turn == "" {
			set, err := h.svc.AgentSet(ctx, by, caller, true)
			if err != nil {
				return
			}
			reqQ.Agents = set
		}
		evs, next, err := h.svc.Records(ctx, by, reqQ, recordPage) // 3.
		if err != nil || !authorized() {                           // 4. after reading
			return
		}
		for _, e := range evs {
			select {
			case <-changed:
				changed = h.svc.Changed()
				if !authorized() {
					return
				}
			default:
			}
			if !send(sseRecord(e)) {
				return
			}
		}
		if len(evs) > 0 {
			keepAlive.Reset(keepAliveEvery)
		}
		// Moved on: there may be more (CanSeeRecord may have emptied a full
		// page). Not moved: all is read, as far as this read could see.
		moved := next != cur
		cur = next
		if len(evs) > 0 || moved {
			continue
		}
		if done {
			return
		}
		poll := time.NewTimer(pollEvery)
		select {
		case <-changed:
		case <-poll.C:
		case <-keepAlive.C:
			if !send(":\n\n") {
				poll.Stop()
				return
			}
			keepAlive.Reset(keepAliveEvery)
		case <-ctx.Done():
			poll.Stop()
			return
		}
		poll.Stop()
	}
}

// afterFunc is context.AfterFunc whose stop also waits for f when f has
// started: after stop, f is not running and never will.
func afterFunc(ctx context.Context, f func()) (stop func()) {
	done := make(chan struct{})
	stopF := context.AfterFunc(ctx, func() {
		defer close(done)
		f()
	})
	return func() {
		if !stopF() {
			<-done
		}
	}
}

// sseRecord is one record as an SSE event. towire.JSON writes no line
// break (a RawMessage is compacted), so data is one line.
func sseRecord(e domain.Event) string {
	b, err := towire.JSON(towire.Record(e))
	if err != nil { // a payload that is no JSON: the store refuses those
		b = []byte(`{}`)
	}
	return "event: record\nid: " + strconv.FormatInt(e.ID, 10) + "\ndata: " + string(b) + "\n\n"
}

// lastEventID reads Last-Event-ID: absent, or a record id (0 and up, in
// decimal). set is false when it is absent.
func lastEventID(r *http.Request) (id int64, set bool, err error) {
	v, ok := r.Header["Last-Event-Id"]
	if !ok {
		return 0, false, nil
	}
	if len(v) != 1 {
		return 0, false, invalid("Last-Event-ID: once")
	}
	id, err = strconv.ParseInt(v[0], 10, 64)
	if err != nil || id < 0 || strconv.FormatInt(id, 10) != v[0] {
		return 0, false, invalid("Last-Event-ID: want a record id")
	}
	return id, true, nil
}

// query is the request's query. One that does not parse is refused, not
// read in part.
func query(r *http.Request) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("query: does not parse")
	}
	return q, nil
}

// typesFrom reads ?types=a,b: absent is every type; present, a list of up
// to maxTypes names that are not empty. A name no record has matches
// nothing.
func typesFrom(query url.Values) ([]string, error) {
	vs, ok := query["types"]
	if !ok {
		return nil, nil
	}
	if len(vs) != 1 {
		return nil, invalid("types: once, as a,b")
	}
	types := strings.Split(vs[0], ",")
	if len(types) > maxTypes {
		return nil, invalid(fmt.Sprintf("types: at most %d", maxTypes))
	}
	for _, t := range types {
		if t == "" {
			return nil, invalid("types: names separated by commas, none empty")
		}
	}
	return types, nil
}

// bearerToken is the token of the Authorization header, "" for none.
func bearerToken(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return token
}
