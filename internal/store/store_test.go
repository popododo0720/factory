package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"testing"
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
		if err := s.db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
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
