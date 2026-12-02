package store

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func userVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := queryRowByHand(db, `PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func setMigrations(t *testing.T, ms ...string) {
	t.Helper()
	old := migrations
	migrations = ms
	t.Cleanup(func() { migrations = old })
}

// A new database gets every migration; opening it again runs none.
func TestNewDatabaseIsAtTheLatestVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	s := open(t, path)
	createAgent(s, agent("ag_1"), created)
	s.Close()
	if v := userVersion(t, path); v != len(migrations) {
		t.Fatalf("version %d, want %d", v, len(migrations))
	}
	s = open(t, path)
	if n := count(t, s, "agents"); n != 1 {
		t.Errorf("%d agents after reopening", n)
	}
}

// A database made before versions (tables there, user_version 0) takes
// version 1 unchanged.
func TestDatabaseFromBeforeVersions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execByHand(db, migrations[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO devices (id, name, token_hash, created_at, last_seen) VALUES ('dv_1', 'x', randomblob(32), 1, 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s := open(t, path)
	if n := count(t, s, "devices"); n != 1 || userVersion(t, path) != len(migrations) {
		t.Errorf("%d devices, version %d", n, userVersion(t, path))
	}
}

// A later migration runs once, on a database at the version before it, and
// keeps what is stored.
func TestUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	v1 := migrations[0]
	setMigrations(t, v1)
	s := open(t, path)
	createAgent(s, agent("ag_1"), created)
	s.Close()
	setMigrations(t, v1, `CREATE TABLE notes (id TEXT PRIMARY KEY) STRICT; INSERT INTO notes VALUES ('n1');`)
	s = open(t, path)
	s.Close()
	s = open(t, path) // a second open must not run it again: the INSERT would fail
	if n := count(t, s, "notes"); n != 1 || count(t, s, "agents") != 1 || userVersion(t, path) != 2 {
		t.Errorf("%d notes, %d agents, version %d", n, count(t, s, "agents"), userVersion(t, path))
	}
}

// A migration that fails leaves the database at the version before it,
// with nothing of the failed migration in it.
func TestFailedMigrationChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	v1 := migrations[0]
	setMigrations(t, v1)
	open(t, path).Close()
	setMigrations(t, v1, `CREATE TABLE half (id TEXT) STRICT; INSERT INTO nope VALUES (1);`)
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "schema version 2") {
		t.Fatalf("open: %v", err)
	}
	setMigrations(t, v1)
	s := open(t, path)
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name = 'half'`).Scan(&n)
	if n != 0 || userVersion(t, path) != 1 {
		t.Errorf("half table %d, version %d", n, userVersion(t, path))
	}
}

// A database at a version this binary does not know (newer, or negative) is
// refused before anything is written: the file keeps its bytes and its
// journal mode, and Open fails without a panic.
func TestUnknownVersionIsRefusedUntouched(t *testing.T) {
	for _, v := range []int{99, len(migrations) + 1, -1} {
		path := filepath.Join(t.TempDir(), "f.db")
		db, err := sql.Open("sqlite", path) // default journal mode: delete
		if err != nil {
			t.Fatal(err)
		}
		if _, err := execByHand(db, fmt.Sprintf(`CREATE TABLE later (x INTEGER) STRICT; PRAGMA user_version = %d`, v)); err != nil {
			t.Fatal(err)
		}
		db.Close()
		before, _ := os.ReadFile(path)
		if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("version %d;", v)) {
			t.Errorf("version %d: open: %v", v, err)
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(before, after) {
			t.Errorf("version %d: the file changed", v)
		}
		db, _ = sql.Open("sqlite", path)
		var mode string
		queryRowByHand(db, `PRAGMA journal_mode`).Scan(&mode)
		db.Close()
		if mode != "delete" || userVersion(t, path) != v {
			t.Errorf("version %d: journal %s, version now %d", v, mode, userVersion(t, path))
		}
	}
}

