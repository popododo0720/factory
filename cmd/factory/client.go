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
// *apiError (the server said no), errNoAnswer, or the context's error.
type client struct {
	c    conn
	http *http.Client
}

const (
	callTimeout = 30 * time.Second // one call, the answer read in full
	maxAnswer   = 16 << 20
)

// call sends one request with the token in the Authorization header and
// decodes a 2xx answer into out (nil = no body wanted). in is nil or a
// value of proto/api. A failure is read in the order openapi.yaml gives: a
// body that is no ErrorResponse is errNoAnswer whatever the status, and so
// is a 2xx whose body is not the answer (a proxy's page).
func (cl *client) call(ctx context.Context, method, path string, in, out any) error {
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
	resp, err := cl.http.Do(req)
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
	if resp.StatusCode/100 == 2 {
		if out == nil || json.Unmarshal(raw, out) == nil {
			return nil
		}
		return fmt.Errorf("%w: %s %s: %s with a body that is not the API's answer", errNoAnswer, method, path, resp.Status)
	}
	var er api.ErrorResponse
	if json.Unmarshal(raw, &er) != nil || er.Error.Code == "" {
		return fmt.Errorf("%w: %s %s: %s from something that is not factoryd", errNoAnswer, method, path, resp.Status)
	}
	return &apiError{Status: resp.StatusCode, Body: er.Error}
}
