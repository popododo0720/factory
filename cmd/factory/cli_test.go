package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	wire "github.com/popododo0720/factory/proto/api"
)

// testEnv is a process with no environment variables and its own config
// directory; vars are its environment.
type testProc struct {
	env
	vars map[string]string
	dir  string // the user config directory
}

func testEnv(t *testing.T) *testProc {
	p := &testProc{vars: map[string]string{}, dir: t.TempDir()}
	p.env = env{stdin: strings.NewReader(""), getenv: func(k string) string { return p.vars[k] },
		configDir: func() (string, error) { return p.dir, nil }, http: &http.Client{}}
	return p
}

func (p *testProc) configFile() string { return filepath.Join(p.dir, "factory", "config.json") }

func cli(t *testing.T, p *testProc, args ...string) (int, string, string) {
	t.Helper()
	return cliCtx(context.Background(), p, args...)
}

func cliCtx(ctx context.Context, p *testProc, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	e := p.env
	e.stdout, e.stderr = &out, &errb
	code := run(ctx, args, e)
	return code, out.String(), errb.String()
}

// server is a real factoryd API over a store in a temp dir.
type server struct {
	url string
	svc *api.Service
	db  string // the SQLite file
}

func newServer(t *testing.T) *server {
	t.Helper()
	db := filepath.Join(t.TempDir(), "f.db")
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	rules := api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true},
		Limits: domain.Limits{MaxDepth: 3, MaxChildren: 5, MaxRunningPods: 2, MaxAlwaysOnPods: 1}}
	svc := api.New(st, rules, nil, nil)
	hs := httptest.NewServer(api.NewHandler(svc, ""))
	t.Cleanup(func() { hs.Close(); st.Close() })
	return &server{url: hs.URL, svc: svc, db: db}
}

func (s *server) code(t *testing.T) string {
	t.Helper()
	p, err := s.svc.NewLocalPairing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return p.Code
}

// strict decodes one JSON line into v and fails on a field v lacks.
func strict(t *testing.T, line string, v any) {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(line))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil || d.More() {
		t.Fatalf("%q does not decode as %T: %v", line, v, err)
	}
}

// connect, device pair, ls and revoke against a real server: the saved
// file (0600 in a 0700 directory), --json in proto/api types, and the token
// on no output.
func TestConnectAndDevices(t *testing.T) {
	s := newServer(t)
	a, b := testEnv(t), testEnv(t)
	var outs []string
	do := func(p *testProc, want int, args ...string) string {
		t.Helper()
		code, out, errs := cli(t, p, args...)
		outs = append(outs, out, errs)
		if code != want {
			t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, want, out, errs)
		}
		return out
	}

	out := do(a, exitOK, "connect", s.url, "--code", s.code(t), "--name", "laptop cli")
	var c conn
	raw, err := os.ReadFile(a.configFile())
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Token == "" || c.Server != s.url || !strings.HasPrefix(c.Device, "dv_") || c.Name != "laptop cli" {
		t.Fatalf("saved %+v, %v", c, err)
	}
	if want := "connected to " + s.url + " as " + c.Device + " (laptop cli)\n"; out != want {
		t.Errorf("connect printed %q, want %q", out, want)
	}
	for path, mode := range map[string]os.FileMode{a.configFile(): 0o600, filepath.Dir(a.configFile()): 0o700 | os.ModeDir} {
		if fi, err := os.Stat(path); err != nil || fi.Mode() != mode {
			t.Errorf("%s: mode %v, want %v (%v)", path, fi.Mode(), mode, err)
		}
	}

	var pairing wire.Pairing
	strict(t, do(a, exitOK, "device", "pair", "--json"), &pairing)
	// The code from stdin, the flags after the argument.
	b.stdin = strings.NewReader(pairing.Code + "\n")
	var dev wire.Device
	strict(t, do(b, exitOK, "connect", s.url, "--json", "--name", "phone"), &dev)
	if dev.Name != "phone" || !strings.HasPrefix(dev.ID, "dv_") {
		t.Errorf("connect --json: %+v", dev)
	}
	out = do(a, exitOK, "device", "pair")
	if lines := strings.Split(out, "\n"); len(lines) != 3 || !strings.HasPrefix(lines[0], "code:    ") || !strings.HasPrefix(lines[1], "expires: ") {
		t.Errorf("device pair printed %q", out)
	}

	out = do(a, exitOK, "device", "ls")
	if !strings.Contains(out, "this device") || !strings.Contains(out, dev.ID) || strings.Count(out, "\n") != 3 {
		t.Errorf("device ls:\n%s", out)
	}
	if do(a, exitOK, "device", "revoke", dev.ID) != "revoked "+dev.ID+"\n" {
		t.Error("revoke printed something else")
	}
	var list wire.DeviceList
	strict(t, do(a, exitOK, "device", "ls", "--json"), &list)
	if len(list.Devices) != 2 || list.Devices[1].ID != dev.ID || list.Devices[1].RevokedAt == nil {
		t.Errorf("device ls --json: %+v", list)
	}
	if out := do(a, exitOK, "device", "ls"); !strings.Contains(out, "revoked 20") {
		t.Errorf("device ls after revoke:\n%s", out)
	}

	// The revoked device: 3, with the API's word.
	code, _, errs := cli(t, b, "device", "ls")
	outs = append(outs, errs)
	if code != exitNotConnected || !strings.HasPrefix(errs, "factory: unauthenticated: ") {
		t.Errorf("revoked device: exit %d, %q", code, errs)
	}

	var bc conn
	raw, _ = os.ReadFile(b.configFile())
	json.Unmarshal(raw, &bc)
	for _, o := range outs {
		for _, tok := range []string{c.Token, bc.Token} {
			if tok == "" || strings.Contains(o, tok) {
				t.Fatalf("a token in the output: %q", o)
			}
		}
	}
}

