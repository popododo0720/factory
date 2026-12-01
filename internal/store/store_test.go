package store

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var t0 = time.Date(2026, 11, 25, 10, 0, 0, 123456789, time.UTC)

// recs builds adapter records with seqs from..to.
func recs(from, to int64) []domain.Event {
	var out []domain.Event
	for seq := from; seq <= to; seq++ {
		out = append(out, domain.Event{Turn: "tu_1", Seq: seq, At: t0.Add(time.Duration(seq) * time.Second),
			Type: "step_start", Payload: json.RawMessage(fmt.Sprintf(`{"step":%d}`, seq))})
	}
	return out
}

// live makes run a live pod run of agent, and turns running turns of it, as
// the store takes adapter records only of those (Shared
// 2026-11-25-control-loop). Plain rows, no records: the tests count records.
// An agent or turn already there is kept.
func live(s *Store, agent domain.AgentID, run domain.PodRunID, turns ...domain.TurnID) error {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO agents (id, name, harness, model, instructions, lifetime, pod_mode, secret_refs, login_group,
		spawn_disposable, spawn_standing, created_at) VALUES (?, ?, 'pi', 'm', '', 'standing', 'on_demand', '[]', '', 'no', 'no', 1)`, agent, agent); err != nil {
		return err
	}
	if _, err := execByHand(s.db, `INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES (?, ?, ?, 1)`, run, agent, hash(string(run))); err != nil {
		return err
	}
	for _, tu := range turns {
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO sessions (id, agent, title, created_at) VALUES (?, ?, '', 1)`, "se_"+tu, agent); err != nil {
			return err
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO turns (id, session, agent, from_kind, from_id, send_key, input, state, wait_reason, started_at, created_at)
			VALUES (?, ?, ?, 'system', '', '', '', 'running', NULL, 1, 1)`, tu, "se_"+tu, agent); err != nil {
			return err
		}
	}
	return nil
}

func mustLive(t *testing.T, s *Store, agent domain.AgentID, run domain.PodRunID, turns ...domain.TurnID) {
	t.Helper()
	if err := live(s, agent, run, turns...); err != nil {
		t.Fatal(err)
	}
}

// end ends run as a plain row, so that the agent may have another.
func end(t *testing.T, s *Store, run domain.PodRunID) {
	t.Helper()
	if _, err := execByHand(s.db, `UPDATE pod_runs SET ended_at = 2 WHERE id = ?`, run); err != nil {
		t.Fatal(err)
	}
}

func all(t *testing.T, s *Store) []domain.Event {
	t.Helper()
	evs, _, err := s.EventsAfter(context.Background(), 0, EventFilter{}, 1<<20)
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
	mustLive(t, s, "ag_1", "run_1", "tu_1")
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
	if after, _, _ := s.EventsAfter(context.Background(), evs[0].ID, EventFilter{}, 10); len(after) != 1 || after[0].ID != e.ID {
		t.Errorf("EventsAfter(first id) = %+v", after)
	}
}

// A runner resends its spool after a reconnect: replays are skipped, new
// records are added once, and a gap stores nothing.
func TestReplayIsDeduplicated(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "f.db"))
	mustLive(t, s, "ag_1", "run_1", "tu_1")
	appendOK(t, s, "ag_1", "run_1", recs(1, 3), 3)
	appendOK(t, s, "ag_1", "run_1", recs(1, 3), 3) // full replay
	appendOK(t, s, "ag_1", "run_1", recs(2, 5), 5) // overlap
	appendOK(t, s, "ag_1", "run_1", nil, 5)        // nothing new: tells the acked seq
	if _, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_1", recs(7, 8)); !errors.Is(err, ErrSeqGap) {
		t.Errorf("gap: err %v, want ErrSeqGap", err)
	}
	// Another pod run and another agent count from 1 on their own.
	end(t, s, "run_1")
	mustLive(t, s, "ag_1", "run_2")
	appendOK(t, s, "ag_1", "run_2", recs(1, 2), 2)
	mustLive(t, s, "ag_2", "run_3", "tu_2")
	other := recs(1, 1)
	other[0].Turn = "tu_2"
	appendOK(t, s, "ag_2", "run_3", other, 1)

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
	mustLive(t, s, "ag_1", "run_1", "tu_1")
	noType := recs(1, 1)
	noType[0].Type = ""
	tooLate := recs(1, 1)
	tooLate[0].At = time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC) // beyond int64 nanoseconds
	for _, tc := range []struct {
		name string
		evs  []domain.Event
		gap  bool
	}{
		{"seq 0", recs(0, 1), false},
		{"not contiguous", []domain.Event{recs(1, 1)[0], recs(3, 3)[0]}, true},
		{"repeated in batch", []domain.Event{recs(1, 1)[0], recs(1, 1)[0]}, true},
		{"no type", noType, false},
		{"time out of range", tooLate, false},
		{"gap from start", recs(2, 3), true},
	} {
		_, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_1", tc.evs)
		if err == nil || errors.Is(err, ErrSeqGap) != tc.gap {
			t.Errorf("%s: err %v, want ErrSeqGap %v", tc.name, err, tc.gap)
		}
	}
	// After an ack, a gap inside a batch is the same error as at its start.
	end(t, s, "run_1")
	mustLive(t, s, "ag_1", "run_9")
	appendOK(t, s, "ag_1", "run_9", recs(1, 1), 1)
	if _, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_9", []domain.Event{recs(2, 2)[0], recs(4, 4)[0]}); !errors.Is(err, ErrSeqGap) {
		t.Errorf("gap 2,4 after ack 1: err %v, want ErrSeqGap", err)
	}
	if _, err := s.AppendAdapterEvents(context.Background(), "", "run_1", recs(1, 1)); err == nil {
		t.Error("no agent: no error")
	}
	if n := len(all(t, s)); n != 1 {
		t.Errorf("stored %d records, want only run_9 seq 1", n)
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
		if err := live(s, "ag_1", "run_1", "tu_1"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		w := bufio.NewWriter(os.Stdout)
		// Past seq 1000, stop for good inside the write transaction, after
		// the batch's first insert and before its commit, and say so.
		testHookAfterInsert = func(seq int64) {
			if seq > 1000 && seq%5 == 1 {
				fmt.Fprintln(w, "mid")
				w.Flush()
				time.Sleep(time.Hour)
			}
		}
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
	os.Exit(writersKept(m))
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
	// Every seq the writer printed was acknowledged. "mid" means it is
	// stopped inside a write transaction with an insert not yet committed.
	var acked int64
	mid := false
	sc := bufio.NewScanner(out)
	deadline := time.AfterFunc(30*time.Second, func() { cmd.Process.Kill() })
	for !mid && sc.Scan() {
		if sc.Text() == "mid" {
			mid = true
			break
		}
		if acked, err = strconv.ParseInt(sc.Text(), 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	deadline.Stop()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if !mid || acked != 1000 {
		t.Fatalf("writer did not stop mid-transaction after ack 1000: mid %v, acked %d", mid, acked)
	}

	s := open(t, path)
	stored, err := s.AppendAdapterEvents(context.Background(), "ag_1", "run_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Exactly the acked records: none lost, nothing of the open batch kept.
	if n := len(all(t, s)); stored != acked || int64(n) != acked {
		t.Fatalf("after the kill: acked %d, stored seq up to %d in %d records", acked, stored, n)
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
	t.Logf("killed mid-transaction after ack %d; %d on disk after restart", acked, stored)
}

// insertAdapter adds adapter record seq of ag_1/run_1 the way the store
// does: without an id.
func insertAdapter(t *testing.T, db *sql.DB, seq int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload)
		VALUES ('ag_1', 'tu_1', 'adapter', 'run_1', ?, 1, 'step_start', ?)`, seq, []byte(fmt.Sprintf(`{"step":%d}`, seq))); err != nil {
		t.Fatalf("insert adapter seq %d: %v", seq, err)
	}
}

