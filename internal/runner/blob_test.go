//go:build unix

package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/proto/adapter"
)

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// A reference becomes a server reference to a copy the runner keeps, and
// the record goes out only after that blob is up (the fake server refuses a
// record whose blob it lacks). The rest of the line stays as printed; the
// spool's copy is gone once uploaded.
func TestBlobIsUploadedBeforeItsRecord(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "blob"))
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeCompleted {
		t.Fatalf("turn_end %+v", end)
	}
	srv.noRefusals()
	name := sum([]byte("tu_1"))
	ref := `{"blob":"` + name + `","media_type":"text/plain","bytes":4}`
	srv.mu.Lock()
	start, end, got := string(srv.records[0].Event), string(srv.records[1].Event), string(srv.blobs[name])
	srv.mu.Unlock()
	if want := `{"type":"tool_start","turn_id":"tu_1","step":1,"call_id":"c1","name":"shot","args":{"z":1e400,"a":"<\u00e9>","f":` + ref + `}}`; start != want {
		t.Errorf("tool_start\n got %s\nwant %s", start, want)
	}
	if want := `{"type":"tool_end","turn_id":"tu_1","call_id":"c1","result":[{"saved":` + ref + `},{"blob_file":"x","size":3}]}`; end != want {
		t.Errorf("tool_end\n got %s\nwant %s", end, want)
	}
	if got != "tu_1" {
		t.Errorf("uploaded %q", got)
	}
	eventually(t, "the spool's copy gone", func() bool { return len(spoolBlobs(t, p)) == 0 })
	if _, err := os.Stat(filepath.Join(p.blobs, "b-tu_1.txt")); err != nil {
		t.Errorf("the adapter's file: %v (it is the adapter's to keep)", err)
	}
}

// An upload that fails holds the record back and is tried again on the next
// connection; across a runner restart too, from the spool alone.
func TestBlobUploadIsRetried(t *testing.T) {
	srv := newFakeServer(t)
	srv.blobStatus = func() int { return http.StatusServiceUnavailable }
	p := newPod(t, srv.url())
	stop := p.start()
	srv.tell(turn("tu_1", "blob"))
	eventually(t, "the turn spooled, two tries", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.puts >= 2
	})
	if n := len(srv.events()); n != 0 {
		t.Fatalf("%d records sent before their blob", n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if len(spoolBlobs(t, p)) != 1 {
		t.Fatalf("spool blobs %v, want the one not uploaded", spoolBlobs(t, p))
	}
	srv.mu.Lock()
	srv.blobStatus = nil
	srv.mu.Unlock()
	p.start()
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeCompleted {
		t.Fatalf("turn_end %+v", end)
	}
	srv.noRefusals()
	eventually(t, "the spool's copy gone", func() bool { return len(spoolBlobs(t, p)) == 0 })
}

// The same through the real runner port (gateway and gateway.Blobs on one
// mux, as factoryd serves them, on a real store): a spool left with its blob
// not uploaded is put first, then the records, which the store gets with
// the server reference while the blob is already in the server's directory.
func TestBlobThroughTheRealServer(t *testing.T) {
	srv := newFakeServer(t)
	srv.blobStatus = func() int { return http.StatusServiceUnavailable }
	p := newPod(t, srv.url())
	stop := p.start()
	srv.tell(turn("tu_1", "blob"))
	eventually(t, "the turn spooled", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.puts >= 1
	})
	time.Sleep(100 * time.Millisecond) // the rest of the turn
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobDir := filepath.Join(t.TempDir(), "blobs")
	name := sum([]byte("tu_1"))
	auth := func(_ context.Context, bearer string) (gateway.Pod, error) {
		if bearer != "tok" {
			return gateway.Pod{}, errors.New("unknown token")
		}
		return gateway.Pod{Agent: "ag_1", Run: "pr_9"}, nil
	}
	early := make(chan string, 8)
	rec := blobCheck{loop{st}, func(evs []domain.Event) {
		for _, e := range evs {
			if strings.Contains(string(e.Payload), name) {
				if _, err := os.Stat(filepath.Join(blobDir, name[:2], name)); err != nil {
					early <- fmt.Sprintf("record %d stored before its blob: %v", e.Seq, err)
				}
			}
		}
	}}
	mux := http.NewServeMux()
	mux.Handle("/", gateway.New(rec, auth, func() {}))
	mux.Handle("/blobs/", gateway.NewBlobs(st, auth, blobDir))
	seedRun(t, st, "lead", gateway.Pod{Agent: "ag_1", Run: "pr_9"}, "tu_1")
	p.serverURL = newServerFor(t, mux)
	p.start()
	var got []domain.Event
	eventually(t, "the gateway to store the turn", func() bool {
		got = adapterRecords(t, st)
		return len(got) == 3
	})
	select {
	case why := <-early:
		t.Fatal(why)
	default:
	}
	if !strings.Contains(string(got[0].Payload), `"f":{"blob":"`+name+`","media_type":"text/plain","bytes":4}`) {
		t.Errorf("tool_start payload %s", got[0].Payload)
	}
	if b, err := os.ReadFile(filepath.Join(blobDir, name[:2], name)); err != nil || string(b) != "tu_1" {
		t.Errorf("server blob %q %v", b, err)
	}
	if created, err := st.AddBlob(context.Background(), "ag_1", "pr_9", name, 4); err != nil || created {
		t.Errorf("the agent's row: created again %v, %v", created, err)
	}
	eventually(t, "the spool's copy gone", func() bool { return len(spoolBlobs(t, p)) == 0 })
}

