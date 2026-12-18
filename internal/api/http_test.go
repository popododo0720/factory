package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/openapidoc"
	wire "github.com/popododo0720/factory/proto/api"
)

type client struct {
	t   *testing.T
	srv *httptest.Server
}

func (f *fixture) serve(t *testing.T) *client {
	srv := httptest.NewServer(NewHandler(f.svc, "https://factory.example/"))
	t.Cleanup(srv.Close)
	return &client{t, srv}
}

// do sends one request; header are extra headers.
func (c *client) do(method, path, body string, header ...string) *http.Response {
	c.t.Helper()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(method, c.srv.URL+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func bearer(token string) []string { return []string{"Authorization", "Bearer " + token} }

// read decodes the body into v, checking the status first.
func read(t *testing.T, resp *http.Response, status int, v any) {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		t.Fatalf("%s %s: status %d, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, status, b)
	}
	// Rationale 4-6: the JSON is not escaped for HTML, so no browser may
	// read an answer as HTML.
	if resp.Header.Get("Content-Type") == "application/json" && resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s %s: JSON without X-Content-Type-Options: nosniff", resp.Request.Method, resp.Request.URL.Path)
	}
	if v != nil {
		if err := json.Unmarshal(b, v); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
	}
}

// failure checks an error answer: status, JSON body, code.
func failure(t *testing.T, resp *http.Response, status int, code wire.ErrorCode) wire.Error {
	t.Helper()
	var e wire.ErrorResponse
	read(t, resp, status, &e)
	if e.Error.Code != code || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%s %s: %+v (%s), want %s", resp.Request.Method, resp.Request.URL.Path, e, resp.Header.Get("Content-Type"), code)
	}
	return e.Error
}

func (c *client) pair(code, name string) wire.Paired {
	c.t.Helper()
	b, _ := json.Marshal(wire.PairRequest{Code: code, Name: name})
	resp := c.do("POST", "/api/v1/pair", string(b))
	var p wire.Paired
	read(c.t, resp, http.StatusCreated, &p)
	if resp.Header.Get("Cache-Control") != "no-store" {
		c.t.Error("token answer may be cached")
	}
	return p
}

// The whole flow over HTTP, as `factoryd pair` and two clients do it.
func TestHTTPFlow(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	first, _ := f.svc.NewLocalPairing(ctx) // factoryd pair
	laptop := c.pair(strings.ToLower(first.Code), "laptop")
	if laptop.Token == "" || !strings.HasPrefix(laptop.Device.ID, "dv_") || laptop.Device.Name != "laptop" {
		t.Fatalf("paired %+v", laptop)
	}

	resp := c.do("POST", "/api/v1/pairings", "", bearer(laptop.Token)...)
	var p wire.Pairing
	read(t, resp, http.StatusCreated, &p)
	if !p.ExpiresAt.Equal(t0.Add(CodeTTL)) || p.Link != "https://factory.example/#pair="+p.Code || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("pairing %+v", p)
	}
	f.clk.add(time.Minute) // the list is oldest first
	phone := c.pair(p.Code, "phone")

	var list wire.DeviceList
	read(t, c.do("GET", "/api/v1/devices", "", bearer(phone.Token)...), http.StatusOK, &list)
	if len(list.Devices) != 2 || list.Devices[0].ID != laptop.Device.ID || list.Devices[1].ID != phone.Device.ID {
		t.Errorf("devices %+v", list)
	}

	read(t, c.do("DELETE", "/api/v1/devices/"+phone.Device.ID, "", bearer(laptop.Token)...), http.StatusNoContent, nil)
	failure(t, c.do("GET", "/api/v1/devices", "", bearer(phone.Token)...), http.StatusUnauthorized, wire.ErrUnauthenticated)
	read(t, c.do("GET", "/api/v1/devices", "", bearer(laptop.Token)...), http.StatusOK, &list)
	if list.Devices[1].RevokedAt == nil {
		t.Errorf("revoked device %+v", list.Devices[1])
	}
	read(t, c.do("DELETE", "/api/v1/devices/"+laptop.Device.ID, "", bearer(laptop.Token)...), http.StatusNoContent, nil) // sign out
	failure(t, c.do("GET", "/api/v1/devices", "", bearer(laptop.Token)...), http.StatusUnauthorized, wire.ErrUnauthenticated)
}