// wantOnlyFirst checks that the table holds n rows and row 1 is still the
// adapter record insertAdapter wrote for seq 1.
func wantOnlyFirst(t *testing.T, s *Store, n int) {
	t.Helper()
	var (
		count           int
		source, payload string
	)
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT source, CAST(payload AS TEXT) FROM events WHERE id = 1`).Scan(&source, &payload); err != nil {
		t.Fatal(err)
	}
	if count != n || source != "adapter" || payload != `{"step":1}` {
		t.Errorf("records changed: %d rows, row 1 %s %s", count, source, payload)
	}
}

// The schema itself refuses to change or remove a record, whoever asks.
func TestEventsAreAppendOnly(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "f.db"))
	insertAdapter(t, s.db, 1)
	for _, q := range []string{
		`UPDATE events SET payload = x'00'`,
		`DELETE FROM events`,
		// REPLACE on the replay key and on the primary key removes a row
		`INSERT OR REPLACE INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', 'tu_1', 'adapter', 'run_1', 1, 0, 'x', x'00')`,
		`INSERT OR REPLACE INTO events (id, agent, turn, source, at, type, payload) VALUES (1, 'ag_1', '', 'server', 0, 'x', x'00')`,
		`REPLACE INTO events (id, agent, turn, source, at, type, payload) VALUES (1, 'ag_1', '', 'server', 0, 'x', x'00')`,
		`INSERT INTO events (id, agent, turn, source, at, type, payload) VALUES (1, 'ag_1', '', 'server', 0, 'x', x'00') ON CONFLICT (id) DO UPDATE SET type = 'x'`,
		`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', '', 'adapter', 'run_1', 1, 0, 'x', x'00')`, // duplicate key
		// the replay key belongs to adapter records, with the right types
		`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', '', 'adapter', 0, 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', '', 'adapter', '', 2, 0, 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', '', 'adapter', 'run_1', 0, 0, 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', '', 'adapter', 'run_1', 'bad', 0, 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', '', 'adapter', 'run_1', 2.5, 0, 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, pod_run, at, type, payload) VALUES ('ag_1', '', 'server', 'run_1', 0, 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, seq, at, type, payload) VALUES ('ag_1', '', 'derived', 3, 0, 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', '', 'server', 'soon', 'x', x'00')`,
		`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('ag_1', '', 'other', 0, 'x', x'00')`,
	} {
		if _, err := s.db.Exec(q); err == nil {
			t.Errorf("%s: allowed", q)
		}
	}
	wantOnlyFirst(t, s, 1)
	// Records of every source with the right keys still go in.
	insertAdapter(t, s.db, 2)
	for _, src := range []string{"server", "derived"} {
		if _, err := s.db.Exec(`INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('', '', ?, 0, 'x', x'00')`, src); err != nil {
			t.Errorf("%s record: %v", src, err)
		}
	}
	wantOnlyFirst(t, s, 4)
}

