//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/proto/adapter"
)

const stepLine = `{"type":"step_start","turn_id":"tu_1","step":1}`

func mustOpen(t *testing.T, dir string) *spool {
	t.Helper()
	s, err := openSpool(dir, "pr_9", nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// What a process that died leaves is read back as it was: a torn turns.log
// line is cut, tmp/ is emptied, seqs go on after the last record file.
func TestSpoolReopensAfterACrash(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	s.Received("tu_1")
	s.Append(time.Now(), []byte(stepLine))
	s.Append(time.Now(), []byte(stepLine))
	s.close()
	d := filepath.Join(dir, "pr_9")
	f, _ := os.OpenFile(filepath.Join(d, "turns.log"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"turn":"tu_2","st`)
	f.Close()
	os.WriteFile(filepath.Join(d, "tmp", recName(3)), []byte("half"), 0o600)

	s = mustOpen(t, dir)
	defer s.close()
	if first, last := s.Bounds(); first != 1 || last != 2 {
		t.Fatalf("bounds %d..%d, want 1..2", first, last)
	}
	if _, ok := s.Turn("tu_2"); ok {
		t.Fatal("the torn mark was read")
	}
	if ents, _ := os.ReadDir(filepath.Join(d, "tmp")); len(ents) != 0 {
		t.Fatalf("tmp/ not emptied: %v", ents)
	}
	if seq, err := s.Append(time.Now(), []byte(stepLine)); err != nil || seq != 3 {
		t.Fatalf("append: %d %v", seq, err)
	}
	if err := s.Received("tu_2"); err != nil {
		t.Fatal(err)
	}
	s.close()
	b, _ := os.ReadFile(filepath.Join(d, "turns.log"))
	if want := "{\"turn\":\"tu_1\"}\n{\"turn\":\"tu_2\"}\n"; string(b) != want {
		t.Fatalf("turns.log %q, want %q", b, want)
	}
}

// End notes the seq first; a restart that finds the note without the record
// writes the record with that seq, once.
func TestSpoolEndUsesTheNotedSeq(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	s.Received("tu_1")
	s.Append(time.Now(), []byte(stepLine))
	s.note(turnMark{Turn: "tu_1", End: 2}) // the process died here
	s.close()

	s = mustOpen(t, dir)
	defer s.close()
	if u := s.Unended(); len(u) != 1 || u[0].Turn != "tu_1" || u[0].End != 2 {
		t.Fatalf("unended %+v", u)
	}
	end := []byte(`{"type":"turn_end","turn_id":"tu_1","outcome":"aborted"}`)
	if err := s.End("tu_1", time.Now(), end); err != nil {
		t.Fatal(err)
	}
	if err := s.End("tu_1", time.Now(), end); err != nil {
		t.Fatal(err)
	}
	if _, last := s.Bounds(); last != 2 {
		t.Fatalf("last %d, want 2: one turn_end", last)
	}
	if len(s.Unended()) != 0 {
		t.Fatal("tu_1 still unended")
	}
}

// Acked keeps the newest record file, so the seq count survives without a
// counter; marks are never dropped.
func TestSpoolAckedKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	s.Received("tu_1")
	for range 3 {
		s.Append(time.Now(), []byte(stepLine))
	}
	if err := s.Acked(3); err != nil {
		t.Fatal(err)
	}
	if first, last := s.Bounds(); first != 3 || last != 3 {
		t.Fatalf("bounds %d..%d, want 3..3", first, last)
	}
	if _, ok, _ := s.Message(2); ok {
		t.Fatal("record 2 still there")
	}
	s.close()
	s = mustOpen(t, dir)
	defer s.close()
	if seq, _ := s.Append(time.Now(), []byte(stepLine)); seq != 4 {
		t.Fatalf("seq %d after reopen, want 4", seq)
	}
	if _, ok := s.Turn("tu_1"); !ok {
		t.Fatal("mark dropped")
	}
	msg, ok, err := s.Message(4)
	var m struct {
		PodRun string `json:"pod_run"`
		Seq    int64  `json:"seq"`
	}
	if err != nil || !ok || json.Unmarshal(msg, &m) != nil || m.Seq != 4 || m.PodRun != "pr_9" {
		t.Fatalf("message 4: %s %v %v", msg, ok, err)
	}
}

// One runner per spool. Opening deletes nothing; DropOthers deletes the
// spools of other pod runs, unless a live runner holds one, and nothing that
// is not a spool.
func TestSpoolLockAndOtherRuns(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if _, err := openSpool(dir, "pr_9", nil); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second open: %v", err)
	}
	old, err := openSpool(dir, "pr_8", nil) // a live runner of another run
	if err != nil {
		t.Fatal(err)
	}
	dead, err := openSpool(dir, "pr_7", nil)
	if err != nil {
		t.Fatal(err)
	}
	dead.Append(time.Now(), []byte(stepLine))
	dead.close()
	// Not spools: no mark, a mark naming another run, the shape of a spool
	// with project files and no mark, a symlink to a spool.
	notSpools := []string{"notes.txt", "work/src/main.go", "pr_6/rec/" + recName(1), "pr_5/lock", "pr_5/turns.log",
		"pr_3/lock", "pr_3/turns.log", "pr_3/rec/main.go", "pr_3/tmp/x", "pr_3/README"}
	for _, f := range notSpools {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o700)
		os.WriteFile(filepath.Join(dir, f), []byte("keep"), 0o600)
	}
	os.Symlink(filepath.Join(dir, "work"), filepath.Join(dir, "pr_4"))
	other := t.TempDir()
	o, _ := openSpool(other, "pr_2", nil)
	o.close()
	os.Rename(filepath.Join(other, "pr_2"), filepath.Join(dir, "pr_1")) // its mark names pr_2
	o, _ = openSpool(other, "pr_0", nil)
	o.close()
	os.Symlink(filepath.Join(other, "pr_0"), filepath.Join(dir, "pr_0")) // a symlink to a spool of pr_0
	o, _ = openSpool(other, "pr_z", nil)
	o.close()
	os.Rename(filepath.Join(other, "pr_z"), filepath.Join(dir, "pr_z"))
	os.Rename(filepath.Join(dir, "pr_z", runMark), filepath.Join(other, "mark-z"))
	os.Symlink(filepath.Join(other, "mark-z"), filepath.Join(dir, "pr_z", runMark)) // its mark a symlink
	s.close()

	s = mustOpen(t, dir)
	defer s.close()
	if _, err := os.Stat(filepath.Join(dir, "pr_7")); err != nil {
		t.Fatalf("opening deleted pr_7: %v", err)
	}
	s.DropOthers(log.New(io.Discard, "", 0))
	if _, err := os.Stat(filepath.Join(dir, "pr_7")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pr_7 left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pr_8")); err != nil {
		t.Fatalf("pr_8, held by a runner, deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pr_1", runMark)); err != nil {
		t.Errorf("pr_1, marked for pr_2, deleted: %v", err)
	}
	for _, f := range append(notSpools, "pr_4/src/main.go") {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(b) != "keep" {
			t.Errorf("%s, not a spool, touched: %q %v", f, b, err)
		}
	}
	if fi, err := os.Lstat(filepath.Join(dir, "pr_0")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("pr_0, a symlink, touched: %v", err)
	}
	for _, f := range []string{"pr_0/turns.log", "pr_z/turns.log"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s deleted: %v", f, err)
		}
	}
	for _, f := range []string{"work/lock", "pr_6/lock"} {
		if _, err := os.Stat(filepath.Join(dir, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s made: %v", f, err)
		}
	}
	old.close()
}

// SpoolDir must be the runner's, and the spool of this run a spool: a
// directory that holds other files, a symlink, or a directory of this run's
// name without the mark is refused, and nothing in it changes.
func TestSpoolDirMustBeTheRunners(t *testing.T) {
	keep := func(t *testing.T, path string) {
		t.Helper()
		if b, err := os.ReadFile(path); err != nil || string(b) != "keep" {
			t.Errorf("%s touched: %q %v", path, b, err)
		}
	}
	t.Run("a work directory", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "main.go"), []byte("keep"), 0o600)
		if _, err := openSpool(dir, "pr_9", nil); err == nil {
			t.Fatal("opened")
		}
		keep(t, filepath.Join(dir, "main.go"))
		if _, err := os.Stat(filepath.Join(dir, "pr_9")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pr_9 made: %v", err)
		}
	})
	t.Run("SpoolDir a symlink", func(t *testing.T) {
		dir := t.TempDir()
		mustOpen(t, filepath.Join(dir, "real")).close()
		os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link"))
		if _, err := openSpool(filepath.Join(dir, "link"), "pr_9", nil); err == nil {
			t.Fatal("opened")
		}
	})
	t.Run("this run a symlink", func(t *testing.T) {
		dir := t.TempDir()
		mustOpen(t, dir).close()
		elsewhere := t.TempDir() // a spool of pr_9 too, marks and all
		mustOpen(t, elsewhere).close()
		work := filepath.Join(elsewhere, "pr_9")
		os.WriteFile(filepath.Join(work, "tmp", "x"), []byte("keep"), 0o600)
		os.RemoveAll(filepath.Join(dir, "pr_9"))
		os.Symlink(work, filepath.Join(dir, "pr_9"))
		if _, err := openSpool(dir, "pr_9", nil); err == nil {
			t.Fatal("opened")
		}
		keep(t, filepath.Join(work, "tmp", "x"))
	})
	t.Run("this run without the mark", func(t *testing.T) {
		dir := t.TempDir()
		mustOpen(t, dir).close()
		os.Remove(filepath.Join(dir, "pr_9", runMark))
		os.WriteFile(filepath.Join(dir, "pr_9", "tmp", "x"), []byte("keep"), 0o600)
		if _, err := openSpool(dir, "pr_9", nil); err == nil {
			t.Fatal("opened")
		}
		keep(t, filepath.Join(dir, "pr_9", "tmp", "x"))
	})
	t.Run("missing, deep", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "a", "b", "spool")
		s := mustOpen(t, dir)
		s.close()
		if _, err := os.Stat(filepath.Join(dir, rootMark)); err != nil {
			t.Fatal(err)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 2 {
			t.Fatalf("SpoolDir holds %v, want the mark and pr_9", ents)
		}
		mustOpen(t, dir).close() // and opens again
	})
}

