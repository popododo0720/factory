package api

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

// sse is one event read off a stream; comment is set for a ":" line.
type sse struct {
	event, id, data string
	comment         bool
}

// sseStream reads a stream's events into a channel, closed at its end.
type sseStream struct {
	t    *testing.T
	resp *http.Response
	evs  chan sse
}

func (c *client) open(path, token string, header ...string) *sseStream {
	c.t.Helper()
	req, _ := http.NewRequest("GET", c.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { resp.Body.Close() })
	s := &sseStream{t: c.t, resp: resp, evs: make(chan sse, 100)}
	if resp.StatusCode != http.StatusOK {
		close(s.evs)
		return s
	}
	go func() {
		defer close(s.evs)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		var e sse
		for sc.Scan() {
			l := sc.Text()
			switch {
			case l == "":
				if e != (sse{}) {
					s.evs <- e
				}
				e = sse{}
			case strings.HasPrefix(l, ":"):
				e.comment = true
			case strings.HasPrefix(l, "event: "):
				e.event = l[7:]
			case strings.HasPrefix(l, "id: "):
				e.id = l[4:]
			case strings.HasPrefix(l, "data: "):
				if e.data != "" {
					e.data += "\n" // a second data line: the test fails on it
				}
				e.data += l[6:]
			}
		}
	}()
	return s
}

// next returns the next record, skipping comments; ok is false at the end.
func (s *sseStream) next(within time.Duration) (wire.Record, bool) {
	s.t.Helper()
	timeout := time.After(within)
	for {
		select {
		case e, ok := <-s.evs:
			if !ok {
				return wire.Record{}, false
			}
			if e.comment {
				continue
			}
			var r wire.Record
			if e.event != "record" || strings.Contains(e.data, "\n") || json.Unmarshal([]byte(e.data), &r) != nil || fmt.Sprint(r.ID) != e.id {
				s.t.Fatalf("bad event %+v", e)
			}
			return r, true
		case <-timeout:
			s.t.Fatalf("no record in %s", within)
			return wire.Record{}, false
		}
	}
}

// ended waits for the server to close the stream, records left unread
// failing the test.
func (s *sseStream) ended(within time.Duration) {
	s.t.Helper()
	timeout := time.After(within)
	for {
		select {
		case e, ok := <-s.evs:
			if !ok {
				return
			}
			if !e.comment {
				s.t.Fatalf("a record before the end: %+v", e)
			}
		case <-timeout:
			s.t.Fatalf("still open after %s", within)
		}
	}
}

// quiet checks that no record comes for a while.
func (s *sseStream) quiet(d time.Duration) {
	s.t.Helper()
	timeout := time.After(d)
	for {
		select {
		case e, ok := <-s.evs:
			if !ok {
				s.t.Fatal("ended")
			}
			if !e.comment {
				s.t.Fatalf("unexpected %+v", e)
			}
		case <-timeout:
			return
		}
	}
}

// setTimes sets the stream timers for one test.
func setTimes(t *testing.T, poll, keepAlive time.Duration) {
	p, k := pollEvery, keepAliveEvery
	pollEvery, keepAliveEvery = poll, keepAlive
	t.Cleanup(func() { pollEvery, keepAliveEvery = p, k })
}

// streams is a fixture wired as factoryd serve wires it: the store's commits
// wake the streams. It has the human's token and the agent lead.
func streams(t *testing.T) (*fixture, *client, string, domain.Principal, wire.Agent) {
	t.Helper()
	f := newFixture(t)
	f.st.Store.AfterCommit(f.svc.Wake)
	c := f.serve(t)
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token
	by, _ := f.svc.Authenticate(ctx, tok)
	var a wire.Agent
	read(t, c.do("POST", "/api/v1/agents", rootBody, bearer(tok)...), http.StatusCreated, &a)
	return f, c, tok, by, a
}

