//go:build unix

// Package e2e runs the step 2 scenarios end to end (Shared
// factory-arch/factory/2026-11-26-runner/e2e.md): real processes (factoryd
// serve, factoryd pod-run, factory-runner with the fake adapter), seen over
// HTTP only. Like the CLI, its checks use the standard library and
// proto/api only: what the documents promise, nothing else. The one
// exception is the dump of a failed test, which reads the database
// (internal/store) to show every record.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/store"
	wire "github.com/popododo0720/factory/proto/api"
)

var bin struct{ factoryd, runner, adapter, cli string }

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "factory-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	bin.factoryd, bin.runner, bin.adapter, bin.cli = filepath.Join(dir, "factoryd"), filepath.Join(dir, "factory-runner"), filepath.Join(dir, "fakeadapter"), filepath.Join(dir, "factory")
	for out, pkg := range map[string]string{bin.factoryd: "../cmd/factoryd", bin.runner: "../cmd/factory-runner", bin.adapter: "../proto/adapter/fakeadapter", bin.cli: "../cmd/factory"} {
		if b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n%s", pkg, err, b)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const config = `{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":8,"sleepAfterIdle":"10m"}}`

// world is one server with its database. It listens on both of the
// server's ports itself, from start to cleanup, and hands the sockets to
// each factoryd it starts (fd:3, fd:4): the addresses never change and are
// never free, so nothing else can take them between a stop and a start,
// and a runner or client never reaches another world's server. While no
// server is up, a connection waits in the socket's queue.
type world struct {
	t               *testing.T
	dir, db, cfg    string
	api, runnerPort string
	apiLn, runnerLn *net.TCPListener
	server          *exec.Cmd
	serverDone      chan struct{}
	mu              sync.Mutex
	log             bytes.Buffer
}

func start(t *testing.T) *world {
	t.Helper()
	t.Parallel()
	w := &world{t: t, dir: t.TempDir()}
	w.db = filepath.Join(w.dir, "factory.db")
	w.cfg = filepath.Join(w.dir, "config.json")
	if err := os.WriteFile(w.cfg, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	w.apiLn, w.api = listen(t)
	w.runnerLn, w.runnerPort = listen(t)
	t.Cleanup(func() { // before the first start: a start that fails is dumped too
		w.killServer()
		if t.Failed() {
			w.mu.Lock()
			t.Logf("log (factoryd, runners, adapters):\n%s", w.log.String())
			w.mu.Unlock()
			t.Logf("records:\n%s", w.records())
		}
	})
	w.startServer()
	return w
}

func listen(t *testing.T) (*net.TCPListener, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.(*net.TCPListener), ln.Addr().String()
}

// front is a way to the runner port that can go deaf: what the server sends
// on its connections is dropped, until cut. The runner hears nothing; the
// server thinks it was heard.
type front struct {
	ln, to string
	mu     sync.Mutex
	deaf   bool
	conns  map[net.Conn]bool
}

func (w *world) front() *front {
	ln, addr := listen(w.t)
	f := &front{ln: addr, to: w.runnerPort, conns: map[net.Conn]bool{}}
	w.t.Cleanup(f.cut)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.forward(c)
		}
	}()
	return f
}

// deafen drops, from now until cut, what the server sends to the runners.
func (f *front) deafen() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deaf = true
}

// cut closes every connection, both sides, as a network that dropped, and
// ends deaf: the runners dial again and hear the server.
func (f *front) cut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.conns {
		c.Close()
	}
	f.deaf = false
}

// forward pipes c to the runner port until either side ends, then closes
// both.
func (f *front) forward(c net.Conn) {
	defer c.Close()
	u, err := net.DialTimeout("tcp", f.to, 5*time.Second)
	if err != nil {
		return
	}
	defer u.Close()
	f.mu.Lock()
	f.conns[c], f.conns[u] = true, true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, c)
		delete(f.conns, u)
		f.mu.Unlock()
	}()
	done := make(chan struct{}, 2)
	go func() { io.Copy(u, c); done <- struct{}{} }()
	go func() { io.Copy(toRunner{f, c}, u); done <- struct{}{} }()
	<-done
}

// toRunner writes to the runner what the server sends, or drops it while
// the front is deaf.
type toRunner struct {
	f *front
	c net.Conn
}

func (w toRunner) Write(p []byte) (int, error) {
	w.f.mu.Lock()
	deaf := w.f.deaf
	w.f.mu.Unlock()
	if deaf {
		return len(p), nil
	}
	return w.c.Write(p)
}

// records is every record in the database, in order: what each turn and
// pod run went through. For a failed test; the server is stopped.
func (w *world) records() string {
	ctx := context.Background()
	st, err := store.Open(ctx, w.db)
	if err != nil {
		return err.Error()
	}
	defer st.Close()
	var b strings.Builder
	for after := int64(0); ; {
		evs, _, err := st.EventsAfter(ctx, after, store.EventFilter{}, 500)
		if err != nil {
			fmt.Fprintf(&b, "%v\n", err)
			break
		}
		if len(evs) == 0 {
			break
		}
		for _, e := range evs {
			fmt.Fprintf(&b, "%d %s %s agent=%s turn=%s pod_run=%s seq=%d %s %s\n", e.ID, e.At.Format("15:04:05.000000"), e.Source, e.Agent, e.Turn, e.PodRun, e.Seq, e.Type, e.Payload)
			after = e.ID
		}
	}
	return b.String()
}

// logw is a writer into the world's log, safe to share. Each line gets the
// time it was written, to set it beside the records.
type logw struct {
	w      *world
	prefix string
}

func (l logw) Write(p []byte) (int, error) {
	l.w.mu.Lock()
	defer l.w.mu.Unlock()
	for _, line := range strings.SplitAfter(string(p), "\n") {
		if line != "" {
			l.w.log.WriteString(time.Now().Format("15:04:05.000000 ") + l.prefix + line)
		}
	}
	return len(p), nil
}

// startServer starts factoryd on the world's sockets and returns once it
// serves: it prints its runner port line after both are its own.
func (w *world) startServer() {
	w.t.Helper()
	var files []*os.File
	for _, ln := range []*net.TCPListener{w.apiLn, w.runnerLn} {
		f, err := ln.File() // a copy of the socket, for the child
		if err != nil {
			w.t.Fatal(err)
		}
		defer f.Close()
		files = append(files, f)
	}
	cmd := exec.Command(bin.factoryd, "serve", "--db", w.db, "--api-addr", "fd:3", "--runner-addr", "fd:4",
		"--blob-dir", filepath.Join(w.dir, "blobs"), "--config", w.cfg)
	cmd.ExtraFiles = files
	cmd.Stdout = logw{w, "factoryd: "}
	pr, pw := io.Pipe()
	cmd.Stderr = pw
	up := make(chan struct{}, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			line := sc.Text()
			logw{w, "factoryd: "}.Write([]byte(line + "\n"))
			if strings.HasPrefix(line, "factoryd: runner port on ") {
				up <- struct{}{}
			}
		}
		io.Copy(io.Discard, pr)
	}()
	if err := cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); pw.Close(); close(done) }()
	w.server, w.serverDone = cmd, done
	select {
	case <-up:
	case <-done:
		w.server = nil
		w.t.Fatal("the server exited before it served (see the log)")
	case <-time.After(10 * time.Second):
		w.t.Fatal("the server did not come up")
	}
}

func (w *world) stopServer(sig syscall.Signal) time.Duration {
	w.t.Helper()
	if w.server == nil {
		return 0
	}
	start := time.Now()
	w.server.Process.Signal(sig)
	select {
	case <-w.serverDone:
	case <-time.After(15 * time.Second):
		w.server.Process.Kill()
		<-w.serverDone
		w.t.Errorf("the server did not stop on %v", sig)
	}
	w.server = nil
	return time.Since(start)
}

func (w *world) killServer() { w.stopServer(syscall.SIGKILL) }

// A call has a deadline as a whole; a stream only until its answer starts
// (its dial, then its headers), so that one open for long is not cut.
// Without them a call to a server that died would wait in the world's
// socket queue until the whole test binary times out, and no dump would
// show why.
var (
	calls   = &http.Client{Timeout: 15 * time.Second}
	streams = &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second,
	}}
)

// client is one paired device.
type client struct {
	w      *world
	token  string
	device string
}

// pair pairs a device with a code from `factoryd pair`.
func (w *world) pair(name string) *client {
	w.t.Helper()
	out, err := exec.Command(bin.factoryd, "pair", "--db", w.db).Output()
	if err != nil {
		w.t.Fatalf("factoryd pair: %v", err)
	}
	code, _, _ := strings.Cut(strings.TrimPrefix(string(out), "code:"), "\n")
	var p wire.Paired
	c := &client{w: w}
	if st := c.call("POST", "/api/v1/pair", wire.PairRequest{Code: strings.TrimSpace(code), Name: name}, &p); st != http.StatusOK && st != http.StatusCreated {
		w.t.Fatalf("pair: %d", st)
	}
	c.token, c.device = p.Token, p.Device.ID
	return c
}

// call sends one request (body: nil, a string, or a value to encode) and
// decodes a 2xx answer into out; it returns the status.
func (c *client) call(method, path string, body, out any) int {
	c.w.t.Helper()
	st, b := c.raw(method, path, body)
	if st/100 == 2 && out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			c.w.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return st
}

func (c *client) raw(method, path string, body any) (int, []byte) {
	c.w.t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		r = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, "http://"+c.w.api+path, r)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := calls.Do(req)
	if err != nil {
		c.w.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body) // a body cut off (the deadline) fails, whatever the status said
	if err != nil {
		c.w.t.Fatalf("%s %s: %d, reading the body: %v", method, path, resp.StatusCode, err)
	}
	return resp.StatusCode, b
}

func (c *client) spawn(name string) string {
	c.w.t.Helper()
	var a wire.Agent
	if st := c.call("POST", "/api/v1/agents", `{"name":"`+name+`","harness":"pi","model":"m1","instructions":"be brief","lifetime":{"type":"standing","pod":"on_demand"}}`, &a); st != http.StatusCreated {
		c.w.t.Fatalf("spawn: %d", st)
	}
	return a.ID
}

// send sends input to the agent in its current session, or in a new one
// when session is "new"; key "" sends none.
func (c *client) send(agent, input, key string, session ...string) wire.Turn {
	c.w.t.Helper()
	t, st := c.trySend(agent, input, key, session...)
	if st != http.StatusCreated && st != http.StatusOK {
		c.w.t.Fatalf("send: %d", st)
	}
	return t
}

func (c *client) trySend(agent, input, key string, session ...string) (wire.Turn, int) {
	c.w.t.Helper()
	req := map[string]any{"input": input}
	if key != "" {
		req["key"] = key
	}
	if len(session) > 0 {
		req["session"] = map[string]string{"type": session[0]}
	}
	var t wire.Turn
	return t, c.call("POST", "/api/v1/agents/"+agent+"/turns", req, &t)
}

func (c *client) turn(id string) wire.Turn {
	c.w.t.Helper()
	var t wire.Turn
	if st := c.call("GET", "/api/v1/turns/"+id, nil, &t); st != http.StatusOK {
		c.w.t.Fatalf("get turn: %d", st)
	}
	return t
}

func (c *client) abort(id string) wire.Turn {
	c.w.t.Helper()
	var t wire.Turn
	if st := c.call("POST", "/api/v1/turns/"+id+"/abort", nil, &t); st != http.StatusOK {
		c.w.t.Fatalf("abort: %d", st)
	}
	return t
}

// waitDone polls the turn until it is done.
func (c *client) waitDone(id string) wire.Turn {
	c.w.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if t := c.turn(id); t.State.Type == wire.TurnDone {
			return t
		}
		if time.Now().After(deadline) {
			c.w.t.Fatalf("turn %s never done: %+v", id, c.turn(id).State)
		}
	}
}

// sse is one open stream of records.
type sse struct {
	t      *testing.T
	body   io.Closer
	recs   chan wire.Record
	closed chan struct{}
}

func (c *client) open(path, lastID string) *sse {
	c.w.t.Helper()
	req, _ := http.NewRequest("GET", "http://"+c.w.api+path, nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := streams.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		c.w.t.Fatalf("open %s: %v %v", path, resp, err)
	}
	s := &sse{t: c.w.t, body: resp.Body, recs: make(chan wire.Record, 1000), closed: make(chan struct{})}
	go func() {
		defer close(s.closed)
		defer close(s.recs)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			var r wire.Record
			if json.Unmarshal([]byte(data), &r) == nil {
				s.recs <- r
			}
		}
	}()
	c.w.t.Cleanup(func() { resp.Body.Close() })
	return s
}

func (c *client) stream(turn string, lastID ...string) *sse {
	id := ""
	if len(lastID) > 0 {
		id = lastID[0]
	}
	return c.open("/api/v1/turns/"+turn+"/stream", id)
}

// follow opens a Follow. It returns once the server answered 200, and the
// server takes the stream's cursor before it answers (internal/api
// streams.go): a record written after follow returns is in the stream, with
// no wait.
func (c *client) follow(types string, lastID ...string) *sse {
	id := ""
	if len(lastID) > 0 {
		id = lastID[0]
	}
	return c.open("/api/v1/follow?types="+types, id)
}

// all reads until the server closes the stream.
func (s *sse) all() []wire.Record {
	s.t.Helper()
	var out []wire.Record
	timeout := time.After(45 * time.Second)
	for {
		select {
		case r, ok := <-s.recs:
			if !ok {
				return out
			}
			out = append(out, r)
		case <-timeout:
			s.t.Fatalf("stream not closed; got %s", types(out))
		}
	}
}

// next reads one record.
func (s *sse) next() wire.Record {
	s.t.Helper()
	select {
	case r, ok := <-s.recs:
		if !ok {
			s.t.Fatal("stream closed")
		}
		return r
	case <-time.After(30 * time.Second):
		s.t.Fatal("no record")
	}
	return wire.Record{}
}

// until reads up to and with the first record of type typ.
func (s *sse) until(typ string) []wire.Record {
	s.t.Helper()
	var out []wire.Record
	for {
		r := s.next()
		out = append(out, r)
		if r.Type == typ {
			return out
		}
	}
}

func (s *sse) close() { s.body.Close() }

func types(recs []wire.Record) string {
	var l []string
	for _, r := range recs {
		l = append(l, r.Type)
	}
	return strings.Join(l, " ")
}

// runner is one agent pod: a pod run from `factoryd pod-run`, and
// factory-runner with the fake adapter on it.
type runner struct {
	w    *world
	env  []string
	args []string
	cmd  *exec.Cmd
	done chan struct{}
	exit int
}

func (w *world) runner(agent string, adapterArgs ...string) *runner {
	w.t.Helper()
	r := w.podRun(agent, adapterArgs...)
	r.start()
	return r
}

// podRun starts the pod run only; start starts the runner.
func (w *world) podRun(agent string, adapterArgs ...string) *runner {
	w.t.Helper()
	out, err := exec.Command(bin.factoryd, "pod-run", "--db", w.db, "--agent", agent).Output()
	if err != nil {
		w.t.Fatalf("factoryd pod-run: %v", err)
	}
	home := filepath.Join(w.dir, "pod-"+agent)
	for _, d := range []string{"spool", "sessions", "blobs"} {
		os.MkdirAll(filepath.Join(home, d), 0o700)
	}
	env := append(os.Environ(), "FACTORY_RUNNER_URL=ws://"+w.runnerPort, "FACTORY_SPOOL_DIR="+filepath.Join(home, "spool"),
		"FACTORY_SESSION_DIR="+filepath.Join(home, "sessions"), "FACTORY_BLOB_DIR="+filepath.Join(home, "blobs"))
	env = append(env, strings.Fields(string(out))...)
	r := &runner{w: w, env: env, args: append([]string{"--", bin.adapter}, adapterArgs...)}
	w.t.Cleanup(r.kill)
	return r
}

func (r *runner) start() {
	r.w.t.Helper()
	cmd := exec.Command(bin.runner, r.args...)
	cmd.Env = r.env
	prefix := "runner " + filepath.Base(filepath.Dir(r.getEnv("FACTORY_SPOOL_DIR"))) + ": "
	cmd.Stdout, cmd.Stderr = logw{r.w, prefix}, logw{r.w, prefix}
	if err := cmd.Start(); err != nil {
		r.w.t.Fatal(err)
	}
	r.cmd, r.done = cmd, make(chan struct{})
	done := r.done
	go func() {
		cmd.Wait()
		r.exit = cmd.ProcessState.ExitCode()
		close(done)
	}()
}

func (r *runner) kill() {
	if r.cmd == nil {
		return
	}
	r.cmd.Process.Kill()
	<-r.done
	r.cmd = nil
}

// wait waits for the runner to exit on its own and returns its exit code.
func (r *runner) wait() int {
	r.w.t.Helper()
	select {
	case <-r.done:
	case <-time.After(20 * time.Second):
		r.w.t.Fatal("the runner did not exit")
	}
	r.cmd = nil
	return r.exit
}

// setEnv replaces one variable of the runner's environment.
func (r *runner) setEnv(name, value string) {
	for i, kv := range r.env {
		if strings.HasPrefix(kv, name+"=") {
			r.env[i] = name + "=" + value
			return
		}
	}
	r.env = append(r.env, name+"="+value)
}

func (r *runner) getEnv(name string) string {
	for _, kv := range r.env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

func runCmd(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	return string(out), err
}