// Stop of a turn not received is one mark: a crash right after it leaves
// the turn received and told to stop, never only received.
func TestSpoolStopIsAlsoReceived(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	s.Stop("tu_1")
	s.close()
	b, _ := os.ReadFile(filepath.Join(dir, "pr_9", "turns.log"))
	if want := "{\"turn\":\"tu_1\",\"stop\":true}\n"; string(b) != want {
		t.Fatalf("turns.log %q, want %q", b, want)
	}
	s = mustOpen(t, dir)
	defer s.close()
	if u := s.Unended(); len(u) != 1 || u[0].Turn != "tu_1" || !u[0].Stop {
		t.Fatalf("unended %+v", u)
	}
}

// With the real gateway: a token of pr_9 and a runner set up for pr_typo.
// The hello names pr_9; the runner stops with both spools as they were.
func TestGatewayWrongPodRun(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gw := gateway.New(st, func(_ context.Context, bearer string) (gateway.Pod, error) {
		if bearer != "tok" {
			return gateway.Pod{}, errors.New("unknown token")
		}
		return gateway.Pod{Agent: "ag_1", Run: "pr_9"}, nil
	})
	p := newPod(t, newServerFor(t, gw))
	sp := mustOpen(t, p.spool)
	sp.Append(time.Now(), []byte(stepLine))
	sp.close()
	cfg := p.config()
	cfg.PodRun = "pr_typo"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := RunAgent(ctx, cfg); !errors.Is(err, ErrWrongPodRun) {
		t.Fatalf("RunAgent: %v", err)
	}
	for _, f := range []string{"pr_9/rec/" + recName(1), "pr_typo/turns.log"} {
		if _, err := os.Stat(filepath.Join(p.spool, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if got, _ := st.EventsAfter(context.Background(), 0, 10); len(got) != 0 {
		t.Errorf("stored %d records", len(got))
	}
}

// What the runner spools is what the real gateway stores: a runner whose
// first server lost every record sends its spool to the gateway on a real
// store after a restart, from the gateway's hello.
func TestGatewayStoresTheSpool(t *testing.T) {
	srv := newFakeServer(t)
	srv.noAck = true
	p := newPod(t, srv.url())
	stop := p.start()
	srv.tell(turn("tu_1", "hello <b>"))
	srv.waitEnd("tu_1")
	srv.tell(turn("tu_2", "wrong-id"))
	srv.waitEnd("tu_2")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	want := srv.events()

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gw := gateway.New(st, func(_ context.Context, bearer string) (gateway.Pod, error) {
		if bearer != "tok" {
			return gateway.Pod{}, errors.New("unknown token")
		}
		return gateway.Pod{Agent: "ag_1", Run: "pr_9"}, nil
	})
	p.serverURL = newServerFor(t, gw)
	p.start()
	var got []domain.Event
	eventually(t, "the gateway to store the spool", func() bool {
		got, _ = st.EventsAfter(context.Background(), 0, 100)
		return len(got) == len(want)
	})
	for i, e := range got {
		if e.Seq != int64(i+1) || e.Type != want[i].Type || string(e.Turn) != want[i].TurnID || e.PodRun != "pr_9" {
			t.Errorf("record %d: %+v, want %+v", i, e, want[i])
		}
	}
	if !strings.Contains(string(got[0].Payload), `"<sys>"`) {
		t.Errorf("payload %s", got[0].Payload)
	}
	var end struct{ Outcome string }
	json.Unmarshal(got[len(got)-1].Payload, &end)
	if end.Outcome != adapter.OutcomeFailed {
		t.Errorf("last record %s, want the runner's failed turn_end", got[len(got)-1].Payload)
	}
}

// While a noted end has no record, nothing else may take its seq.
func TestSpoolNotedEndComesFirst(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	defer s.close()
	s.Received("tu_1")
	s.note(turnMark{Turn: "tu_1", End: 1})
	if _, err := s.Append(time.Now(), []byte(stepLine)); err == nil {
		t.Fatal("Append took the noted seq")
	}
	if err := s.End("tu_2", time.Now(), []byte(`{"type":"turn_end","turn_id":"tu_2","outcome":"aborted"}`)); err == nil {
		t.Fatal("End of another turn took the noted seq")
	}
	if err := s.End("tu_1", time.Now(), []byte(`{"type":"turn_end","turn_id":"tu_1","outcome":"aborted"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(time.Now(), []byte(stepLine)); err != nil {
		t.Fatal(err)
	}
}