// The token is read from the Authorization header and from nowhere else.
func TestTokenOnlyInTheAuthorizationHeader(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token

	read(t, c.do("GET", "/api/v1/devices", "", "Authorization", "bearer "+tok), http.StatusOK, nil) // the scheme is case-insensitive
	for name, req := range map[string][]string{
		"no header":   nil,
		"no scheme":   {"Authorization", tok},
		"basic":       {"Authorization", "Basic " + tok},
		"cookie":      {"Cookie", "token=" + tok},
		"other field": {"X-Token", tok},
	} {
		if e := failure(t, c.do("GET", "/api/v1/devices", "", req...), http.StatusUnauthorized, wire.ErrUnauthenticated); strings.Contains(e.Message, tok) {
			t.Errorf("%s: the answer repeats the token", name)
		}
	}
	for _, q := range []string{"?token=", "?access_token=", "?authorization=Bearer%20"} {
		failure(t, c.do("GET", "/api/v1/devices"+q+tok, ""), http.StatusUnauthorized, wire.ErrUnauthenticated)
	}
}

// Every failure is a JSON ErrorResponse with the code's status.
func TestErrorsAreJSON(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token

	failure(t, c.do("GET", "/api/v1/nope", ""), http.StatusNotFound, wire.ErrNotFound)
	failure(t, c.do("GET", "/", ""), http.StatusNotFound, wire.ErrNotFound)
	resp := c.do("GET", "/api/v1/pair", "")
	failure(t, resp, http.StatusMethodNotAllowed, wire.ErrInvalid)
	if resp.Header.Get("Allow") != "POST" {
		t.Errorf("Allow %q", resp.Header.Get("Allow"))
	}
	failure(t, c.do("PUT", "/api/v1/devices/dv_1", "", bearer(tok)...), http.StatusMethodNotAllowed, wire.ErrInvalid)
	if e := failure(t, c.do("DELETE", "/api/v1/devices/dv_nope-secret", "", bearer(tok)...), http.StatusNotFound, wire.ErrNotFound); strings.Contains(e.Message, "secret") {
		t.Errorf("message %q repeats the id", e.Message)
	}
	for name, body := range map[string]string{
		"empty":        ``,
		"null":         `null`,
		"array":        `[]`,
		"broken":       `{"code":`,
		"two objects":  `{"code":"x","name":"y"}{}`,
		"wrong type":   `{"code":1,"name":"y"}`,
		"too big":      `{"code":"x","name":"` + strings.Repeat("a", maxBody) + `"}`,
		"no name":      `{"code":"K7QD-2M9X"}`,
		"control char": `{"code":"K7QD-2M9X","name":"a\u0007b"}`,
	} {
		if e := failure(t, c.do("POST", "/api/v1/pair", body), http.StatusBadRequest, wire.ErrInvalid); e.Message == "" {
			t.Errorf("%s: no message", name)
		}
	}
	// A newer client's extra field is ignored.
	p, _ := f.svc.NewLocalPairing(ctx)
	read(t, c.do("POST", "/api/v1/pair", `{"code":"`+p.Code+`","name":"phone","platform":"ios"}`), http.StatusCreated, nil)
	failure(t, c.do("POST", "/api/v1/pair", `{"code":"ZZZZ-ZZZZ","name":"x"}`), http.StatusBadRequest, wire.ErrPairingCode)
	failure(t, c.do("POST", "/api/v1/pairings", ""), http.StatusUnauthorized, wire.ErrUnauthenticated)
}

// After too many wrong codes: 429, retry_after_s rounded up, the same number
// in Retry-After.
func TestLockedAnswersRetryAfter(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	for range MaxWrongCodes {
		failure(t, c.do("POST", "/api/v1/pair", `{"code":"nope","name":"x"}`), http.StatusBadRequest, wire.ErrPairingCode)
	}
	f.clk.add(LockFor - 1500*time.Millisecond) // 1.5 s left
	resp := c.do("POST", "/api/v1/pair", `{"code":"nope","name":"x"}`)
	e := failure(t, resp, http.StatusTooManyRequests, wire.ErrPairingLocked)
	if e.RetryAfterS != 2 || resp.Header.Get("Retry-After") != "2" {
		t.Errorf("retry after %d, header %q; want 2", e.RetryAfterS, resp.Header.Get("Retry-After"))
	}
	f.clk.add(1500*time.Millisecond - time.Nanosecond) // 1 ns left
	if e := failure(t, c.do("POST", "/api/v1/pair", `{"code":"x","name":"x"}`), http.StatusTooManyRequests, wire.ErrPairingLocked); e.RetryAfterS != 1 {
		t.Errorf("1 ns left: retry after %d, want 1", e.RetryAfterS)
	}
}

