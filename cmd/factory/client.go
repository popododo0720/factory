package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
		return fmt.Errorf("%w: %s %s: %v", errNoAnswer, method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s %s: %v", errNoAnswer, method, path, err)
	}
	if resp.StatusCode == want {
		if want == http.StatusNoContent || (out != nil && json.Unmarshal(raw, out) == nil && (ok == nil || ok())) {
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
