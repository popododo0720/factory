package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/proto/adapter"
)

type blobFixture struct {
	st  *store.Store
	cs  *countingStore
	b   *Blobs
	dir string
	url string
}

// newBlobFixture serves uploads on a real store, seeded with pod's agent and
// live run. The one valid token is "tok".
func newBlobFixture(t *testing.T) *blobFixture {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	seed(t, st)
	auth := func(_ context.Context, bearer string) (Pod, error) {
		if bearer != "tok" {
			return Pod{}, errors.New("unknown token")
		}
		return pod, nil
	}
	f := &blobFixture{st: st, cs: &countingStore{Store: st}, dir: filepath.Join(t.TempDir(), "blobs")}
	f.b = NewBlobs(f.cs, auth, f.dir)
	srv := httptest.NewServer(f.b)
	t.Cleanup(func() { srv.Close(); st.Close() })
	f.url = srv.URL
	return f
}

func (f *blobFixture) put(t *testing.T, path, token string, body io.Reader) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, f.url+path, body)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case strings.HasSuffix(t.Name(), "no_Bearer"):
		req.Header.Set("Authorization", "tok") // the valid token, without the scheme
	case token != "":
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// kept says whether the blob's file is in place with these bytes.
func (f *blobFixture) kept(name string, b []byte) bool {
	got, err := os.ReadFile(filepath.Join(f.dir, name[:2], name))
	return err == nil && bytes.Equal(got, b)
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestBlobUpload(t *testing.T) {
	f := newBlobFixture(t)
	b := []byte("a screenshot")
	name := sum(b)
	if code := f.put(t, "/blobs/"+name, "tok", bytes.NewReader(b)); code != http.StatusCreated {
		t.Fatalf("first: %d", code)
	}
	if !f.kept(name, b) {
		t.Fatal("no file")
	}
	if code := f.put(t, "/blobs/"+name, "tok", bytes.NewReader(b)); code != http.StatusOK {
		t.Fatalf("again: %d", code)
	}
	// Chunked, no Content-Length.
	c := []byte("a file")
	if code := f.put(t, "/blobs/"+sum(c), "tok", io.MultiReader(bytes.NewReader(c))); code != http.StatusCreated || !f.kept(sum(c), c) {
		t.Fatalf("chunked: %d", code)
	}
	if n := f.rows(t); n != 3 {
		t.Errorf("%d uploads taken, want 3", n)
	}
}

func TestBlobUploadRefuses(t *testing.T) {
	f := newBlobFixture(t)
	b := []byte("a screenshot")
	name := sum(b)
	big := io.LimitReader(zeros{}, adapter.MaxBlobBytes+1)
	for what, c := range map[string]struct {
		path, token string
		body        io.Reader
		want        int
	}{
		"no token":        {"/blobs/" + name, "", bytes.NewReader(b), http.StatusUnauthorized},
		"unknown token":   {"/blobs/" + name, "tik", bytes.NewReader(b), http.StatusUnauthorized},
		"no Bearer":       {"/blobs/" + name, "", bytes.NewReader(b), http.StatusUnauthorized}, // with header "tok" below
		"not a sha256":    {"/blobs/" + strings.ToUpper(name), "tok", bytes.NewReader(b), http.StatusBadRequest},
		"a path":          {"/blobs/../" + name, "tok", bytes.NewReader(b), http.StatusBadRequest},
		"other bytes":     {"/blobs/" + name, "tok", strings.NewReader("another screenshot"), http.StatusBadRequest},
		"too big, said":   {"/blobs/" + name, "tok", bytes.NewReader(make([]byte, adapter.MaxBlobBytes+1)), http.StatusBadRequest},
		"too big, unsaid": {"/blobs/" + name, "tok", big, http.StatusBadRequest},
		"not the port's":  {"/runner/" + name, "tok", bytes.NewReader(b), http.StatusNotFound},
	} {
		t.Run(what, func(t *testing.T) {
			if code := f.put(t, c.path, c.token, c.body); code != c.want {
				t.Fatalf("%d, want %d", code, c.want)
			}
		})
	}
	req, _ := http.NewRequest(http.MethodGet, f.url+"/blobs/"+name, nil)
	req.Header.Set("Authorization", "Bearer tok")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %v %v", res, err)
	}
	if f.kept(name, b) {
		t.Error("a refused upload kept the blob")
	}
	if n := f.rows(t); n != 0 {
		t.Errorf("%d rows", n)
	}
}

