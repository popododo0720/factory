// Package store is the SQLite store, the single source of truth of the
// server (module-map.md, "상태의 주인"). This first part holds the events
// table: the append-only log of server, adapter and derived records.
//
// Append-only is enforced by the schema, not only by this API: triggers
// abort every UPDATE and DELETE on events, and every insert that would
// replace a stored row. Each adapter record carries its replay key
// (agent, pod run, seq), unique among adapter records, so the runner's
// resends can be deduplicated.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // pure Go: no cgo, so the server cross-compiles
)

// Store is an open database. It is safe for concurrent use.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS events (
	-- never reused: readers resume after an id. Positive, so no stored row has
	-- the id a BEFORE INSERT trigger sees for a row that has none yet (-1).
	id      INTEGER PRIMARY KEY AUTOINCREMENT CHECK (id > 0),
	agent   TEXT    NOT NULL,
	turn    TEXT    NOT NULL,
	source  TEXT    NOT NULL CHECK (source IN ('server', 'adapter', 'derived')),
	pod_run TEXT,
	seq     INTEGER,
	at      INTEGER NOT NULL, -- unix nanoseconds, UTC
	type    TEXT    NOT NULL,
	payload BLOB    NOT NULL,
	-- adapter records carry their replay key; no other record has one
	CHECK (CASE WHEN source = 'adapter' THEN pod_run IS NOT NULL AND pod_run <> '' AND seq IS NOT NULL AND seq >= 1
	            ELSE pod_run IS NULL AND seq IS NULL END)
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS events_replay ON events (agent, pod_run, seq) WHERE source = 'adapter';
-- INSERT OR REPLACE and UPSERT would remove or change a stored row without
-- an UPDATE or DELETE trigger firing (recursive_triggers is per connection):
-- refuse any insert that collides with a stored id or replay key.
CREATE TRIGGER IF NOT EXISTS events_no_replace BEFORE INSERT ON events
	WHEN EXISTS (SELECT 1 FROM events WHERE id = NEW.id)
	  OR (NEW.source = 'adapter' AND EXISTS (SELECT 1 FROM events
	        WHERE source = 'adapter' AND agent = NEW.agent AND pod_run = NEW.pod_run AND seq = NEW.seq))
	BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
CREATE TRIGGER IF NOT EXISTS events_no_update BEFORE UPDATE ON events
	BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
CREATE TRIGGER IF NOT EXISTS events_no_delete BEFORE DELETE ON events
	BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
`

// pragmas apply to every connection.
const pragmas = "_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_txlock=immediate"

// fileURI makes path an SQLite file URI, with '#', '?' and '%' escaped so they
// stay part of the file name. The directory is resolved the way the OS
// resolves it, symlinks first, so "link/../f.db" names the file the OS would
// open; the directory must exist.
func fileURI(path string) (string, error) {
	dir, file := filepath.Split(path) // not filepath.Dir: that drops "link/.." before the OS sees it
	if dir == "" {
		dir = "."
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(filepath.Join(dir, file))
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") { // C:/x on Windows
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String(), nil
}

// Open opens or creates the database at path. A commit is on disk when it
// returns (WAL, synchronous=FULL), so a record the server acknowledged
// survives a crash of the server or the machine.
func Open(ctx context.Context, path string) (*Store, error) {
	uri, err := fileURI(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri+"?"+pragmas)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has one writer anyway, and this keeps every
	// read-then-write of the store free of races.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: create schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }
