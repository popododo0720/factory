package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/popododo0720/factory/internal/blobfile"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/proto/adapter"
)

// BlobStore is the part of the store the blob upload writes: which agent
// has which blob (store.AddBlob). It refuses a run that has ended.
type BlobStore interface {
	AddBlob(ctx context.Context, agent domain.AgentID, run domain.PodRunID, sha256 string, bytes int64) (created bool, err error)
}

// blobReadTimeout bounds one upload, so a pod that stops sending in the
// middle does not hold the request for ever. Provisional: 64 MiB in five
// minutes is about 220 KiB/s, which a pod in the cluster always beats.
const blobReadTimeout = 5 * time.Minute

// Blobs serves the runner port's uploads:
//
//	PUT /blobs/{sha256}    Authorization: Bearer <pod token>
//	body: the bytes, at most adapter.MaxBlobBytes
//
// 201: stored, and the agent has it now. 200: the agent had it already.
// 400: the name is not a sha256, the bytes do not hash to it, or there are
// too many. 401: no token, an unknown one, or one of a run that has ended
// (as on the WebSocket). The bytes are always read and checked, also when
// the file is there: the row is what lets the agent's devices read a blob
// later, so an agent gets it only by sending the bytes.
//
// The file is kept before the row (blobfile.Put syncs it), so a row always
// has its file; a file without a row is rubbish.
type Blobs struct {
	st   BlobStore
	auth PodAuth
	dir  string

	readTimeout time.Duration // tests shorten it

	serving sync.WaitGroup // ServeHTTP calls
}

func NewBlobs(st BlobStore, auth PodAuth, dir string) *Blobs {
	return &Blobs{st: st, auth: auth, dir: dir, readTimeout: blobReadTimeout}
}

// Wait returns when every ServeHTTP call has returned, so the store can be
// closed after it. As with Gateway.Wait: stop the server first, so that no
// call starts, and end their context (http.Server.BaseContext).
func (b *Blobs) Wait() { b.serving.Wait() }

func (b *Blobs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.serving.Add(1)
	defer b.serving.Done()
	name, ok := strings.CutPrefix(r.URL.Path, "/blobs/")
	if !ok {
		refuse(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		refuse(w, "PUT only", http.StatusMethodNotAllowed)
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		refuse(w, "no pod token", http.StatusUnauthorized)
		return
	}
	pod, err := b.auth(r.Context(), bearer)
	if err != nil {
		refuse(w, "unknown pod token", http.StatusUnauthorized)
		return
	}
	if !blobfile.ValidName(name) {
		refuse(w, "a blob is named by its sha256, 64 lowercase hex digits", http.StatusBadRequest)
		return
	}
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(b.readTimeout)); err != nil {
		refuse(w, "cannot bound the upload", http.StatusInternalServerError)
		return
	}
	n, err := blobfile.Put(b.dir, name, r.Body, adapter.MaxBlobBytes)
	switch {
	case errors.Is(err, blobfile.ErrTooBig), errors.Is(err, blobfile.ErrMismatch):
		refuse(w, err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		refuse(w, "not stored; send it again", http.StatusInternalServerError)
		return
	}
	// Any store error is "send it again", the run having ended included: the
	// next try gets 401 from auth.
	created, err := b.st.AddBlob(r.Context(), pod.Agent, pod.Run, name, n)
	switch {
	case err != nil:
		refuse(w, "not stored; send it again", http.StatusInternalServerError)
	case created:
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

// refuse answers without reading what is left of the body. net/http would
// otherwise read it before the answer goes out (to reuse the connection),
// so a pod that sent half a body would hold the request, and a server's
// Shutdown, until the pod gave up. The read deadline is moved to now and the
// connection closes after the answer.
func refuse(w http.ResponseWriter, msg string, code int) {
	http.NewResponseController(w).SetReadDeadline(time.Now())
	w.Header().Set("Connection", "close")
	http.Error(w, msg, code)
}