// sql2 opens the database on a second connection, as another process would.
func sql2(t *testing.T, f *fixture) *sql.DB {
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// finish ends turn tu from outside the process, as L will from inside: the
// row done and its turn_state record, in one transaction.
func finish(t *testing.T, db *sql.DB, agent, tu string) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE turns SET state = 'done', wait_reason = NULL, outcome = 'completed', final_text = 'ok', error = '', ended_at = 9 WHERE id = ?`, tu); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES (?, ?, 'server', 9, 'turn_state', ?)`,
		agent, tu, []byte("{\n  \"state\": {\"type\": \"done\"}\n}")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// A turn's stream sends its records from the first, stays open while the
// turn runs, sends what another process writes (the timed pass), and closes
// once the turn is done and all is sent. Data is one line, the payload as
// stored but compact.
func TestStreamATurn(t *testing.T) {
	setTimes(t, 20*time.Millisecond, time.Hour)
	f, c, tok, _, a := streams(t)
	var tu wire.Turn
	read(t, c.do("POST", "/api/v1/agents/"+a.ID+"/turns", `{"input":"hi\nthere"}`, bearer(tok)...), http.StatusCreated, &tu)
	read(t, c.do("POST", "/api/v1/agents/"+a.ID+"/turns", `{"input":"other turn"}`, bearer(tok)...), http.StatusCreated, nil)
	s := c.open("/api/v1/turns/"+tu.ID+"/stream", tok)
	if h := s.resp.Header; s.resp.StatusCode != 200 || h.Get("Content-Type") != "text/event-stream" || h.Get("Cache-Control") != "no-store" ||
		h.Get("X-Accel-Buffering") != "no" || h.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("%d %v", s.resp.StatusCode, h)
	}
	in, _ := s.next(time.Second)
	st, _ := s.next(time.Second)
	if in.Type != "turn_input" || in.Turn != tu.ID || in.Agent != a.ID || in.Source != "server" || st.Type != "turn_state" ||
		string(st.Payload) != `{"state":{"type":"queued","reason":""}}` || !strings.Contains(string(in.Payload), `"input":"hi\nthere"`) {
		t.Errorf("%+v %s / %+v %s", in, in.Payload, st, st.Payload)
	}
	s.quiet(100 * time.Millisecond) // the other turn's records are not this turn's
	finish(t, sql2(t, f), a.ID, tu.ID)
	end, _ := s.next(time.Second)
	if end.Type != "turn_state" || string(end.Payload) != `{"state":{"type":"done"}}` || end.ID <= st.ID {
		t.Errorf("end %+v %s", end, end.Payload)
	}
	s.ended(time.Second)

	// Again after the end: everything, then closed at once. After
	// Last-Event-ID: the rest only, nothing twice.
	again := c.open("/api/v1/turns/"+tu.ID+"/stream", tok)
	var got []int64
	for r, ok := again.next(time.Second); ok; r, ok = again.next(time.Second) {
		got = append(got, r.ID)
	}
	if fmt.Sprint(got) != fmt.Sprint([]int64{in.ID, st.ID, end.ID}) {
		t.Errorf("replay %v", got)
	}
	rest := c.open("/api/v1/turns/"+tu.ID+"/stream", tok, "Last-Event-ID", fmt.Sprint(in.ID))
	if r, _ := rest.next(time.Second); r.ID != st.ID {
		t.Errorf("resumed at %d", r.ID)
	}
	if r, _ := rest.next(time.Second); r.ID != end.ID {
		t.Errorf("then %d", r.ID)
	}
	rest.ended(time.Second)
}

