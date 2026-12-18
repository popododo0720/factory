package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every /blobs path goes to blobs and every other one to gw, as it came:
// nothing is redirected or cleaned (a redirect would skip Blobs' refusal
// rules, and the WebSocket must get the path the runner dialled).
func TestRunnerPortRoutes(t *testing.T) {
	var got string
	h := func(who string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = who + " " + r.URL.Path })
	}
	srv := httptest.NewServer(runnerPort(h("gw"), h("blobs"), h("keeper")))
	defer srv.Close()
	for path, want := range map[string]string{
		"/":                "gw /",
		"/keeper":          "keeper /keeper",
		"/keeper/":         "gw /keeper/",
		"/blobs":           "blobs /blobs",
		"/blobs/":          "blobs /blobs/",
		"/blobs/ab":        "blobs /blobs/ab",
		"/blobs/../x":      "blobs /blobs/../x",
		"/blobs//ab":       "blobs /blobs//ab",
		"/blobsx":          "gw /blobsx",
		"//blobs/ab":       "gw //blobs/ab",
		"/x/../":           "gw /x/../",
		"/x/./blobs/ab":    "gw /x/./blobs/ab",
		"/?a=/blobs/ab":    "gw /",
		"/runner/connect/": "gw /runner/connect/",
	} {
		got = ""
		c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "PUT %s HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", path)
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		c.Close()
		if err != nil || res.StatusCode != http.StatusOK || got != want {
			t.Errorf("%s: %v %v, went to %q, want %q", path, res.Status, err, got, want)
		}
	}
}

// close waits for the requests let through, and a request that reaches the
// gate after close never reaches the handler (it would use a closed store).
func TestGate(t *testing.T) {
	in, release := make(chan struct{}, 1), make(chan struct{})
	var reached int
	g := &gate{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		in <- struct{}{}
		<-release
	})}
	served := make(chan struct{})
	go func() {
		g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
		close(served)
	}()
	<-in
	closed := make(chan struct{})
	go func() { g.close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("close returned while a request was in the handler")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-served
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not return")
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Connection") != "close" || reached != 1 {
		t.Errorf("after close: %d %q, the handler reached %d times", w.Code, w.Header().Get("Connection"), reached)
	}
}

// A --blob-dir that cannot be used stops serve before it listens.
func TestServeChecksTheBlobDir(t *testing.T) {
	db := filepath.Join(t.TempDir(), "factory.db")
	for what, dir := range map[string]string{
		"missing parent": filepath.Join(t.TempDir(), "var", "blobs"),
	} {
		var errb strings.Builder
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		code := run(ctx, []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", dir, "--config", config(t, goodConfig)}, io.Discard, &errb)
		cancel()
		if code != 1 || !strings.Contains(errb.String(), "--blob-dir: ") || strings.Contains(errb.String(), "api on") {
			t.Errorf("%s: exit %d, %q", what, code, errb.String())
		}
	}
}
