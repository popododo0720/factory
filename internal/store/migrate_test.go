package store

import (
	"database/sql"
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
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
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
	s.CreateAgent(ctx, agent("ag_1"), created)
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
	if _, err := db.Exec(migrations[0]); err != nil {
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
	s.CreateAgent(ctx, agent("ag_1"), created)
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

// A database of a newer schema than this binary knows is refused, untouched.
func TestNewerDatabaseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	open(t, path).Close()
	db, _ := sql.Open("sqlite", path)
	db.Exec(`PRAGMA user_version = 99`)
	db.Close()
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "version 99") {
		t.Fatalf("open: %v", err)
	}
	if v := userVersion(t, path); v != 99 {
		t.Errorf("version changed to %d", v)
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
		s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
		if n := count(t, s, "notes"); n != 1 || userVersion(t, path) != 2 || mode != "wal" {
			t.Fatalf("%d notes, version %d, journal %s", n, userVersion(t, path), mode)
		}
		s.Close()
	}
}