// Follow starts now: what was before is not sent, what comes after is, woken
// by the commit alone (no timed pass). types filters; Last-Event-ID resumes.
func TestFollow(t *testing.T) {
	setTimes(t, time.Hour, time.Hour)
	_, c, tok, _, a := streams(t)
	all := c.open("/api/v1/follow", tok)
	states := c.open("/api/v1/follow?types=turn_state,agent_created", tok)
	all.quiet(50 * time.Millisecond) // agent_created and pairing came before
	var tu wire.Turn
	read(t, c.do("POST", "/api/v1/agents/"+a.ID+"/turns", `{"input":"hi"}`, bearer(tok)...), http.StatusCreated, &tu)
	in, _ := all.next(time.Second)
	st, _ := all.next(time.Second)
	if in.Type != "turn_input" || st.Type != "turn_state" || st.Turn != tu.ID {
		t.Errorf("%+v %+v", in, st)
	}
	if r, _ := states.next(time.Second); r.ID != st.ID {
		t.Errorf("filtered %+v", r)
	}
	read(t, c.do("POST", "/api/v1/agents", strings.Replace(rootBody, "lead", "b", 1), bearer(tok)...), http.StatusCreated, nil)
	made, _ := all.next(time.Second)
	if r, _ := states.next(time.Second); made.Type != "agent_created" || r.ID != made.ID {
		t.Errorf("agent_created %+v %+v", made, r)
	}
	from := c.open("/api/v1/follow", tok, "Last-Event-ID", fmt.Sprint(in.ID))
	if r, _ := from.next(time.Second); r.ID != st.ID {
		t.Errorf("resumed %+v", r)
	}
	if r, _ := from.next(time.Second); r.ID != made.ID {
		t.Errorf("then %+v", r)
	}
	from.quiet(50 * time.Millisecond)
	// A server-level record (a device paired) is the human's too.
	p, _ := http.NewRequest("POST", c.srv.URL+"/api/v1/pairings", nil)
	p.Header.Set("Authorization", "Bearer "+tok)
	resp, _ := http.DefaultClient.Do(p)
	var code wire.Pairing
	json.NewDecoder(resp.Body).Decode(&code)
	resp.Body.Close()
	c.pair(code.Code, "phone")
	if r, _ := all.next(time.Second); r.Type != "device_paired" || r.Agent != "" {
		t.Errorf("paired %+v", r)
	}
}

// Revoking a device closes its streams at once, and only its.
func TestRevokeClosesTheStreams(t *testing.T) {
	setTimes(t, time.Hour, time.Hour)
	f, c, tok, by, _ := streams(t)
	p, _ := f.svc.NewPairing(ctx, by)
	phone := c.pair(p.Code, "phone")
	mine := c.open("/api/v1/follow", tok)
	theirs := c.open("/api/v1/follow", phone.Token)
	mine.quiet(30 * time.Millisecond)
	read(t, c.do("DELETE", "/api/v1/devices/"+phone.Device.ID, "", bearer(tok)...), http.StatusNoContent, nil)
	theirs.ended(time.Second)
	if r, _ := mine.next(time.Second); r.Type != "device_revoked" {
		t.Errorf("%+v", r)
	}
}

// A device revoked while its stream reads gets nothing of that read: the
// token is checked after the read, before the first record is sent.
func TestRevokedWhileReading(t *testing.T) {
	setTimes(t, time.Hour, time.Hour)
	f, c, _, by, a := streams(t)
	p, _ := f.svc.NewPairing(ctx, by)
	phone := c.pair(p.Code, "phone")
	theirs := c.open("/api/v1/follow", phone.Token)
	theirs.quiet(30 * time.Millisecond)
	var once sync.Once
	hook := func() {
		once.Do(func() {
			if err := f.svc.RevokeDevice(ctx, by, domain.DeviceID(phone.Device.ID)); err != nil {
				t.Error(err)
			}
			if _, _, err := f.svc.Send(ctx, by, domain.AgentID(a.ID), domain.CurrentSession{}, "after", "", false); err != nil {
				t.Error(err)
			}
		})
	}
	f.st.beforeEvents.Store(&hook)
	f.svc.Wake()
	theirs.ended(time.Second)
}

