package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

var t0 = time.Date(2026, 11, 25, 10, 0, 0, 123456789, time.UTC)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// recs builds adapter records with seqs from..to.
func recs(from, to int64) []domain.Event {
	var out []domain.Event
	for seq := from; seq <= to; seq++ {
		out = append(out, domain.Event{Turn: "tu_1", Seq: seq, At: t0.Add(time.Duration(seq) * time.Second),
			Type: "step_start", Payload: json.RawMessage(fmt.Sprintf(`{"step":%d}`, seq))})
	}
	return out
}

func all(t *testing.T, s *Store) []domain.Event {
	t.Helper()
	evs, err := s.EventsAfter(context.Background(), 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func appendOK(t *testing.T, s *Store, agent domain.AgentID, run domain.PodRunID, evs []domain.Event, want int64) {
	t.Helper()
	got, err := s.AppendAdapterEvents(context.Background(), agent, run, evs)
	if err != nil || got != want {
		t.Fatalf("append %d records: acked %d, %v; want %d", len(evs), got, err, want)
	}
}

func TestAdapterRecordsRoundTrip(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "f.db"))
	appendOK(t, s, "ag_1", "run_1", recs(1, 2), 2)
	evs := all(t, s)
	if len(evs) != 2 {
		t.Fatalf("got %d records", len(evs))
	}
	e := evs[1]
	if e.ID <= evs[0].ID || e.Agent != "ag_1" || e.Turn != "tu_1" || e.Source != domain.SourceAdapter ||
		e.PodRun != "run_1" || e.Seq != 2 || !e.At.Equal(t0.Add(2*time.Second)) || e.Type != "step_start" || string(e.Payload) != `{"step":2}` {
		t.Errorf("got %+v", e)
	}
	if key, ok := e.ReplayKey(); !ok || key != (domain.ReplayKey{Agent: "ag_1", PodRun: "run_1", Seq: 2}) {
		t.Errorf("replay key %+v %v", key, ok)
	}
	if after, _ := s.EventsAfter(context.Background(), evs[0].ID, 10); len(after) != 1 || after[0].ID != e.ID {
		t.Errorf("EventsAfter(first id) = %+v", after)
	}
}

// A runner resends its spool after a reconnect: replays are skipped, new
// records are added once, and a gap stores nothing.
func TestReplayIsDeduplicated(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "f.db"))
	appendOK(t, s, "ag_1", "run_1", recs(1, 3), 3)
	appendOK(t, s, "ag_1", "run_1", recs(1, 3), 3) // full replay
	appendOK(t, s, "ag_1", "run_1", recs(2, 5), 5) // overlap
	appendOK(t, s, "ag_1", "run_1", nil, 5)        // nothing new: tells the acked seq
	if _, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_1", recs(7, 8)); !errors.Is(err, ErrSeqGap) {
		t.Errorf("gap: err %v, want ErrSeqGap", err)
	}
	// Another pod run and another agent count from 1 on their own.
	appendOK(t, s, "ag_1", "run_2", recs(1, 2), 2)
	appendOK(t, s, "ag_2", "run_1", recs(1, 1), 1)

	seen := map[domain.ReplayKey]int{}
	for _, e := range all(t, s) {
		k, _ := e.ReplayKey()
		seen[k]++
	}
	if len(seen) != 8 {
		t.Errorf("stored %d distinct records, want 8: %v", len(seen), seen)
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("%+v stored %d times", k, n)
		}
	}
}

func TestBadBatchesStoreNothing(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "f.db"))
	noType := recs(1, 1)
	noType[0].Type = ""
	for name, evs := range map[string][]domain.Event{
		"seq 0":          recs(0, 1),
		"not contiguous": {recs(1, 1)[0], recs(3, 3)[0]},
		"no type":        noType,
		"gap from start": recs(2, 3),
	} {
		if _, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_1", evs); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := s.AppendAdapterEvents(context.Background(), "", "run_1", recs(1, 1)); err == nil {
		t.Error("no agent: no error")
	}
	if n := len(all(t, s)); n != 0 {
		t.Errorf("stored %d records", n)
	}
}

// The schema itself refuses to change or remove a record, whoever asks.
func TestEventsAreAppendOnly(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "f.db"))
	appendOK(t, s, "ag_1", "run_1", recs(1, 1), 1)
	for _, q := range []string{
		`UPDATE events SET payload = '{}'`,
		`DELETE FROM events`,
		`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', '', 'adapter', 0, 'x', '{}')`, // adapter without replay key
		`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', '', 'adapter', 'run_1', 1, 0, 'x', '{}')`,
	} {
		if _, err := s.db.Exec(q); err == nil {
			t.Errorf("%s: allowed", q)
		}
	}
	if evs := all(t, s); len(evs) != 1 || string(evs[0].Payload) != `{"step":1}` {
		t.Errorf("records changed: %+v", evs)
	}
}

// crashChildEnv makes the test binary a writer that appends batches forever
// and prints each acked seq; TestKilledServerLosesNoAckedRecord kills it.
const crashChildEnv = "STORE_TEST_CRASH_CHILD_DB"

func TestMain(m *testing.M) {
	if path := os.Getenv(crashChildEnv); path != "" {
		s, err := Open(context.Background(), path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		w := bufio.NewWriter(os.Stdout)
		for next := int64(1); ; next += 5 {
			acked, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_1", recs(next, next+4))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			fmt.Fprintln(w, acked)
			w.Flush()
		}
	}
	os.Exit(m.Run())
}

// Kill the server process mid-write: every seq it acknowledged is on disk
// after a restart, and the runner's resend of everything stores each record
// exactly once (build step 2: no records missing after a server restart).
func TestKilledServerLosesNoAckedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), crashChildEnv+"="+path)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Keep reading while the writer runs, so it is killed mid-transaction and
	// not while blocked on a full pipe. Every seq it printed before it died
	// was acknowledged.
	ackedc := make(chan int64, 1<<16)
	go func() {
		defer close(ackedc)
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			n, err := strconv.ParseInt(sc.Text(), 10, 64)
			if err != nil {
				return
			}
			ackedc <- n
		}
	}()
	var acked int64
	for n := range ackedc {
		if acked = n; acked >= 1000 {
			break
		}
	}
	time.Sleep(time.Duration(acked%7) * time.Millisecond)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for n := range ackedc {
		acked = n
	}
	cmd.Wait()
	if acked < 1000 {
		t.Fatalf("writer stopped at acked %d", acked)
	}

	s := open(t, path)
	stored, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if stored < acked {
		t.Fatalf("after the kill the store has seq up to %d, but %d was acknowledged", stored, acked)
	}
	// The runner resends its whole spool, plus records the server never saw.
	appendOK(t, s, "ag_1", "run_1", recs(1, stored+10), stored+10)
	evs := all(t, s)
	if int64(len(evs)) != stored+10 {
		t.Fatalf("stored %d records, want %d", len(evs), stored+10)
	}
	for i, e := range evs {
		if e.Seq != int64(i)+1 {
			t.Fatalf("record %d has seq %d", i, e.Seq)
		}
	}
	t.Logf("killed after acked seq %d; %d on disk after restart", acked, stored)
}