func TestRetryAfterS(t *testing.T) {
	for d, want := range map[time.Duration]int64{
		time.Nanosecond: 1, 0: 1, -time.Second: 1, time.Second: 1,
		time.Second + time.Nanosecond: 2, 1500 * time.Millisecond: 2, LockFor: 60,
	} {
		if got := retryAfterS(d); got != want {
			t.Errorf("%v: %d, want %d", d, got, want)
		}
	}
}

// brokenStore fails every read with an error that holds a secret.
type brokenStore struct{ Store }

var errSecret = errors.New("disk on fire at /secret/path")

func (brokenStore) DeviceByTokenHash(context.Context, []byte) (domain.Device, error) {
	return domain.Device{}, errSecret
}

// The server's own failure is "unavailable", without its text, in the answer
// and in the log; an incident id ties the two.
func TestInternalErrorsSayNothing(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	f := newFixture(t)
	svc := New(brokenStore{f.st}, testRules, f.clk.now, nil)
	srv := httptest.NewServer(NewHandler(svc, ""))
	defer srv.Close()
	c := &client{t, srv}
	e := failure(t, c.do("GET", "/api/v1/devices", "", bearer("x")...), http.StatusServiceUnavailable, wire.ErrUnavailable)
	if strings.Contains(e.Message, "secret") || strings.Contains(logged.String(), "secret") {
		t.Errorf("message %q, log %q", e.Message, logged.String())
	}
	id := regexp.MustCompile(`internal error ([0-9a-f]{12});`).FindStringSubmatch(e.Message)
	if id == nil || !strings.Contains(logged.String(), id[1]) {
		t.Errorf("message %q, log %q: no shared incident id", e.Message, logged.String())
	}
}

func TestPairingLink(t *testing.T) {
	for url, want := range map[string]string{
		"":                       "",
		"https://f.example":      "https://f.example/#pair=K7QD-2M9X",
		"https://f.example/":     "https://f.example/#pair=K7QD-2M9X",
		"https://f.example/sub/": "https://f.example/sub/#pair=K7QD-2M9X",
	} {
		if got := PairingLink(url, "K7QD-2M9X"); got != want {
			t.Errorf("%q: %q, want %q", url, got, want)
		}
	}
}

// Every 401 names the scheme to use (RFC 9110 §11.6.1); no other answer does.
func TestUnauthorizedSaysBearer(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	for _, req := range [][]string{nil, {"Authorization", "Bearer nope"}, {"Authorization", "Basic x"}} {
		resp := c.do("GET", "/api/v1/devices", "", req...)
		failure(t, resp, http.StatusUnauthorized, wire.ErrUnauthenticated)
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("%q: WWW-Authenticate %q", req, got)
		}
	}
	resp := c.do("POST", "/api/v1/pair", `{"code":"ZZZZ-ZZZZ","name":"x"}`)
	failure(t, resp, http.StatusBadRequest, wire.ErrPairingCode)
	if got := resp.Header.Get("WWW-Authenticate"); got != "" {
		t.Errorf("400: WWW-Authenticate %q", got)
	}
}