// blobCheck looks at each batch before the store takes it.
type blobCheck struct {
	loop
	saw func([]domain.Event)
}

func (b blobCheck) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (int64, error) {
	b.saw(events)
	return b.loop.AppendAdapterEvents(ctx, agent, run, events)
}

// A 401 to an upload is the run's end, as on the WebSocket.
func TestBlobUploadRefusedEndsTheRunner(t *testing.T) {
	srv := newFakeServer(t)
	srv.blobStatus = func() int { return http.StatusUnauthorized }
	p := newPod(t, srv.url())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunAgent(ctx, p.config()) }()
	srv.tell(turn("tu_1", "blob"))
	if err := <-done; !errors.Is(err, ErrRunEnded) {
		t.Fatalf("RunAgent: %v", err)
	}
}

// A reference that breaks blob.file fails the turn (R4): the line is not
// sent and nothing of it is kept.
func TestBadBlobFailsTheTurn(t *testing.T) {
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.start()
	srv.tell(turn("tu_1", "blob-symlink"))
	if end := srv.waitEnd("tu_1"); end.Outcome != adapter.OutcomeFailed || !strings.Contains(end.Error, "adapter broke blob.file") {
		t.Fatalf("turn_end %+v", end)
	}
	if got := types(srv.events()); len(got) != 1 {
		t.Fatalf("records %q: the broken line was sent", got)
	}
	if b := spoolBlobs(t, p); len(b) != 0 {
		t.Fatalf("spool blobs %v", b)
	}
	srv.noRefusals()
}