// A run that ended: the file may stay (rubbish), the agent gets no row, and
// the runner is told to send again; its next try meets auth's 401.
func TestBlobUploadOfAnEndedRun(t *testing.T) {
	f := newBlobFixture(t)
	if err := f.st.EndPodRun(context.Background(), pod.Run, t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	b := []byte("a screenshot")
	if code := f.put(t, "/blobs/"+sum(b), "tok", bytes.NewReader(b)); code != http.StatusInternalServerError {
		t.Fatalf("%d", code)
	}
	if n := f.rows(t); n != 0 {
		t.Errorf("%d rows", n)
	}
}

// A pod that stops sending in the middle is cut off after readTimeout.
func TestBlobUploadIsBounded(t *testing.T) {
	f := newBlobFixture(t)
	f.b.readTimeout = 200 * time.Millisecond
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write([]byte("the first bytes"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequest(http.MethodPut, f.url+"/blobs/"+sum([]byte("x")), pr)
		req.Header.Set("Authorization", "Bearer tok")
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload is still open")
	}
	if n := f.rows(t); n != 0 {
		t.Errorf("%d rows", n)
	}
}

// A refusal does not wait for the rest of a body that is not coming: the
// answer goes out at once and the connection closes, also on a server with
// no read deadline (httptest's).
func TestBlobRefusalsDoNotWaitForTheBody(t *testing.T) {
	f := newBlobFixture(t)
	name := sum([]byte("x"))
	for what, c := range map[string]struct {
		req  string
		want int
	}{
		"no token":              {"PUT /blobs/" + name + " HTTP/1.1\r\n", http.StatusUnauthorized},
		"bad name":              {"PUT /blobs/x HTTP/1.1\r\nAuthorization: Bearer tok\r\n", http.StatusBadRequest},
		"not PUT":               {"POST /blobs/" + name + " HTTP/1.1\r\nAuthorization: Bearer tok\r\n", http.StatusMethodNotAllowed},
		"other path":            {"PUT /x HTTP/1.1\r\nAuthorization: Bearer tok\r\n", http.StatusNotFound},
		"wrong bytes":           {"PUT /blobs/" + name + " HTTP/1.1\r\nAuthorization: Bearer tok\r\n", http.StatusBadRequest},
		"wrong bytes, all sent": {"PUT /blobs/" + name + " HTTP/1.1\r\nAuthorization: Bearer tok\r\n", http.StatusBadRequest},
	} {
		t.Run(what, func(t *testing.T) {
			c2, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer c2.Close()
			c2.SetDeadline(time.Now().Add(5 * time.Second))
			// 1000 bytes said, 16 sent: the rest never comes. (net/http reads
			// a rest of up to 256 KiB before it answers; a larger rest it
			// does not wait for.) "wrong bytes"
			// passes every check before the body, so Put reads it and
			// readTimeout cuts it: a 500, and the connection closes too.
			body := "the first bytes."
			if what == "wrong bytes" {
				f.b.readTimeout = 100 * time.Millisecond
				defer func() { f.b.readTimeout = blobReadTimeout }()
			}
			said := 1000
			if what == "wrong bytes, all sent" {
				said = len(body)
			}
			fmt.Fprintf(c2, "%sHost: x\r\nContent-Length: %d\r\n\r\n%s", c.req, said, body)
			br := bufio.NewReader(c2)
			res, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("no answer: %v", err)
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
			want := c.want
			if what == "wrong bytes" {
				want = http.StatusInternalServerError // the deadline, not the hash
			}
			if res.StatusCode != want || !res.Close {
				t.Fatalf("%d (Connection: close %v), want %d and close: a client must not reuse it", res.StatusCode, res.Close, want)
			}
			if _, err := br.ReadByte(); err != io.EOF {
				t.Fatalf("connection still open: %v", err)
			}
		})
	}
}

// rows is how many uploads the store took.
func (f *blobFixture) rows(t *testing.T) int { t.Helper(); return int(f.cs.took.Load()) }

// countingStore counts the AddBlob calls that succeeded.
type countingStore struct {
	*store.Store
	took atomic.Int64
}

func (c *countingStore) AddBlob(ctx context.Context, agent domain.AgentID, run domain.PodRunID, sha256 string, n int64) (bool, error) {
	created, err := c.Store.AddBlob(ctx, agent, run, sha256, n)
	if err == nil {
		c.took.Add(1)
	}
	return created, err
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Wait returns only after every upload's handler has, also one that is still
// in the store when the server stops: the caller closes the store after Wait.
func TestBlobsWait(t *testing.T) {
	f := newBlobFixture(t)
	in, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free) // before the server's Close, which waits for the handler
	f.b.st = blockingStore{f.cs, in, release}
	b := []byte("a screenshot")
	go func() {
		req, _ := http.NewRequest(http.MethodPut, f.url+"/blobs/"+sum(b), bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer tok")
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	<-in
	waited := make(chan struct{})
	go func() { f.b.Wait(); close(waited) }()
	select {
	case <-waited:
		t.Fatal("Wait returned while a handler was in the store")
	case <-time.After(100 * time.Millisecond):
	}
	free()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return")
	}
}

// blockingStore holds AddBlob until release is closed.
type blockingStore struct {
	BlobStore
	in, release chan struct{}
}

func (s blockingStore) AddBlob(ctx context.Context, agent domain.AgentID, run domain.PodRunID, sha256 string, n int64) (bool, error) {
	close(s.in)
	<-s.release
	return s.BlobStore.AddBlob(ctx, agent, run, sha256, n)
}
