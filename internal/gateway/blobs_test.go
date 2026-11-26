package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	if token != "" {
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
