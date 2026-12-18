package main

import (
	"net/http"
	"strings"
	"sync"
)

// runnerPort routes the runner port: /blobs and everything under it to
// blobs, every other path to gw (the runners' WebSocket). No path is cleaned
// or redirected: each handler gets the request, and net/http's own
// ResponseWriter, as they came, so the read deadlines Blobs sets reach the
// connection and the WebSocket upgrade can hijack it.
func runnerPort(gw, blobs, keeper http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blobs" || strings.HasPrefix(r.URL.Path, "/blobs/") {
			blobs.ServeHTTP(w, r)
			return
		}
		if keeper != nil && r.URL.Path == "/keeper" {
			keeper.ServeHTTP(w, r)
			return
		}
		gw.ServeHTTP(w, r)
	})
}

// gate lets requests through to h until close. http.Server.Close does not
// stop a request it has already read from reaching its handler later, so
// without the gate a handler could start after the store is closed. Being
// let through and closing take the same lock: after close returns, every
// request let through has returned and no other reaches h.
type gate struct {
	h       http.Handler
	mu      sync.Mutex
	closed  bool
	serving sync.WaitGroup
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		w.Header().Set("Connection", "close")
		http.Error(w, "the server is stopping", http.StatusServiceUnavailable)
		return
	}
	g.serving.Add(1)
	g.mu.Unlock()
	defer g.serving.Done()
	g.h.ServeHTTP(w, r)
}

// close stops letting requests through and waits for those it let through.
// End their context first, or close waits for them to end on their own.
func (g *gate) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.serving.Wait()
}