// Between Open's check and the migration another factoryd may have moved the
// database on; the migration checks again under its lock.
func TestMigrateChecksUnderItsLock(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := execByHand(db, `PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db); err == nil || !strings.Contains(err.Error(), "version 99;") {
		t.Errorf("migrate: %v", err)
	}
}

// Migration 2 on a database whose live agents already share a parent and a
// name fails with what to do, and leaves the rows and version 1 as they were.
func TestNameMigrationOnDuplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	ins := `INSERT INTO agents (id, name, harness, model, instructions, lifetime, pod_mode, secret_refs, login_group,
		spawn_disposable, spawn_standing, created_at) VALUES (?, 'lead', 'pi', 'm', '', 'standing', 'always', '[]', '', 'no', 'no', 1)`
	if _, err := execByHand(db, migrations[0]+`PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ag_1", "ag_2"} {
		if _, err := db.Exec(ins, id); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "schema version 2") || !strings.Contains(err.Error(), "share a parent and a name") {
		t.Fatalf("open: %v", err)
	}
	db, _ = sql.Open("sqlite", path)
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM agents`).Scan(&n)
	db.Close()
	if n != 2 || userVersion(t, path) != 1 {
		t.Errorf("%d agents, version %d", n, userVersion(t, path))
	}
	// Renamed as the error says, it migrates.
	db, _ = sql.Open("sqlite", path)
	db.Exec(`UPDATE agents SET name = 'lead2' WHERE id = 'ag_2'`)
	db.Close()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if v := userVersion(t, path); v != len(migrations) {
		t.Errorf("version %d", v)
	}
}

// Migration 3 on a database with two running turns of one agent fails with
// what to do, and leaves the turns and version 2 as they were.
func TestTurnMigrationOnTwoRunning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execByHand(db, migrations[0]+migrations[1]+`PRAGMA user_version = 2;
		INSERT INTO agents (id, name, harness, model, instructions, lifetime, pod_mode, secret_refs, login_group, spawn_disposable, spawn_standing, created_at)
			VALUES ('ag_1', 'lead', 'pi', 'm', '', 'standing', 'always', '[]', '', 'no', 'no', 1);
		INSERT INTO sessions (id, agent, title, created_at) VALUES ('se_1', 'ag_1', '', 1);
		INSERT INTO turns (id, session, agent, from_kind, from_id, send_key, input, state, started_at, created_at) VALUES
			('tu_1', 'se_1', 'ag_1', 'system', '', '', 'x', 'running', 5, 1),
			('tu_2', 'se_1', 'ag_1', 'system', '', '', 'x', 'running', 5, 1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "schema version 3") || !strings.Contains(err.Error(), "two running turns") {
		t.Fatalf("open: %v", err)
	}
	db, _ = sql.Open("sqlite", path)
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM turns WHERE state = 'running'`).Scan(&n)
	db.Close()
	if n != 2 || userVersion(t, path) != 2 {
		t.Errorf("%d running, version %d", n, userVersion(t, path))
	}
	// Ended as the error says, it migrates.
	db, _ = sql.Open("sqlite", path)
	if _, err := db.Exec(`UPDATE turns SET state = 'done', started_at = NULL, outcome = 'failed', final_text = '', error = 'two running turns', ended_at = 9 WHERE id = 'tu_2'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if v := userVersion(t, path); v != len(migrations) {
		t.Errorf("version %d", v)
	}
}

// A migration that fails on anything but a unique constraint gets no hint:
// here the index of migration 2 is already there, with no duplicate names.
func TestNoHintForOtherFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execByHand(db, migrations[0]+migrations[1]+`PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err = Open(ctx, path)
	if err == nil || !strings.Contains(err.Error(), "schema version 2") || strings.Contains(err.Error(), "share a parent and a name") {
		t.Errorf("open: %v", err)
	}
}

// Processes that open a new database at once (serve, and pair beside it)
// each open it, and it is migrated once. Repeated, as the race is narrow.
func TestConcurrentOpens(t *testing.T) {
	v1 := migrations[0]
	setMigrations(t, v1, `CREATE TABLE notes (id TEXT PRIMARY KEY) STRICT; INSERT INTO notes VALUES ('n1');`)
	for range 25 {
		path := filepath.Join(t.TempDir(), "f.db")
		errs := make(chan error, 8)
		for range 8 {
			go func() {
				s, err := Open(ctx, path)
				if err == nil {
					s.Close()
				}
				errs <- err
			}()
		}
		for range 8 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		s := open(t, path)
		var mode string
		queryRowByHand(s.db, `PRAGMA journal_mode`).Scan(&mode)
		if n := count(t, s, "notes"); n != 1 || userVersion(t, path) != 2 || mode != "wal" {
			t.Fatalf("%d notes, version %d, journal %s", n, userVersion(t, path), mode)
		}
		s.Close()
	}
}
