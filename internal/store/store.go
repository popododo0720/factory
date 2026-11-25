// Package store is the SQLite store, the single source of truth of the
// server (module-map.md, "상태의 주인"). This first part holds the events
// table: the append-only log of server, adapter and derived records.
//
// Append-only is enforced by the schema, not only by this API: triggers
// abort every UPDATE and DELETE on events. Adapter records are deduplicated
// on their replay key (agent, pod run, seq), so a runner can resend its spool
// after a reconnect or a server restart and nothing is stored twice.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/popododo0720/factory/internal/domain"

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
const pragmas = "_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"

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
	// read-then-write in AppendAdapterEvents free of races.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema+devicesSchema+agentsSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: create schema: %w", err)
	}
	return &Store{db: db}, nil
}

// testHookAfterInsert, set only by tests, runs inside the write transaction
// after each insert.
var testHookAfterInsert func(seq int64)

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// ErrSeqGap means a batch is not one run of consecutive seqs, or does not
// continue the records already stored for its pod run. Nothing was stored and
// no ack was given: the runner resends from its last ack + 1.
var ErrSeqGap = errors.New("store: adapter records do not continue the stored sequence")

// AppendAdapterEvents stores records of one pod run of an agent. Each record
// carries Seq, Turn, At, Type and Payload; Agent, PodRun and Source are set
// here. Seqs within the batch count up by one. Records at or below the stored
// ackedSeq are replays and are skipped; the rest must start at ackedSeq+1.
// On any error nothing of the batch is stored and there is no ack. Otherwise
// it returns the highest seq stored for the pod run, which the runner may
// drop from its spool.
//
// The derived records that follow from adapter records (context_change) are
// not written yet; that comes with the gateway.
func (s *Store) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (ackedSeq int64, err error) {
	if agent == "" || run == "" {
		return 0, errors.New("store: adapter records need an agent and a pod run")
	}
	for i, e := range events {
		if e.Seq < 1 {
			return 0, fmt.Errorf("store: adapter record seq %d, want >= 1", e.Seq)
		}
		if i > 0 && e.Seq != events[i-1].Seq+1 {
			return 0, fmt.Errorf("%w: seq %d after %d in one batch", ErrSeqGap, e.Seq, events[i-1].Seq)
		}
		if e.Type == "" || e.At.IsZero() || len(e.Payload) == 0 {
			return 0, fmt.Errorf("store: adapter record seq %d needs a type, a time and a payload", e.Seq)
		}
		if !time.Unix(0, e.At.UnixNano()).Equal(e.At) {
			return 0, fmt.Errorf("store: adapter record seq %d: time %s is outside 1678-2262 and cannot be stored", e.Seq, e.At)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM events WHERE source = 'adapter' AND agent = ? AND pod_run = ?`,
		string(agent), string(run)).Scan(&ackedSeq); err != nil {
		return 0, err
	}
	for _, e := range events {
		if e.Seq <= ackedSeq {
			continue // a replay of a stored record
		}
		if e.Seq != ackedSeq+1 {
			return 0, fmt.Errorf("%w: got seq %d, stored up to %d", ErrSeqGap, e.Seq, ackedSeq)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES (?, ?, 'adapter', ?, ?, ?, ?, ?)`,
			string(agent), string(e.Turn), string(run), e.Seq, e.At.UTC().UnixNano(), e.Type, []byte(e.Payload)); err != nil {
			return 0, err
		}
		if testHookAfterInsert != nil {
			testHookAfterInsert(e.Seq)
		}
		ackedSeq = e.Seq
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return ackedSeq, nil
}

// EventsAfter returns up to limit records with an id above afterID, in id
// order: the reading order, and where a reader resumes.
func (s *Store) EventsAfter(ctx context.Context, afterID int64, limit int) ([]domain.Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, agent, turn, source, COALESCE(pod_run, ''), COALESCE(seq, 0), at, type, payload
		 FROM events WHERE id > ? ORDER BY id LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Event
	for rows.Next() {
		var (
			e                           domain.Event
			agent, turn, source, podRun string
			at                          int64
			payload                     []byte
		)
		if err := rows.Scan(&e.ID, &agent, &turn, &source, &podRun, &e.Seq, &at, &e.Type, &payload); err != nil {
			return nil, err
		}
		e.Agent, e.Turn, e.Source, e.PodRun = domain.AgentID(agent), domain.TurnID(turn), domain.EventSource(source), domain.PodRunID(podRun)
		e.At, e.Payload = time.Unix(0, at).UTC(), payload
		out = append(out, e)
	}
	return out, rows.Err()
}
