//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"errors"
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
	if _, _, ok, _ := s.Message(2); ok {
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
	msg, _, ok, err := s.Message(4)
	var m struct {
		PodRun string `json:"pod_run"`
		Seq    int64  `json:"seq"`
	}
	if err != nil || !ok || json.Unmarshal(msg, &m) != nil || m.Seq != 4 || m.PodRun != "pr_9" {
		t.Fatalf("message 4: %s %v %v", msg, ok, err)
	}
}

// One runner per spool; a spool another runner holds opens for it alone.
func TestSpoolLock(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	defer s.close()
	if _, err := openSpool(dir, "pr_9", nil); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second open: %v", err)
	}
	other, err := openSpool(dir, "pr_8", nil)
	if err != nil {
		t.Fatal(err)
	}
	other.close()
}

// A record file is a regular file: a symlink in rec/ is refused at open and
// never read through.
func TestSpoolRecordsAreFiles(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	s.Append(time.Now(), []byte(stepLine))
	s.close()
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("keep"), 0o600)
	rec := filepath.Join(dir, "pr_9", "rec")
	os.Symlink(outside, filepath.Join(rec, recName(2)))
	if _, err := openSpool(dir, "pr_9", nil); err == nil {
		t.Fatal("opened with a symlink in rec/")
	}
	os.Remove(filepath.Join(rec, recName(2)))
	s = mustOpen(t, dir)
	defer s.close()
	os.Remove(filepath.Join(rec, recName(1))) // swapped after the open
	os.Symlink(outside, filepath.Join(rec, recName(1)))
	if msg, _, ok, err := s.Message(1); err == nil || ok || len(msg) > 0 {
		t.Fatalf("Message(1) read through a symlink: %q %v %v", msg, ok, err)
	}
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
		for _, p := range []string{filepath.Join(dir, "link"), filepath.Join(dir, "link") + "/", filepath.Join(dir, "link") + "/."} {
			if _, err := openSpool(p, "pr_9", nil); err == nil {
				t.Fatalf("opened %q", p)
			}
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
	t.Run("this run marked for another", func(t *testing.T) {
		dir := t.TempDir()
		mustOpen(t, dir).close()
		o, err := openSpool(dir, "pr_2", nil)
		if err != nil {
			t.Fatal(err)
		}
		o.close()
		os.RemoveAll(filepath.Join(dir, "pr_9"))
		os.Rename(filepath.Join(dir, "pr_2"), filepath.Join(dir, "pr_9"))
		os.WriteFile(filepath.Join(dir, "pr_9", "tmp", "x"), []byte("keep"), 0o600)
		if _, err := openSpool(dir, "pr_9", nil); err == nil {
			t.Fatal("opened")
		}
		keep(t, filepath.Join(dir, "pr_9", "tmp", "x"))
	})
	t.Run("this run's mark a symlink", func(t *testing.T) {
		dir := t.TempDir()
		mustOpen(t, dir).close()
		mark := filepath.Join(t.TempDir(), "mark")
		os.Rename(filepath.Join(dir, "pr_9", runMark), mark)
		os.Symlink(mark, filepath.Join(dir, "pr_9", runMark))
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

// Two pod runs that open a new SpoolDir at the same time both get it: the
// one that did not make the mark finds it made.
func TestSpoolDirOpenedByTwoAtOnce(t *testing.T) {
	for i := range 300 {
		dir := filepath.Join(t.TempDir(), "spool")
		errs := make(chan error, 2)
		for _, run := range []string{"pr_a", "pr_b"} {
			go func() {
				s, err := openSpool(dir, run, nil)
				if err == nil {
					s.close()
				}
				errs <- err
			}()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatalf("try %d: %v", i, err)
			}
		}
	}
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

// With the real gateway: two agents share SpoolDir. Agent A's runner went
// down with a record not sent; agent B's runner starts, is told hello, runs
// and stops; then A's runner comes back and the gateway stores A's record.
func TestGatewaySharedSpoolDir(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gw := gateway.New(loop{st}, func(_ context.Context, bearer string) (gateway.Pod, error) {
		switch bearer {
		case "tok-a":
			return gateway.Pod{Agent: "ag_a", Run: "pr_a"}, nil
		case "tok":
			return gateway.Pod{Agent: "ag_b", Run: "pr_9"}, nil
		}
		return gateway.Pod{}, errors.New("unknown token")
	}, func() {})
	seedRun(t, st, "a", gateway.Pod{Agent: "ag_a", Run: "pr_a"}, "tu_a")
	seedRun(t, st, "b", gateway.Pod{Agent: "ag_b", Run: "pr_9"})
	p := newPod(t, newServerFor(t, gw))
	a, err := openSpool(p.spool, "pr_a", nil)
	if err != nil {
		t.Fatal(err)
	}
	a.Received("tu_a")
	a.Append(time.Now(), []byte(`{"type":"step_start","turn_id":"tu_a","step":1}`))
	a.close()

	stop := p.start() // agent B
	eventually(t, "B's adapter", func() bool { return len(p.pids()) > 0 })
	time.Sleep(300 * time.Millisecond) // B's hello is long in by now
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p.spool, "pr_a", "rec", recName(1))); err != nil {
		t.Fatalf("A's record gone after B ran: %v", err)
	}

	cfg := p.config() // agent A again
	cfg.Token, cfg.PodRun = "tok-a", "pr_a"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunAgent(ctx, cfg) }()
	eventually(t, "A's record stored", func() bool {
		got := adapterRecords(t, st)
		return len(got) >= 1 && got[0].PodRun == "pr_a" && string(got[0].Turn) == "tu_a"
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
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
	gw := gateway.New(loop{st}, func(_ context.Context, bearer string) (gateway.Pod, error) {
		if bearer != "tok" {
			return gateway.Pod{}, errors.New("unknown token")
		}
		return gateway.Pod{Agent: "ag_1", Run: "pr_9"}, nil
	}, func() {})
	seedRun(t, st, "lead", gateway.Pod{Agent: "ag_1", Run: "pr_9"}, "tu_1")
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
	if got := adapterRecords(t, st); len(got) != 0 {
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
	gw := gateway.New(loop{st}, func(_ context.Context, bearer string) (gateway.Pod, error) {
		if bearer != "tok" {
			return gateway.Pod{}, errors.New("unknown token")
		}
		return gateway.Pod{Agent: "ag_1", Run: "pr_9"}, nil
	}, func() {})
	seedRun(t, st, "lead", gateway.Pod{Agent: "ag_1", Run: "pr_9"}, "tu_1", "tu_2")
	p.serverURL = newServerFor(t, gw)
	p.start()
	var got []domain.Event
	eventually(t, "the gateway to store the spool", func() bool {
		got = adapterRecords(t, st)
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