// A connection opened without the store's options cannot replace a stored
// record either: the schema refuses it.
func TestOtherConnectionCannotReplace(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.db")
	s := open(t, p)
	insertAdapter(t, s.db, 1)
	raw, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, q := range []string{
		`REPLACE INTO events (id, agent, turn, source, at, type, payload) VALUES (1, 'ag_1', '', 'server', 0, 'x', x'00')`,
		`INSERT OR REPLACE INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES ('ag_1', 'tu_1', 'adapter', 'run_1', 1, 0, 'x', x'00')`,
		`INSERT INTO events (id, agent, turn, source, at, type, payload) VALUES (1, 'ag_1', '', 'server', 0, 'x', x'00') ON CONFLICT DO UPDATE SET type = 'x'`,
		`DELETE FROM events`,
	} {
		if _, err := raw.Exec(q); err == nil {
			t.Errorf("%s: allowed on a plain connection", q)
		}
	}
	wantOnlyFirst(t, s, 1)
}

// Ids are positive. A BEFORE INSERT trigger sees -1 as NEW.id of a row that
// has no id yet; if another connection could store a row with id -1, the
// replace trigger would refuse every later insert without an id.
func TestIDsArePositive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.db")
	s := open(t, p)
	insertAdapter(t, s.db, 1)
	raw, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, id := range []int{-1, 0} {
		if _, err := raw.Exec(fmt.Sprintf(`INSERT INTO events (id, agent, turn, source, at, type, payload) VALUES (%d, 'ag_1', '', 'server', 0, 'x', x'00')`, id)); err == nil {
			t.Errorf("id %d allowed", id)
		}
	}
	insertAdapter(t, s.db, 2) // the store's next insert still works
	wantOnlyFirst(t, s, 2)
}

// A path with URI characters names exactly that file, and the connection
// options still apply.
func TestOpenPathWithURICharacters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events#backup&y=%41.db") // '?' is not a valid file name on Windows: see TestFileURI
	s := open(t, path)
	insertAdapter(t, s.db, 1)
	if _, err := os.Stat(path); err != nil {
		t.Errorf("database not at %s: %v", path, err)
	}
	for _, neighbour := range []string{"events", "events#backup"} {
		if _, err := os.Stat(filepath.Join(dir, neighbour)); err == nil {
			t.Errorf("wrote %s", neighbour)
		}
	}
	for pragma, want := range map[string]string{"journal_mode": "wal", "synchronous": "2"} {
		var got string
		if err := queryRowByHand(s.db, "PRAGMA "+pragma).Scan(&got); err != nil || got != want {
			t.Errorf("PRAGMA %s = %q, %v; want %q", pragma, got, err, want)
		}
	}
}

// Every URI character stays in the file name.
func TestFileURI(t *testing.T) {
	dir := t.TempDir()
	name := "e#v?x=1&y=%41 z.db"
	uri, err := fileURI(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.RawQuery != "" || u.Fragment != "" || path.Base(u.Path) != name {
		t.Errorf("%s parses to %+v, %v", uri, u, err)
	}
}

// "link/../events.db" is the file the OS opens: next to the link's target,
// not next to the link.
func TestOpenFollowsSymlinkBeforeDotDot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "actual", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "actual", "sub"), filepath.Join(root, "link")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	sep := string(filepath.Separator)
	s := open(t, root+sep+"link"+sep+".."+sep+"events.db") // not filepath.Join: it would drop "link/.."
	insertAdapter(t, s.db, 1)
	if _, err := os.Stat(filepath.Join(root, "actual", "events.db")); err != nil {
		t.Errorf("not in actual/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "events.db")); err == nil {
		t.Error("wrote events.db next to the link")
	}
}