func spoolBlobs(t *testing.T, p *pod) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(p.spool, "pr_9", "blob"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func TestRewriteBlobs(t *testing.T) {
	keep := func(name, mt string) (domain.BlobRef, error) {
		return domain.BlobRef{Blob: strings.Repeat("ab", 32), MediaType: mt, Bytes: int64(len(name))}, nil
	}
	ref := `{"blob":"` + strings.Repeat("ab", 32) + `","media_type":"image/png","bytes":5}`
	for _, c := range []struct{ typ, in, want string }{
		// not a tool line, or no reference: byte for byte
		{adapter.EvStepEnd, `{"type":"step_end","x":{"blob_file":"a.png","media_type":"image/png"}}`, ""},
		{adapter.EvToolStart, `{"type":"tool_start","args":{"blob_file":"a.png","media_type":"image/png","w":1}, "n" : 1.50}`, ""},
		{adapter.EvToolStart, `{"type":"tool_start","usage":{"blob_file":"a.png","media_type":"image/png"}}`, ""},
		// a reference, either order, at any depth; the rest as written
		{adapter.EvToolStart, `{"type":"tool_start","args":{"blob_file":"a.png","media_type":"image/png"}}`, `{"type":"tool_start","args":` + ref + `}`},
		{adapter.EvToolEnd, `{"z":1e400, "result":[[{"media_type":"image/png","blob_file":"a.png"}], "\ud800"],"a" : "<&>"}`,
			`{"z":1e400,"result":[[` + ref + `],"\ud800"],"a":"<&>"}`},
	} {
		got, err := rewriteBlobs([]byte(c.in), c.typ, keep)
		if c.want == "" {
			c.want = c.in
		}
		if err != nil || string(got) != c.want {
			t.Errorf("%s\n got %s, %v\nwant %s", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{
		`{"args":{"blob_file":1,"media_type":"image/png"}}`,
		`{"args":{"blob_file":"a.png","media_type":""}}`,
		`{"args":{"blob_file":"a.png","media_type":null}}`,
		`{"args":{"blob_file":"../a.png","media_type":"image/png"}}`,
		`{"args":{"blob_file":"d/a.png","media_type":"image/png"}}`,
		`{"args":{"blob_file":"","media_type":"image/png"}}`,
	} {
		if _, err := rewriteBlobs([]byte(in), adapter.EvToolStart, keep); !errors.Is(err, errBlob) {
			t.Errorf("%s: %v", in, err)
		}
	}
}

// keepBlob takes a regular file of at most MaxBlobBytes, and nothing else:
// no symlink, directory or FIFO (without waiting for a writer), nor a file
// that is missing or too big.
func TestKeepBlob(t *testing.T) {
	sp, err := openSpool(filepath.Join(t.TempDir(), "spool"), "pr_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ok"), []byte("bytes"), 0o600)
	os.WriteFile(filepath.Join(dir, "real"), []byte("bytes"), 0o600)
	os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link"))
	os.Mkdir(filepath.Join(dir, "dir"), 0o700)
	syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600)
	os.WriteFile(filepath.Join(dir, "max"), nil, 0o600)
	os.Truncate(filepath.Join(dir, "max"), adapter.MaxBlobBytes)
	os.WriteFile(filepath.Join(dir, "big"), nil, 0o600)
	os.Truncate(filepath.Join(dir, "big"), adapter.MaxBlobBytes+1)

	ref, err := keepBlob(sp, dir, "ok", "text/plain")
	if want := (domain.BlobRef{Blob: sum([]byte("bytes")), MediaType: "text/plain", Bytes: 5}); err != nil || ref != want {
		t.Fatalf("%+v %v", ref, err)
	}
	if b, err := os.ReadFile(filepath.Join(sp.dir, "blob", ref.Blob)); err != nil || string(b) != "bytes" {
		t.Fatalf("the copy: %q %v", b, err)
	}
	if ref, err := keepBlob(sp, dir, "max", "x/y"); err != nil || ref.Bytes != adapter.MaxBlobBytes {
		t.Fatalf("max: %+v %v", ref, err)
	}
	for _, name := range []string{"missing", "link", "dir", "fifo", "big"} {
		done := make(chan error, 1)
		go func() { _, err := keepBlob(sp, dir, name, "text/plain"); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, errBlob) {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: keepBlob hangs", name)
		}
	}
	if _, _, err := sp.KeepBlob(strings.NewReader("abc"), 2); !errors.Is(err, errBlobTooBig) { // grew while read
		t.Errorf("past max: %v", err)
	}
	if b, _ := sp.Blobs(); len(b) != 2 {
		t.Errorf("spool blobs %v, want the two kept", b)
	}
	if ents, _ := os.ReadDir(filepath.Join(sp.dir, "tmp")); len(ents) != 0 {
		t.Errorf("tmp/ holds %d files", len(ents))
	}
}

// A line that grows past MaxLineBytes when its references are rewritten
// would be refused by the gateway, which ends the run: it fails the turn.
func TestRewrittenLineTooLong(t *testing.T) {
	sp, err := openSpool(filepath.Join(t.TempDir(), "spool"), "pr_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o600)
	a := &agent{cfg: Config{BlobDir: dir}, sp: sp, run: &running{id: "tu_1"}}
	head := `{"type":"tool_start","turn_id":"tu_1","step":1,"call_id":"c","name":"n","args":{"f":{"blob_file":"a","media_type":"m"},"p":"`
	tail := `"}}`
	for _, c := range []struct {
		pad  int
		fail bool
	}{
		{adapter.MaxLineBytes - len(head) - len(tail) - 200, false}, // room for the longer reference
		{adapter.MaxLineBytes - len(head) - len(tail) - 10, true},
	} {
		a.run = &running{id: "tu_1"}
		if err := a.fromAdapter(line{raw: []byte(head + strings.Repeat("p", c.pad) + tail), at: time.Now()}); err != nil {
			t.Fatal(err)
		}
		m, _ := sp.Turn("tu_1")
		_, last := sp.Bounds()
		msg, _, _ := sp.Message(last)
		if failed := m.End == last && strings.Contains(string(msg), "more than"); failed != c.fail {
			t.Errorf("pad %d: failed %v, want %v", c.pad, failed, c.fail)
		}
	}
}

func TestBlobURL(t *testing.T) {
	name := strings.Repeat("ab", 32)
	for in, want := range map[string]string{
		"ws://factoryd:8081":           "http://factoryd:8081/blobs/" + name,
		"wss://f.example/runner?x=1#y": "https://f.example/blobs/" + name,
		"ws://[::1]:9/some/where/":     "http://[::1]:9/blobs/" + name,
		"http://factoryd:8081":         "",
		"factoryd:8081":                "",
	} {
		got, err := blobURL(in, name)
		if got != want || (want == "") != (err != nil) {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
}

// A spool made before blobs gets blob/; one whose blob is not a directory is
// refused.
func TestSpoolBlobDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "spool")
	sp, err := openSpool(root, "pr_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	sp.close()
	d := filepath.Join(root, "pr_1", "blob")
	os.Remove(d)
	if sp, err = openSpool(root, "pr_1", nil); err != nil {
		t.Fatalf("an old spool: %v", err)
	}
	sp.close()
	if fi, err := os.Lstat(d); err != nil || !fi.IsDir() {
		t.Fatalf("blob/: %v", err)
	}
	os.Remove(d)
	os.Symlink(t.TempDir(), d)
	if sp, err := openSpool(root, "pr_1", nil); err == nil {
		sp.close()
		t.Fatal("a blob/ symlink was taken")
	}
}

// Without an absolute blob directory there is nothing to find references
// in: the runner does not start.
func TestBlobDirIsRequired(t *testing.T) {
	p := newPod(t, "ws://127.0.0.1:1")
	for _, dir := range []string{"", "blobs"} {
		cfg := p.config()
		cfg.BlobDir = dir
		if err := RunAgent(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "blob directory") {
			t.Errorf("%q: %v", dir, err)
		}
	}
}
