package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/popododo0720/factory/proto/api"
)

// client calls the API of one connection. Every failure is one of three: an
// *apiError (the server said no), errNoAnswer, or the context's error;
// before the first call, also what loading the connection said.
type client struct {
	c    conn
	load func() (conn, error) // nil: c is set; else called once, by the first call
	http *http.Client
}

const (
	callTimeout = 30 * time.Second // one call, the answer read in full
	maxAnswer   = 16 << 20
)

// call sends one request with the token in the Authorization header. The
// answer is taken only with the status the API gives on success (want:
// 200, 201, 204) and, for want other than 204, a body that decodes into
// out; ok then says whether out holds what the command needs (nil = all
// do). Anything else is read in the order openapi.yaml gives: a body that
// is no ErrorResponse is errNoAnswer whatever the status, and so is any
// redirect (it is not followed: the token would go with it) and a success
// that is not the API's (a proxy's page).
func (cl *client) call(ctx context.Context, method, path string, in any, want int, out any, ok func() bool) error {
	return cl.callUpTo(ctx, maxAnswer, method, path, in, want, out, ok)
}

// callUpTo is call with an answer of up to limit bytes.
func (cl *client) callUpTo(ctx context.Context, limit int, method, path string, in any, want int, out any, ok func() bool) error {
	if cl.load != nil {
		c, err := cl.load()
		if err != nil {
			return err
		}
		cl.c, cl.load = c, nil
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, cl.c.Server+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cl.c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cl.c.Token)
	}
	hc := *cl.http
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if op := (*net.OpError)(nil); errors.As(err, &op) && op.Op == "dial" {
			return fmt.Errorf("%w: %s %s: %v", errUnreached, method, path, err)
		}
		return fmt.Errorf("%w: %s %s: %v", errNoAnswer, method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s %s: %v", errNoAnswer, method, path, err)
	}
	if len(raw) > limit {
		return fmt.Errorf("%w: %s %s: an answer over %d bytes", errTooBig, method, path, limit)
	}
	if resp.StatusCode == want {
		if want == http.StatusNoContent || (out != nil && json.Unmarshal(raw, out) == nil && whole(raw, reflect.TypeOf(out)) && (ok == nil || ok())) {
			return nil
		}
		return fmt.Errorf("%w: %s %s: %s with a body that is not the API's answer", errNoAnswer, method, path, resp.Status)
	}
	var er api.ErrorResponse
	if resp.StatusCode < 400 || json.Unmarshal(raw, &er) != nil || er.Error.Code == "" {
		return fmt.Errorf("%w: %s %s: %s from something that is not factoryd", errNoAnswer, method, path, resp.Status)
	}
	return &apiError{Status: resp.StatusCode, Body: er.Error}
}

// errUnreached: the request never got to a server (no connection was made),
// so nothing happened there. It is errNoAnswer too.
var errUnreached = fmt.Errorf("%w (the server was not reached)", errNoAnswer)

// errTooBig: the answer was over the call's limit. It is errNoAnswer too.
var errTooBig = fmt.Errorf("%w (too big)", errNoAnswer)

var unmarshaler = reflect.TypeFor[json.Unmarshaler]()

// whole says whether raw has every field of t, at every depth: a field
// without omitempty is there (its exact key) and not null; one with
// omitempty is whole when it is there and not null; no item of a list is
// null; no object has a key twice or a key that differs from a field's only
// in case. Then the values json.Unmarshal put in out are the ones checked
// here (review #63 r3). The Go decoder leaves a missing or null field at its zero value, so
// "instructions": "" stored and no "instructions" at all would read the
// same (review #61 r2, #63 r2). A type that decodes itself (time.Time,
// json.RawMessage) is whole as decoded.
func whole(raw []byte, t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(unmarshaler) {
		return true
	}
	switch t.Kind() {
	case reflect.Struct:
		m, ok := object(raw)
		if !ok {
			return false
		}
		for k := range m { // the struct decoder would take a key of another case for a field
			for i := range t.NumField() {
				name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
				if k != name && strings.EqualFold(k, name) {
					return false
				}
			}
		}
		for i := range t.NumField() {
			f := t.Field(i)
			name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			v, there := m[name]
			if !there || isNull(v) {
				if strings.Contains(","+opts+",", ",omitempty,") {
					continue
				}
				return false
			}
			if !whole(v, f.Type) {
				return false
			}
		}
	case reflect.Slice:
		var items []json.RawMessage
		if t.Elem().Kind() == reflect.Uint8 || json.Unmarshal(raw, &items) != nil {
			return true // bytes, or decoded already
		}
		for _, it := range items {
			if isNull(it) || !whole(it, t.Elem()) {
				return false
			}
		}
	}
	return true
}

// object is a JSON object's members by their exact keys; not ok if it is
// no object or has a key twice (the struct decoder takes the last, a reader
// of the first would see another answer).
func object(raw []byte) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	m := map[string]json.RawMessage{}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, false
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, false
		}
		if _, twice := m[k.(string)]; twice {
			return nil, false
		}
		m[k.(string)] = v
	}
	return m, true
}

func isNull(v json.RawMessage) bool { return string(bytes.TrimSpace(v)) == "null" }

// Checks of what a command needs from an answer, beyond its decoding.

// bearer is a token as RFC 6750 lets it travel in the Authorization header.
var bearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

func validDevice(d api.Device) bool {
	return d.ID != "" && d.Name != "" && !d.CreatedAt.IsZero() && !d.LastSeen.IsZero() && (d.RevokedAt == nil || !d.RevokedAt.IsZero())
}

// validPaired: a new device is not revoked; a list may show revoked ones.
func validPaired(p api.Paired) bool {
	return bearer.MatchString(p.Token) && validDevice(p.Device) && p.Device.RevokedAt == nil
}

func validPairing(p api.Pairing) bool { return p.Code != "" && !p.ExpiresAt.IsZero() }

func validDeviceList(l api.DeviceList) bool {
	if l.Devices == nil {
		return false
	}
	for _, d := range l.Devices {
		if !validDevice(d) {
			return false
		}
	}
	return true
}