// fake answers every request with status and body, and counts them.
func fake(t *testing.T, status int, ctype, body string) (string, *atomic.Int32) {
	var n atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Type", ctype)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(hs.Close)
	return hs.URL, &n
}

// connected is a process whose saved connection is server.
func connected(t *testing.T, server string) *testProc {
	t.Helper()
	return connectedAs(t, conn{Server: server, Token: "tok", Device: "dv_1"})
}

// connectedAs is a process whose saved connection is c.
func connectedAs(t *testing.T, c conn) *testProc {
	t.Helper()
	p := testEnv(t)
	if err := saveConn(p.env, c); err != nil {
		t.Fatal(err)
	}
	return p
}

// Each exit code of cli.md §3, from what causes it.
func TestExitCodes(t *testing.T) {
	s := newServer(t)
	html, _ := fake(t, http.StatusBadGateway, "text/html", "<html><body>502 Bad Gateway</body></html>")
	html200, _ := fake(t, http.StatusOK, "text/html", "<html>sign in</html>")
	unavailable, _ := fake(t, http.StatusServiceUnavailable, "application/json", `{"error":{"code":"unavailable","message":"starting"}}`)
	new5xx, _ := fake(t, http.StatusInternalServerError, "application/json", `{"error":{"code":"brand_new","message":"x"}}`)
	new4xx, _ := fake(t, http.StatusConflict, "application/json", `{"error":{"code":"brand_new","message":"x"}}`)
	down := closedAddr(t)
	nullPair, _ := fake(t, http.StatusCreated, "application/json", `null`)
	const dev = `{"id":"dv_9","name":"x","created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z"}`
	blankToken, _ := fake(t, http.StatusCreated, "application/json", `{"device":`+dev+`,"token":" "}`)
	revokedPair, _ := fake(t, http.StatusCreated, "application/json",
		`{"device":{"id":"dv_9","name":"x","created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z","revoked_at":"2026-11-30T00:00:01Z"},"token":"t0k"}`)
	noTime, _ := fake(t, http.StatusCreated, "application/json", `{"device":{"id":"dv_9","name":"x"},"token":"t0k"}`)
	nullDevice, _ := fake(t, http.StatusOK, "application/json", `{"devices":[null]}`)
	huge, _ := fake(t, http.StatusOK, "application/json", strings.Repeat(" ", maxAnswer)+`{"devices":[]}`)
	okPair, _ := fake(t, http.StatusOK, "application/json", `{"device":{"id":"dv_9","name":"x"},"token":"t"}`)
	noToken, _ := fake(t, http.StatusCreated, "application/json", `{"device":{"id":"dv_9","name":"x"}}`)
	emptyPairing, _ := fake(t, http.StatusCreated, "application/json", `{}`)
	nullList, _ := fake(t, http.StatusOK, "application/json", `null`)
	good, goodCalls := fake(t, http.StatusOK, "application/json", `{"devices":[]}`)
	redirect := httptest.NewServer(http.RedirectHandler(good+"/api/v1/devices", http.StatusFound)).URL
	far, farCalls := fake(t, http.StatusOK, "application/json", `{}`)
	nullAgents, _ := fake(t, http.StatusOK, "application/json", `{"agents":null}`)
	halfAgent, _ := fake(t, http.StatusOK, "application/json", `{"agents":[{"id":"ag_1","name":"lead"}]}`)

	for _, c := range []struct {
		name   string
		p      *testProc
		args   []string
		code   int
		stderr string
	}{
		{"wrong code", testEnv(t), []string{"connect", s.url, "--code", "AAAA-AAAA"}, exitNo, "factory: pairing_code_invalid: "},
		{"unknown code, 4xx", connected(t, new4xx), []string{"device", "ls"}, exitNo, "factory: brand_new: x"},
		{"no command", testEnv(t), nil, exitUsage, "usage: factory"},
		{"unknown command", testEnv(t), []string{"nope"}, exitUsage, `unknown command "nope"`},
		{"device alone", testEnv(t), []string{"device"}, exitUsage, `unknown command "device"`},
		{"unknown flag", connected(t, far), []string{"device", "ls", "--nope"}, exitUsage, "usage: factory device ls"},
		{"extra argument", connected(t, far), []string{"device", "ls", "x"}, exitUsage, "usage: factory device ls"},
		{"missing argument", connected(t, far), []string{"device", "revoke"}, exitUsage, "usage: factory device revoke <device id>"},
		{"not a url", testEnv(t), []string{"connect", "ftp://x", "--code", "C"}, exitUsage, "not http(s)"},
		{"plain http to another machine", testEnv(t), []string{"connect", "http://10.255.255.1:8080", "--code", "C"}, exitUsage, "--allow-http"},
		{"no code", testEnv(t), []string{"connect", s.url}, exitUsage, "no pairing code"},
		{"no connection", testEnv(t), []string{"device", "ls"}, exitNotConnected, "run factory connect"},
		{"unknown flag, no connection", testEnv(t), []string{"device", "ls", "--bogus"}, exitUsage, "usage: factory device ls"},
		{"missing argument, no connection", testEnv(t), []string{"device", "revoke"}, exitUsage, "usage: factory device revoke"},
		{"redirect", connected(t, redirect), []string{"device", "ls"}, exitNoAnswer, "302 Found from something that is not factoryd"},
		{"pair answers null", testEnv(t), []string{"connect", nullPair, "--code", "C"}, exitNoAnswer, "may be used up"},
		{"pair answers unavailable", testEnv(t), []string{"connect", unavailable, "--code", "C"}, exitNoAnswer, "may be used up"},
		{"pair answers a blank token", testEnv(t), []string{"connect", blankToken, "--code", "C"}, exitNoAnswer, "not the API's answer"},
		{"pair answers a revoked device", testEnv(t), []string{"connect", revokedPair, "--code", "C"}, exitNoAnswer, "not the API's answer"},
		{"pair answers a device with no time", testEnv(t), []string{"connect", noTime, "--code", "C"}, exitNoAnswer, "not the API's answer"},
		{"devices answer [null]", connected(t, nullDevice), []string{"device", "ls"}, exitNoAnswer, "not the API's answer"},
		{"an answer over the limit", connected(t, huge), []string{"device", "ls"}, exitNoAnswer, "an answer over"},
		{"pair answers 200", testEnv(t), []string{"connect", okPair, "--code", "C"}, exitNoAnswer, "200 OK from something that is not factoryd"},
		{"pair answers no token", testEnv(t), []string{"connect", noToken, "--code", "C"}, exitNoAnswer, "not the API's answer"},
		{"pairings answer {}", connected(t, emptyPairing), []string{"device", "pair"}, exitNoAnswer, "not the API's answer"},
		{"devices answer null", connected(t, nullList), []string{"device", "ls"}, exitNoAnswer, "not the API's answer"},
		{"revoke answers a 200 page", connected(t, html200), []string{"device", "revoke", "dv_2"}, exitNoAnswer, "200 OK from something that is not factoryd"},
		{"server down, connect", testEnv(t), []string{"connect", down, "--code", "C"}, exitNoAnswer, "the server was not reached): POST /api/v1/pair"},
		{"server down", connected(t, down), []string{"device", "ls"}, exitNoAnswer, "the server was not reached): GET /api/v1/devices"},
		{"a proxy's HTML", connected(t, html), []string{"device", "ls"}, exitNoAnswer, "502 Bad Gateway from something that is not factoryd"},
		{"a proxy's HTML with 200", connected(t, html200), []string{"device", "pair"}, exitNoAnswer, "200 OK from something that is not factoryd"},
		{"unavailable", connected(t, unavailable), []string{"device", "ls"}, exitNoAnswer, "factory: unavailable: starting"},
		{"agents answer null", connected(t, nullAgents), []string{"agent", "ls"}, exitNoAnswer, "not the API's answer"},
		{"an agent that is not whole", connected(t, halfAgent), []string{"agent", "set", "lead", "--model", "m"}, exitNoAnswer, "not the API's answer"},
		{"agent set with nothing to change", connected(t, far), []string{"agent", "set", "lead"}, exitUsage, "usage: factory agent set"},
		{"agent create, bad --pod", connected(t, far), []string{"agent", "create", "x", "--pod", "never"}, exitUsage, "usage: factory agent create"},
		{"unknown code, 5xx", connected(t, new5xx), []string{"device", "ls"}, exitNoAnswer, "factory: brand_new: x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errs := cli(t, c.p, c.args...)
			if code != c.code || !strings.Contains(errs, c.stderr) || out != "" {
				t.Errorf("exit %d, want %d; stdout %q; stderr %q, want %q", code, c.code, out, errs, c.stderr)
			}
			if _, err := os.Stat(c.p.configFile()); c.args != nil && c.args[0] == "connect" && err == nil {
				t.Error("a failed connect saved a connection")
			}
		})
	}
	if n := farCalls.Load(); n != 0 {
		t.Errorf("a wrong command line sent %d requests", n)
	}
	if _, _, errs := cli(t, testEnv(t), "connect", down, "--code", "C"); strings.Contains(errs, "may be used up") {
		t.Error("a pair that never reached the server says the code may be used up")
	}
	if n := goodCalls.Load(); n != 0 {
		t.Errorf("the redirect was followed (%d requests)", n)
	}
}