// Shutdown ends a stream that is stuck writing records its client does not
// read: the write fails at once, and no other starts. A GET that declares a
// body that never comes is refused at once, not waited for.
func TestShutdownWhileStuck(t *testing.T) {
	setTimes(t, time.Hour, time.Hour)
	for _, c := range []struct{ name, header string }{
		{"not read", "Last-Event-ID: 0\r\n"},
		{"body never comes", "Content-Length: 10\r\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			srv := httptest.NewUnstartedServer(NewHandler(f.svc, ""))
			srv.Config.ReadTimeout = time.Minute // as factoryd
			srv.Config.RegisterOnShutdown(f.svc.CloseStreams)
			srv.Start()
			t.Cleanup(srv.Close)
			cl := &client{t, srv}
			first, _ := f.svc.NewLocalPairing(ctx)
			tok := cl.pair(first.Code, "laptop").Token
			db := sql2(t, f)
			for range 4 {
				if _, err := db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('', '', 'server', 1, 'big', ?)`,
					[]byte(`"`+strings.Repeat("x", 8<<20)+`"`)); err != nil {
					t.Fatal(err)
				}
			}
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "GET /api/v1/follow HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\n%s\r\n", tok, c.header)
			if c.name == "body never comes" {
				conn.SetReadDeadline(time.Now().Add(time.Second))
				if l, _ := bufio.NewReader(conn).ReadString('\n'); l != "HTTP/1.1 400 Bad Request\r\n" {
					t.Errorf("answer %q", l)
				}
			}
			time.Sleep(300 * time.Millisecond) // never read: stuck
			sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			start := time.Now()
			if err := srv.Config.Shutdown(sctx); err != nil {
				t.Fatalf("shutdown: %v after %s", err, time.Since(start))
			}
		})
	}
}

// afterFunc's stop returns only once f, if it started, has returned.
func TestAfterFuncStopWaits(t *testing.T) {
	c, cancel := context.WithCancel(context.Background())
	started, release := make(chan struct{}), make(chan struct{})
	var ran atomic.Bool
	stop := afterFunc(c, func() {
		close(started)
		<-release
		ran.Store(true)
	})
	cancel()
	<-started
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop returned while f runs")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	if !ran.Load() {
		t.Error("f did not finish")
	}
	// Stopped first: f never runs.
	c2, cancel2 := context.WithCancel(context.Background())
	afterFunc(c2, func() { t.Error("ran after stop") })()
	cancel2()
	time.Sleep(20 * time.Millisecond)
}

// CloseStreams ends every stream (server shutdown).
func TestCloseStreams(t *testing.T) {
	setTimes(t, time.Hour, time.Hour)
	f, c, tok, _, _ := streams(t)
	s := c.open("/api/v1/follow", tok)
	s.quiet(30 * time.Millisecond)
	f.svc.CloseStreams()
	f.svc.CloseStreams() // twice is fine
	s.ended(time.Second)
}

// A stream with nothing to send writes a comment line every keepAliveEvery.
func TestKeepAlive(t *testing.T) {
	setTimes(t, time.Hour, 30*time.Millisecond)
	_, c, tok, _, _ := streams(t)
	s := c.open("/api/v1/follow", tok)
	n := 0
	timeout := time.After(time.Second)
	for n < 4 {
		select {
		case e := <-s.evs:
			if !e.comment {
				t.Fatalf("%+v", e)
			}
			n++
		case <-timeout:
			t.Fatalf("%d comments", n)
		}
	}
}

// The server's ReadTimeout does not end a stream.
func TestStreamOutlivesReadTimeout(t *testing.T) {
	setTimes(t, time.Hour, time.Hour)
	f := newFixture(t)
	f.st.Store.AfterCommit(f.svc.Wake)
	srv := httptest.NewUnstartedServer(NewHandler(f.svc, ""))
	srv.Config.ReadTimeout = 100 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	c := &client{t, srv}
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token
	s := c.open("/api/v1/follow", tok)
	s.quiet(400 * time.Millisecond)
	read(t, c.do("POST", "/api/v1/agents", rootBody, bearer(tok)...), http.StatusCreated, nil)
	if r, _ := s.next(time.Second); r.Type != "agent_created" {
		t.Errorf("%+v", r)
	}
}

// What can fail is answered before the stream opens, as an ErrorResponse.
func TestStreamRefusals(t *testing.T) {
	f, c, tok, _, a := streams(t)
	var tu wire.Turn
	read(t, c.do("POST", "/api/v1/agents/"+a.ID+"/turns", `{"input":"hi"}`, bearer(tok)...), http.StatusCreated, &tu)
	var other wire.Agent
	read(t, c.do("POST", "/api/v1/agents", strings.Replace(rootBody, "lead", "other", 1), bearer(tok)...), http.StatusCreated, &other)
	var otherTu wire.Turn
	read(t, c.do("POST", "/api/v1/agents/"+other.ID+"/turns", `{"input":"hi"}`, bearer(tok)...), http.StatusCreated, &otherTu)
	_, pod, err := f.svc.NewPodRun(ctx, domain.AgentID(a.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	ownStream := c.open("/api/v1/turns/"+tu.ID+"/stream", pod)
	if ownStream.resp.StatusCode != http.StatusOK {
		t.Fatalf("own stream: %d", ownStream.resp.StatusCode)
	}
	ownStream.resp.Body.Close()
	ownFollow := c.open("/api/v1/follow", pod, "Last-Event-ID", "0")
	if ownFollow.resp.StatusCode != http.StatusOK {
		t.Fatalf("own follow: %d", ownFollow.resp.StatusCode)
	}
	if r, ok := ownFollow.next(time.Second); !ok || r.Agent != a.ID {
		t.Fatalf("own follow first record: %v %+v", ok, r)
	}
	ownFollow.resp.Body.Close()

	stream := "/api/v1/turns/" + tu.ID + "/stream"
	for _, c2 := range []struct {
		path, token string
		header      []string
		status      int
		code        wire.ErrorCode
	}{
		{"/api/v1/turns/tu_nope/stream", tok, nil, 404, wire.ErrNotFound},
		{"/api/v1/turns/tu_nope/stream", pod, nil, 403, wire.ErrForbidden},
		{"/api/v1/turns/" + otherTu.ID + "/stream", pod, nil, 403, wire.ErrForbidden},
		{stream, "nope", nil, 401, wire.ErrUnauthenticated},
		{"/api/v1/follow", "", nil, 401, wire.ErrUnauthenticated},
		{stream, tok, []string{"Last-Event-ID", "x"}, 400, wire.ErrInvalid},
		{stream, tok, []string{"Last-Event-ID", "-1"}, 400, wire.ErrInvalid},
		{stream, tok, []string{"Last-Event-ID", "01"}, 400, wire.ErrInvalid},
		{stream, tok, []string{"Last-Event-ID", ""}, 400, wire.ErrInvalid},
		{"/api/v1/follow?types=", tok, nil, 400, wire.ErrInvalid},
		{"/api/v1/follow?types=a,,b", tok, nil, 400, wire.ErrInvalid},
		{"/api/v1/follow?types=a&types=b", tok, nil, 400, wire.ErrInvalid},
		{"/api/v1/follow?types=a;b", tok, nil, 400, wire.ErrInvalid},
		{"/api/v1/follow?types=a%zz", tok, nil, 400, wire.ErrInvalid},
		{"/api/v1/follow?types=" + strings.Repeat("a,", maxTypes) + "a", tok, nil, 400, wire.ErrInvalid},
	} {
		s := c.open(c2.path, c2.token, c2.header...)
		if s.resp.StatusCode == http.StatusOK {
			t.Errorf("%s %v: opened", c2.path, c2.header)
			s.resp.Body.Close()
			continue
		}
		failure(t, s.resp, c2.status, c2.code)
	}
	failure(t, c.do("POST", "/api/v1/follow", "", bearer(tok)...), http.StatusMethodNotAllowed, wire.ErrInvalid)
	// A preflight lets a browser send Last-Event-ID.
	req, _ := http.NewRequest("OPTIONS", c.srv.URL+"/api/v1/follow", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "Last-Event-ID") {
		t.Errorf("preflight %v", resp.Header)
	}
}
