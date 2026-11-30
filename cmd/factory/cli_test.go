package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/api"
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
}

func newServer(t *testing.T) *server {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	svc := api.New(st, api.Rules{}, nil, nil)
	hs := httptest.NewServer(api.NewHandler(svc, ""))
	t.Cleanup(func() { hs.Close(); st.Close() })
	return &server{url: hs.URL, svc: svc}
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
	p := testEnv(t)
	if err := saveConn(p.env, conn{Server: server, Token: "tok", Device: "dv_1"}); err != nil {
		t.Fatal(err)
	}
	return p
}

// closedAddr is an address nothing listens on.
func closedAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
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
	far, farCalls := fake(t, http.StatusOK, "application/json", `{}`)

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
		{"server down, connect", testEnv(t), []string{"connect", down, "--code", "C"}, exitNoAnswer, "factory: no answer: POST /api/v1/pair"},
		{"server down", connected(t, down), []string{"device", "ls"}, exitNoAnswer, "factory: no answer: GET /api/v1/devices"},
		{"a proxy's HTML", connected(t, html), []string{"device", "ls"}, exitNoAnswer, "502 Bad Gateway from something that is not factoryd"},
		{"a proxy's HTML with 200", connected(t, html200), []string{"device", "pair"}, exitNoAnswer, "not the API's answer"},
		{"unavailable", connected(t, unavailable), []string{"device", "ls"}, exitNoAnswer, "factory: unavailable: starting"},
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
	} {
		got, err := checkServerURL(raw, false)
		if (err == nil) != (want != "") || got != want {
			t.Errorf("%q: %q, %v; want %q", raw, got, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "pw") {
			t.Errorf("%q: the error repeats the URL", raw)
		}
	}
	if got, err := checkServerURL("http://10.0.0.5:8080", true); err != nil || got != "http://10.0.0.5:8080" {
		t.Errorf("--allow-http: %q, %v", got, err)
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
		{[]string{"--model", "--", "lead"}, []string{"lead"}, "--", false, false}, // "--" as a flag's value is that value
		{[]string{"lead", "-"}, []string{"lead", "-"}, "", false, false},          // "-" is an argument (stdin)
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