// Review #61 r1: an answer that is not a whole device and token leaves the
// saved connection as it was.
func TestABadPairAnswerKeepsTheConnection(t *testing.T) {
	nullPair, _ := fake(t, http.StatusCreated, "application/json", `null`)
	p := connected(t, "https://old.example")
	before, _ := os.ReadFile(p.configFile())
	blank, _ := fake(t, http.StatusCreated, "application/json",
		`{"device":{"id":"dv_9","name":"x","created_at":"2026-11-30T00:00:00Z","last_seen":"2026-11-30T00:00:00Z"},"token":" "}`)
	for _, srv := range []string{nullPair, blank} {
		if code, _, _ := cli(t, p, "connect", srv, "--code", "C"); code != exitNoAnswer {
			t.Errorf("exit %d", code)
		}
	}
	if after, _ := os.ReadFile(p.configFile()); string(after) != string(before) {
		t.Errorf("the connection changed: %s", after)
	}
}

// A flag whose value is "--" keeps the flags after it flags.
func TestConnectWithADashDashName(t *testing.T) {
	s := newServer(t)
	p := testEnv(t)
	var d wire.Device
	code, out, errs := cli(t, p, "connect", "--name", "--", s.url, "--code", s.code(t), "--json")
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, errs)
	}
	strict(t, out, &d)
	if d.Name != "--" {
		t.Errorf("%+v", d)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// Review #61 r1 (and #37 r1 before it): every command whose output did not
// get out ends with an error, never 0. A new command gets a line here, or
// this fails.
func TestEveryCommandFailsWhenStdoutFails(t *testing.T) {
	s := newServer(t)
	bin := filepath.Join(t.TempDir(), "fakeadapter")
	if out, err := exec.Command("go", "build", "-o", bin, "../../proto/adapter/fakeadapter").CombinedOutput(); err != nil {
		t.Fatalf("build fakeadapter: %v\n%s", err, out)
	}
	a := testEnv(t)
	if code, _, errs := cli(t, a, "connect", s.url, "--code", s.code(t)); code != exitOK {
		t.Fatal(errs)
	}
	var c conn
	raw, _ := os.ReadFile(a.configFile())
	json.Unmarshal(raw, &c)
	if code, _, errs := cli(t, a, "agent", "create", "rp", "--harness", "pi", "--model", "m"); code != exitOK {
		t.Fatal(errs)
	}
	if code, _, errs := cli(t, a, "agent", "create", "rc", "--parent", "rp"); code != exitOK {
		t.Fatal(errs)
	}
	_, childPodTok, err := s.svc.NewPodRun(context.Background(), domain.AgentID(agents(t, a)["rc"].ID), "")
	if err != nil {
		t.Fatal(err)
	}
	podProc := testEnv(t)
	podProc.vars["FACTORY_SERVER_URL"] = s.url
	podProc.vars["FACTORY_TOKEN"] = childPodTok
	n := 0
	args := map[string]func() []string{
		"connect":       func() []string { return []string{s.url, "--code", s.code(t)} },
		"device pair":   func() []string { return nil },
		"device ls":     func() []string { return nil },
		"device revoke": func() []string { return []string{c.Device} },
		"agent create":  func() []string { n++; return []string{fmt.Sprint("a", n), "--harness", "pi", "--model", "m"} },
		"agent ls":      func() []string { return nil },
		"agent set":     func() []string { n++; return []string{"a1", "--model", fmt.Sprint("m", n)} },
		"abort":         func() []string { return []string{sendTurn(t, a, "a1")} },
		"ask":           func() []string { return []string{"a1", "hi", "--no-wait"} },
		"report":        func() []string { return []string{"done"} },
		"log": func() []string { // a turn that is done: its stream ends
			id := sendTurn(t, a, "a1")
			if code, _, errs := cli(t, a, "abort", id); code != exitOK {
				t.Fatal(errs)
			}
			return []string{id}
		},
		"audit":   func() []string { return nil },
		"search":  func() []string { return []string{"hi"} },
		"handoff": func() []string { return []string{"rc"} },
		"watch create": func() []string {
			return []string{"rc", "--interval", "30s", "--prompt", "check tests", "--eval-command", "go test ./...", "--paused"}
		},
		"watch ls": func() []string { return nil },
		"watch pause": func() []string {
			_, out, errs := cli(t, a, "watch", "create", "rc", "--interval", "30s", "--prompt", "p", "--eval-command", "true", "--json")
			if errs != "" {
				t.Fatal(errs)
			}
			var w wire.Watch
			if err := json.Unmarshal([]byte(out), &w); err != nil {
				t.Fatal(err)
			}
			return []string{w.ID}
		},
		"watch reset": func() []string {
			_, out, errs := cli(t, a, "watch", "create", "rc", "--interval", "30s", "--prompt", "p2", "--eval-command", "true", "--paused", "--json")
			if errs != "" {
				t.Fatal(errs)
			}
			var w wire.Watch
			if err := json.Unmarshal([]byte(out), &w); err != nil {
				t.Fatal(err)
			}
			return []string{w.ID}
		},
		"adapter-test": func() []string {
			return []string{"-ready-timeout=2s", "-turn-timeout=10s", "-abort-timeout=5s", "-exit-timeout=2s", "--", bin}
		},
		"login add": func() []string {
			return []string{"claude-max", "--harness", "pi"}
		},
		"login ls": func() []string { return nil },
		"login rm": func() []string {
			_, out, errs := cli(t, a, "login", "add", "rm-grp", "--harness", "pi", "--json")
			if errs != "" {
				t.Fatal(errs)
			}
			var l wire.Login
			if err := json.Unmarshal([]byte(out), &l); err != nil {
				t.Fatal(err)
			}
			return []string{l.ID}
		},
		"login push": func() []string {
			_, out, errs := cli(t, a, "login", "add", "push-grp", "--harness", "pi", "--json")
			if errs != "" {
				t.Fatal(errs)
			}
			var l wire.Login
			if err := json.Unmarshal([]byte(out), &l); err != nil {
				t.Fatal(err)
			}
			cf := filepath.Join(t.TempDir(), "cred.json")
			if err := os.WriteFile(cf, []byte(`{"tok":"k"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{l.ID, "--valid-until", time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "--file", cf}
		},
	}
	// device revoke goes last: it ends a's connection.
	order := slices.Clone(commands)
	slices.SortStableFunc(order, func(x, y command) int { return cmpBool(x.name == "device revoke", y.name == "device revoke") })
	for _, cmd := range order {
		mk, ok := args[cmd.name]
		if !ok {
			t.Errorf("no case for %q: add one", cmd.name)
			continue
		}
		for _, asJSON := range []bool{false, true} {
			if asJSON && (cmd.name == "adapter-test" || cmd.name == "device revoke" || cmd.name == "login rm") {
				continue
			}
			p := a
			switch cmd.name {
			case "connect":
				p = testEnv(t)
			case "report":
				p = podProc
			}
			argv := append(strings.Fields(cmd.name), mk()...)
			if asJSON {
				argv = append(argv, "--json")
			}
			e := p.env
			e.stdout, e.stderr = failingWriter{}, io.Discard
			if code := run(context.Background(), argv, e); code == exitOK {
				t.Errorf("%v: exit 0 with stdout failing", argv)
			}
		}
	}
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// Review #61 r2: the default path too, from a config directory with "..".
func TestDefaultConfigPathUnderASymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a", "b"), filepath.Join(root, "link")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	p := testEnv(t)
	p.dir = root + "/link/.."
	if err := saveConn(p.env, conn{Server: "https://a.example", Token: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "a", "factory", "config.json")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(root, "factory")); err == nil {
		t.Error("saved beside the link")
	}
}

// Review #41 r2, #61 r1 and r2: the CLI never cleans a path before the OS
// reads it. filepath.Join, Dir, Clean, Abs and Rel all fold ".." first; use
// joinRaw and parentOf (conn.go).
func TestNoPathCleaning(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	bad := regexp.MustCompile(`filepath\.(Join|Dir|Clean|Abs|Rel)\(`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if bad.MatchString(line) && !strings.HasPrefix(strings.TrimSpace(line), "//") {
				t.Errorf("%s:%d: %s cleans the path before the OS reads it; use joinRaw or parentOf (conn.go)", f, i+1, bad.FindString(line))
			}
		}
	}
}

// Review #61 r1: config paths are used as the OS reads them. Under a
// symlink, "link/../x" is beside link's target, not beside link.
func TestSaveConnUnderASymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "link")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	p := testEnv(t)
	p.vars["FACTORY_CONFIG"] = root + "/link/../new/config.json"
	want := conn{Server: "https://a.example", Token: "t"}
	if err := saveConn(p.env, want); err != nil {
		t.Fatal(err)
	}
	if got, err := loadConn(p.env); err != nil || got != want {
		t.Errorf("load: %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "a", "new", "config.json")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(root, "new")); err == nil {
		t.Error("a directory beside the link")
	}
}

// SIGINT or SIGTERM while a call waits: 130.
func TestInterrupted(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hs.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if code, _, errs := cliCtx(ctx, connected(t, hs.URL), "device", "ls"); code != exitInterrupted {
		t.Errorf("exit %d: %s", code, errs)
	}
}

// FACTORY_SERVER_URL and FACTORY_TOKEN, both set, come before the file;
// one of them alone is an error, and nothing is sent.
func TestConnectionFromTheEnvironment(t *testing.T) {
	var auth atomic.Value
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		io.WriteString(w, `{"devices":[]}`)
	}))
	defer hs.Close()
	file, fileCalls := fake(t, http.StatusOK, "application/json", `{"devices":[]}`)
	p := connected(t, file)
	p.vars["FACTORY_SERVER_URL"], p.vars["FACTORY_TOKEN"] = hs.URL+"/", "pod-token"
	if code, _, errs := cli(t, p, "device", "ls"); code != exitOK || auth.Load() != "Bearer pod-token" || fileCalls.Load() != 0 {
		t.Fatalf("exit %d %s; Authorization %v; the file's server got %d", code, errs, auth.Load(), fileCalls.Load())
	}
	for _, only := range []string{"FACTORY_SERVER_URL", "FACTORY_TOKEN"} {
		p := connected(t, file)
		p.vars[only] = "x"
		if code, _, errs := cli(t, p, "device", "ls"); code != exitNo || !strings.Contains(errs, "set both") {
			t.Errorf("%s alone: exit %d, %q", only, code, errs)
		}
	}
	if n := fileCalls.Load(); n != 0 {
		t.Errorf("the file's server got %d requests", n)
	}
	// FACTORY_CONFIG names the file.
	p = testEnv(t)
	p.vars["FACTORY_CONFIG"] = filepath.Join(t.TempDir(), "other.json")
	if err := saveConn(p.env, conn{Server: file, Token: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.vars["FACTORY_CONFIG"]); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := cli(t, p, "device", "ls"); code != exitOK || fileCalls.Load() != 1 {
		t.Errorf("FACTORY_CONFIG: exit %d", code)
	}
	// A server with a user, a query or a fragment is not called, from the
	// environment or the file, and the error does not repeat it: the CLI
	// prints the server and pins to it (review #75 r3).
	for _, bad := range []string{"http://me:pw-secret@127.0.0.1:1", file + "/?route=pw-secret", file + "#pw-secret", "pw-secret"} {
		p := testEnv(t)
		p.vars["FACTORY_SERVER_URL"], p.vars["FACTORY_TOKEN"] = bad, "t"
		q := connectedAs(t, conn{Server: bad, Token: "t"})
		for _, r := range []*testProc{p, q} {
			if code, _, errs := cli(t, r, "device", "ls"); code != exitNo || strings.Contains(errs, "pw-secret") {
				t.Errorf("%q: exit %d, %q", bad, code, errs)
			}
		}
	}
	if n := fileCalls.Load(); n != 1 {
		t.Errorf("the file's server got %d requests", n)
	}
	// An IPv6 zone reads as written, from the environment and the file
	// (review #75 r4).
	zone := "http://[::1%25lo]:1/p"
	p = testEnv(t)
	p.vars["FACTORY_SERVER_URL"], p.vars["FACTORY_TOKEN"] = zone, "t"
	for _, r := range []*testProc{p, connectedAs(t, conn{Server: zone, Token: "t"})} {
		if c, err := loadConn(r.env); err != nil || c.Server != zone {
			t.Errorf("a zone: %q, %v", c.Server, err)
		}
	}
	// A file that is not a connection names its path, not its content.
	p = testEnv(t)
	os.MkdirAll(filepath.Dir(p.configFile()), 0o700)
	os.WriteFile(p.configFile(), []byte(`secret-looking garbage`), 0o600)
	if code, _, errs := cli(t, p, "device", "ls"); code != exitNo || !strings.Contains(errs, p.configFile()) || strings.Contains(errs, "garbage") {
		t.Errorf("bad file: exit %d, %q", code, errs)
	}
}

// A save that dies before its rename leaves the old file whole, and no
// other file beside it.
func TestSaveConnKeepsTheOldFileOnACrash(t *testing.T) {
	p := testEnv(t)
	old := conn{Server: "https://a.example", Token: "old"}
	if err := saveConn(p.env, old); err != nil {
		t.Fatal(err)
	}
	testHookBeforeRename = func() error { return errors.New("crash") }
	defer func() { testHookBeforeRename = nil }()
	if err := saveConn(p.env, conn{Server: "https://b.example", Token: "new"}); err == nil {
		t.Fatal("the save did not fail")
	}
	got, err := loadConn(p.env)
	if err != nil || got != old {
		t.Errorf("after the crash: %+v, %v", got, err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(p.configFile())); len(ents) != 1 {
		t.Errorf("%d files beside it", len(ents))
	}
	testHookBeforeRename = nil
	if err := saveConn(p.env, conn{Server: "https://b.example", Token: "new"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p.configFile()); err != nil || fi.Mode() != 0o600 {
		t.Errorf("replaced: %v %v", fi.Mode(), err)
	}
}

func TestCheckServerURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://factory.example.com":        "https://factory.example.com",
		"https://factory.example.com/":       "https://factory.example.com",
		"https://example.com:8443/factory/":  "https://example.com:8443/factory",
		"http://localhost:8080":              "http://localhost:8080",
		"http://127.0.0.1:8080":              "http://127.0.0.1:8080",
		"http://127.0.0.2":                   "http://127.0.0.2",
		"http://[::1]:8080":                  "http://[::1]:8080",
		"http://10.0.0.5:8080":               "",
		"http://factory.lan":                 "",
		"http://localhost.evil.example":      "",
		"https://user:pw@factory.example":    "",
		"https://factory.example/?x=1":       "",
		"https://factory.example/#frag":      "",
		"ftp://factory.example":              "",
		"factory.example":                    "",
		"https://":                           "",
		"https:factory.example":              "",
		"https://factory.example/a%20b/":     "https://factory.example/a%20b",
		"HTTPS://factory.example":            "https://factory.example",
		"https://factory.example?":           "",
		"http://[::ffff:127.0.0.1]:80/":      "http://[::ffff:127.0.0.1]:80",
		"https://factory.example/api/v1/../": "https://factory.example/api/v1/..",
		"http://[::1%25lo]:8080/":            "", // a zone is not loopback: http needs --allow-http
	} {
		got, err := checkServerURL(raw, false)
		if (err == nil) != (want != "") || got != want {
			t.Errorf("%q: %q, %v; want %q", raw, got, err, want)
		}
		if err == nil {
			readsBack(t, got)
		}
		if err != nil && strings.Contains(err.Error(), "pw") {
			t.Errorf("%q: the error repeats the URL", raw)
		}
	}
	if got, err := checkServerURL("http://10.0.0.5:8080", true); err != nil || got != "http://10.0.0.5:8080" {
		t.Errorf("--allow-http: %q, %v", got, err)
	}
	// An IPv6 zone stays escaped, so the address parses again (review #75
	// r4): loadConn reads saved and environment servers through here.
	for _, raw := range []string{"http://[::1%25lo]:8080/", "https://[fe80::1%25eth0]:8443/factory/"} {
		got, err := checkServerURL(raw, true)
		if err != nil || got != strings.TrimSuffix(raw, "/") {
			t.Errorf("%q: %q, %v", raw, got, err)
		}
		readsBack(t, got)
	}
}

// readsBack: server, as connect saves it (checkServerURL's), is read back
// as it is from the file and from FACTORY_SERVER_URL: the one address
// rule gives the same on every path (review #75 r4).
func readsBack(t *testing.T, server string) {
	t.Helper()
	p := testEnv(t)
	if err := saveConn(p.env, conn{Server: server, Token: "t"}); err != nil {
		t.Fatal(err)
	}
	q := testEnv(t)
	q.vars["FACTORY_SERVER_URL"], q.vars["FACTORY_TOKEN"] = server, "t"
	for _, r := range []*testProc{p, q} {
		if c, err := loadConn(r.env); err != nil || c.Server != server {
			t.Errorf("%q read back: %q, %v", server, c.Server, err)
		}
	}
}

// Flags anywhere (Shared 2026-11-30-agent-update-cli, proof/args_test.go).
func TestParse(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		pos     []string
		model   string
		subtree bool
		fail    bool
	}{
		{[]string{"lead", "--model", "m2"}, []string{"lead"}, "m2", false, false},
		{[]string{"--model", "m2", "lead"}, []string{"lead"}, "m2", false, false},
		{[]string{"lead", "--subtree", "x", "--model=m2", "y"}, []string{"lead", "x", "y"}, "m2", true, false},
		{[]string{"lead", "--", "--model", "m2"}, []string{"lead", "--model", "m2"}, "", false, false},
		{[]string{"--subtree", "--", "-1 + 1 is?"}, []string{"-1 + 1 is?"}, "", true, false},
		{[]string{"lead", "--", "a", "--", "b"}, []string{"lead", "a", "--", "b"}, "", false, false},
		{[]string{"--model", "--", "lead"}, []string{"lead"}, "--", false, false},             // "--" as a flag's value is that value
		{[]string{"--model", "--", "lead", "--subtree"}, []string{"lead"}, "--", true, false}, // review #61 r1: and flags after it are still flags
		{[]string{"-model", "m", "-subtree=false", "x"}, []string{"x"}, "m", false, false},
		{[]string{"--subtree=nope"}, nil, "", false, true},
		{[]string{"---model", "m"}, nil, "", false, true},
		{[]string{"lead", "-"}, []string{"lead", "-"}, "", false, false}, // "-" is an argument (stdin)
		{[]string{"lead", "--nope"}, nil, "", false, true},
		{[]string{"lead", "--model"}, nil, "", false, true},
		{nil, nil, "", false, false},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		model := fs.String("model", "", "")
		subtree := fs.Bool("subtree", false, "")
		pos, err := parse(fs, tc.args)
		if (err != nil) != tc.fail || (err != nil && !errors.Is(err, errUsage)) {
			t.Errorf("%q: err %v", tc.args, err)
			continue
		}
		if tc.fail {
			continue
		}
		if !reflect.DeepEqual(pos, tc.pos) || *model != tc.model || *subtree != tc.subtree {
			t.Errorf("%q: pos %q model %q subtree %v; want %q %q %v", tc.args, pos, *model, *subtree, tc.pos, tc.model, tc.subtree)
		}
	}
}