// Every route the handler serves is a path of openapi.yaml.
func TestRoutesAreInOpenAPI(t *testing.T) {
	paths := openapidoc.Load(t)["paths"]
	for route, methods := range map[string][]string{
		"/api/v1/pairings": {"post"}, "/api/v1/pair": {"post"}, "/api/v1/devices": {"get"}, "/api/v1/devices/{id}": {"delete"},
		"/api/v1/agents": {"post", "get"}, "/api/v1/agents/{id}": {"get", "patch"},
		"/api/v1/agents/{id}/turns": {"post"}, "/api/v1/agents/{id}/handoff": {"get"}, "/api/v1/report": {"post"}, "/api/v1/turns/{id}": {"get"},
		"/api/v1/turns/{id}/stream": {"get"}, "/api/v1/turns/{id}/abort": {"post"}, "/api/v1/follow": {"get"},
		"/api/v1/records": {"get"}, "/api/v1/records/search": {"get"},
		"/api/v1/watches": {"post", "get"}, "/api/v1/watches/{id}": {"get"},
		"/api/v1/watches/{id}/reset": {"post"}, "/api/v1/watches/{id}/pause": {"post"},
		"/api/v1/logins": {"post", "get"}, "/api/v1/logins/{id}": {"get", "delete"},
		"/api/v1/logins/{id}/credential": {"post"},
	} {
		for _, m := range methods {
			if _, ok := openapidoc.At(paths, route, m).(map[string]any); !ok {
				t.Errorf("openapi.yaml has no %s %s", m, route)
			}
		}
	}
}

// A browser on any origin may call the API: preflights are answered, and
// every answer allows the origin, without credentials.
func TestCORS(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	resp := c.do("OPTIONS", "/api/v1/devices", "", "Origin", "https://app.example",
		"Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "authorization")
	read(t, resp, http.StatusNoContent, nil)
	h := resp.Header
	if h.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(h.Get("Access-Control-Allow-Headers"), "Authorization") ||
		h.Get("Access-Control-Allow-Methods") != "GET, POST, PATCH, DELETE" || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("preflight headers %v", h)
	}
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token
	for _, resp := range []*http.Response{
		c.do("GET", "/api/v1/devices", "", append(bearer(tok), "Origin", "https://app.example")...),
		c.do("GET", "/api/v1/devices", "", "Origin", "https://app.example"),
	} {
		if resp.Header.Get("Access-Control-Allow-Origin") != "*" || resp.Header.Get("Access-Control-Expose-Headers") != "Retry-After" {
			t.Errorf("%d answer headers %v", resp.StatusCode, resp.Header)
		}
	}
	// A plain OPTIONS is not a preflight: it is a method this API has not.
	failure(t, c.do("OPTIONS", "/api/v1/devices", ""), http.StatusMethodNotAllowed, wire.ErrInvalid)
}

// A path the router would clean up is a JSON not_found, not an HTML redirect,
// and no error repeats the path.
func TestUncleanPathsAreJSON(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	for _, p := range []string{"/api/v1//devices", "/api/v1/./devices", "/api/v1/x/../devices", "/api/v1/devices/", "//api/v1/devices", "/api/v1/nope-secret"} {
		if e := failure(t, c.do("GET", p, ""), http.StatusNotFound, wire.ErrNotFound); strings.Contains(e.Message, "secret") || strings.Contains(e.Message, "/") {
			t.Errorf("%s: message %q repeats the path", p, e.Message)
		}
	}
}

// A body of the wrong shape is invalid before any rule: it does not use up a
// code and does not count as a wrong one.
func TestBodyShapeIsNotAWrongCode(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	p, _ := f.svc.NewLocalPairing(ctx)
	bodies := []string{
		`{"name":"x"}`,
		`{"code":null,"name":"x"}`,
		`{"code":1,"name":"x"}`,
		`{"Code":"` + p.Code + `","name":"x"}`,
		`{"code":"` + p.Code + `","code":"` + p.Code + `","name":"x"}`,
		`{"code":"` + p.Code + `"}`,
		`{"code":"` + p.Code + `","name":["x"]}`,
	}
	for range 2 {
		for _, b := range bodies {
			failure(t, c.do("POST", "/api/v1/pair", b), http.StatusBadRequest, wire.ErrInvalid)
		}
	}
	if 2*len(bodies) < MaxWrongCodes {
		t.Fatal("too few bodies to reach the lock")
	}
	c.pair(p.Code, "laptop") // not locked, and the code is still there
}

// Unknown fields are ignored whatever JSON they hold: a newer client may
// send a number no float64 holds.
func TestUnknownFieldsMayHoldAnyJSON(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	p, _ := f.svc.NewLocalPairing(ctx)
	var out wire.Paired
	read(t, c.do("POST", "/api/v1/pair", `{"code":"`+p.Code+`","name":"laptop","future":{"nested":[1e1000,-1e-1000,123456789012345678901234567890]}}`),
		http.StatusCreated, &out)
}
