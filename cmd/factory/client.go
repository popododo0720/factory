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
	"net/http/httptrace"
	"regexp"
	"slices"
	"sync/atomic"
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
// 200, 201, 204) and, for want other than 204, a body that readAnswer reads
// into out; ok then says whether out holds what the command needs (nil =
// all do). An ErrorResponse is read the same way. Anything else is read in the order openapi.yaml gives: a body that
// is no ErrorResponse is errNoAnswer whatever the status, and so is any
// redirect (it is not followed: the token would go with it) and a success
// that is not the API's (a proxy's page).
func (cl *client) call(ctx context.Context, method, path string, in any, want int, out any, ok func() bool) error {
	return cl.callUpTo(ctx, maxAnswer, method, path, in, want, out, ok)
}

// callUpTo is call with an answer of up to limit bytes.
func (cl *client) callUpTo(ctx context.Context, limit int, method, path string, in any, want int, out any, ok func() bool) error {
	return cl.callFor(ctx, limit, method, path, in, []int{want}, out, ok)
}

// callFor is callUpTo that takes any of wants as the success status (POST
// /turns: 201 new, 200 a repeat of the key).
func (cl *client) callFor(ctx context.Context, limit int, method, path string, in any, wants []int, out any, ok func() bool) error {
	if err := cl.loaded(); err != nil {
		return err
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
	var out1 atomic.Bool // a byte of the request may have gone out
	cctx = httptrace.WithClientTrace(cctx, &httptrace.ClientTrace{WroteHeaderField: func(string, []string) { out1.Store(true) }})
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
		if ctx.Err() != nil && !out1.Load() {
			return unsent{ctx.Err()}
		}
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
	if slices.Contains(wants, resp.StatusCode) {
		if resp.StatusCode == http.StatusNoContent || (out != nil && readAnswer(raw, out) && (ok == nil || ok())) {
			return nil
		}
		return fmt.Errorf("%w: %s %s: %s with a body that is not the API's answer", errNoAnswer, method, path, resp.Status)
	}
	return refused(resp, raw, method, path)
}

// loaded loads the saved connection at the first call.
func (cl *client) loaded() error {
	if cl.load != nil {
		c, err := cl.load()
		if err != nil {
			return err
		}
		cl.c, cl.load = c, nil
	}
	return nil
}

// refused reads an answer that is not the success: an ErrorResponse is an
// *apiError, anything else errNoAnswer (openapi.yaml, "Reading failures").
func refused(resp *http.Response, raw []byte, method, path string) error {
	var er api.ErrorResponse
	if resp.StatusCode < 400 || !readAnswer(raw, &er) || !validError(er.Error) {
		return fmt.Errorf("%w: %s %s: %s from something that is not factoryd", errNoAnswer, method, path, resp.Status)
	}
	return &apiError{Status: resp.StatusCode, Body: er.Error}
}

// unsent is the context's error when it ended before the request began to
// go out: nothing happened on the server (review #73 r2).
type unsent struct{ error }

func (u unsent) Unwrap() error { return u.error }

// errUnreached: the request never got to a server (no connection was made),
// so nothing happened there. It is errNoAnswer too.
var errUnreached = fmt.Errorf("%w (the server was not reached)", errNoAnswer)

// errTooBig: the answer was over the call's limit. It is errNoAnswer too.
var errTooBig = fmt.Errorf("%w (too big)", errNoAnswer)

// Checks of what a command needs from an answer, beyond its decoding.

// validError: a code, and the fields openapi.yaml says always come with a
// code this CLI knows: retry_after_s of at least 1 with pairing_locked, a
// reason with refused. Without them the answer is not the server's (4). A
// code it does not know keeps its reading (exitCode).
func validError(e api.Error) bool {
	switch e.Code {
	case "":
		return false
	case api.ErrPairingLocked:
		return e.RetryAfterS >= 1
	case api.ErrRefused:
		return e.Reason != ""
	}
	return true
}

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
