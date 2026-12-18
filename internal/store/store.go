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
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"

	"modernc.org/sqlite" // pure Go: no cgo, so the server cross-compiles
	sqlite3 "modernc.org/sqlite/lib"
)

// Store is an open database. It is safe for concurrent use.
type Store struct {
	db          *sql.DB
	afterCommit atomic.Pointer[func()]
	// clock is the server's time where a step is not given one:
	// AppendAdapterEvents, whose caller (the gateway) has no clock. Tests
	// set it.
	clock func() time.Time
}

// AfterCommit sets the one function called after every commit of this Store
// that wrote something (Shared 2026-11-26-send-stream). It is called on the
// committing goroutine, so it must return at once and must not call the
// store. Every write method commits through commit, which calls it.
//
// It is a hint, never the truth: a reader that missed it still finds the
// records, by id, on its next timed pass. Writes of another process (a
// factoryd command on the same file) are found that way only.
func (s *Store) AfterCommit(f func()) { s.afterCommit.Store(&f) }

// commit commits tx and then calls the AfterCommit function. A failed commit
// calls nothing.
func (s *Store) commit(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	if f := s.afterCommit.Load(); f != nil && *f != nil {
		(*f)()
	}
	return nil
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

// pragmas apply to every connection. The journal mode is not among them: it
// is kept in the file, and setWAL sets it once.
const pragmas = "_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)&_txlock=immediate"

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
	// Refuse a database this binary cannot migrate before anything is
	// written to it: setting WAL changes the file.
	if err := checkVersion(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := setWAL(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: set WAL mode: %w", err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, clock: time.Now}, nil
}

// setWAL puts the database in WAL mode. Two processes that open a new file
// at once (serve, and pair beside it) both try to switch it, and SQLite
// answers that with SQLITE_BUSY without waiting for busy_timeout; so a busy
// answer is tried again, for as long as busy_timeout would wait.
func setWAL(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var mode string
		err := db.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&mode)
		var se *sqlite.Error
		switch {
		case err == nil && mode != "wal":
			return fmt.Errorf("journal mode is %q", mode)
		case err == nil:
			return nil
		case !errors.As(err, &se) || se.Code()&0xff != sqlite3.SQLITE_BUSY || time.Now().After(deadline):
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// migrations[i] brings a database from schema version i to i+1; the version
// is SQLite's user_version, 0 in a new file. Only ever append: a migration
// that a database may already have run is never edited, a later one changes
// what it made. Version 1 is the schema as it was before versions (its
// statements say IF NOT EXISTS, so a database made then takes it unchanged).
//
// Each runs inside a transaction on a connection with foreign_keys on, and
// PRAGMA foreign_keys does nothing inside a transaction. So an entry here is
// a step that is valid with foreign keys on. Rebuilding a table that others
// reference (create new, copy, drop old, rename) is not such a step: it needs
// a migration kind of its own that sets foreign_keys off on its connection
// before BEGIN, runs PRAGMA foreign_key_check before COMMIT, and sets it on
// again. None exists yet; add it with the first such rebuild.
var migrations = []string{
	schema + devicesSchema + agentsSchema,
	agentNamesSchema,
	turnStatesSchema,
	// 4: Stream reads one turn's records by turn and id.
	`CREATE INDEX events_turn ON events (turn, id) WHERE turn <> '';`,
	// 5: Schedule reads when an agent's last turn ended.
	`CREATE INDEX turns_ended ON turns (agent, ended_at) WHERE state = 'done';`,
	blobsSchema,
	// 7: contextChange finds a session's last "context" record by primary
	// key. NULL = none yet, so a session from before this version starts
	// again from its next "context".
	`ALTER TABLE sessions ADD COLUMN context_event INTEGER REFERENCES events (id);`,
	// 8: Agents reads a page of the live agents in order, by name or not,
	// from the cursor (agentPageQuery).
	`CREATE INDEX agents_live_order ON agents (created_at, id) WHERE deleted_at IS NULL;
	CREATE INDEX agents_live_name_order ON agents (name, created_at, id) WHERE deleted_at IS NULL;`,
	// 9: an agent's failed starts in a row (domain.Unstarted). connected_at:
	// when the run's runner first connected; NULL = never. unstarted has a
	// row for an agent whose last ended run never connected. Both are
	// written only by endRun and RunConnected.
	`ALTER TABLE pod_runs ADD COLUMN connected_at INTEGER;
	CREATE TABLE unstarted (
		agent    TEXT    PRIMARY KEY REFERENCES agents (id),
		n        INTEGER NOT NULL CHECK (n > 0),
		last_end INTEGER NOT NULL
	) STRICT;`,
	// 10: async flag on turns (agent turns with async=1 wait in queue).
	`ALTER TABLE turns ADD COLUMN async INTEGER NOT NULL DEFAULT 0 CHECK (async IN (0, 1));`,
	// 11: watch loops, sealed eval tracking, and 3x error-hash circuit breaker.
	watchesSchema,
	// 12: personal subscription logins, keeper tokens, and pod-run credential bindings.
	loginsSchema,
	// 13: SQLite FTS5 full-text search index over append-only events.
	eventsFTSSchema,
}

// migrationHints[v] is added to the error when the migration to version v
// fails on a unique constraint, that is on what the database holds: what the
// operator fixes before starting again. Any other failure gets no hint. The
// database stays at the version before.
var migrationHints = map[int]string{
	2: agentNamesHint,
	3: turnStatesHint,
}

// migrate runs the migrations the database lacks, each in one transaction
// with its new version, so a failure leaves the database at the version
// before it. A database of a newer version than this binary knows is
// refused untouched: this binary would not know its tables.
func migrate(ctx context.Context, db *sql.DB) error {
	for {
		done, err := migrateOne(ctx, db)
		if err != nil || done {
			return err
		}
	}
}

// checkVersion refuses, before Open writes anything, a database whose
// version this binary does not know. migrateOne checks again under its lock.
func checkVersion(ctx context.Context, db *sql.DB) error {
	var v int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	return versionKnown(v)
}

// versionKnown: 0 up to len(migrations). user_version is any 32-bit number.
func versionKnown(v int) error {
	if v < 0 || v > len(migrations) {
		return fmt.Errorf("store: the database is at schema version %d; this factoryd knows 0 to %d", v, len(migrations))
	}
	return nil
}

func migrateOne(ctx context.Context, db *sql.DB) (done bool, err error) {
	tx, err := db.BeginTx(ctx, nil) // immediate: another process waits here
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var v int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return false, err
	}
	if err := versionKnown(v); err != nil {
		return false, err
	}
	if v == len(migrations) {
		return true, nil
	}
	if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
		hint := ""
		if se := (*sqlite.Error)(nil); errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
			hint = migrationHints[v+1]
		}
		return false, fmt.Errorf("store: migrate to schema version %d: %w%s", v+1, err, hint)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
		return false, err
	}
	return false, tx.Commit()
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

// ErrRunEnded: the pod run is over (or is not one of the agent's); it stores
// nothing more. The end of a run ends its turn, so a record let in after it
// would be a record of a finished turn. It is also the result when
// AppendAdapterEvents ended the run itself.
var ErrRunEnded = errors.New("store: the pod run has ended")

// podStoppedTurnMismatch: the pod_stopped reason when AppendAdapterEvents
// ends a run whose runner sent a record of a turn that is not running.
const podStoppedTurnMismatch = "turn_mismatch"

// AppendAdapterEvents stores records of one pod run of an agent. Each record
// carries Seq, Turn, At, Type and Payload; Agent, PodRun and Source are set
// here. Seqs within the batch count up by one. Records at or below the stored
// ackedSeq are replays and are skipped; the rest must start at ackedSeq+1.
// It returns the highest seq stored for the pod run, which the runner may
// drop from its spool. A nil batch stores nothing and returns the stored seq.
//
// A batch is answered in one of three ways (Shared 2026-11-25-control-loop):
// stored (the ack); not now (an error, nothing stored, the runner sends it
// again); never (the run is ended in this transaction, ErrRunEnded). A
// refusal that leaves the run live does not exist: the spool is one
// sequence, and a record that is never stored would hold back every record
// behind it, the Running turn's turn_end included.
//
// In the same transaction:
//
//   - the pod run must be the agent's and live, else ErrRunEnded;
//   - every new record (a replay is skipped first, unchecked) must be of the
//     agent's Running turn. One that is not is a "never": the new records
//     before it stay stored, it and the rest are not, and the run ends as in
//     EndPodRun (pod_stopped "turn_mismatch", the Running turn Failed, or
//     Aborted if an abort was asked for). That commits; the result is
//     ErrRunEnded;
//   - a turn_end ends that turn: domain.OnTurnEnd (no held login until
//     logins exist) and setTurnState, the turn_state record at the server's
//     time, read under the write lock. OnTurnEnd's time is the record's cut
//     to [the turn's start, now], the start winning: a pod's clock in the
//     future would make the pod look busy for ever. A record after it in
//     the batch has no Running turn to be of.
//
// So "the turn_end is stored" and "the turn is over" never come apart, and
// no record of a turn comes after its end. A batch that stores nothing
// (hello, replays) commits nothing. A "context" record that differs from its
// conversation's one before gets its context_change right after it, in the
// same transaction (contextChange); a replay is skipped before that, so it
// is written once.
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
	tx, err := s.db.BeginTx(ctx, nil) // immediate: the write lock is held from here
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := s.clock()
	if !storable(now) {
		return 0, errTime
	}
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pod_runs WHERE id = ? AND agent = ? AND ended_at IS NULL`,
		string(run), string(agent)).Scan(&live); err != nil {
		return 0, err
	}
	if live == 0 {
		return 0, ErrRunEnded
	}
	running, _, err := runningTurn(ctx, tx, agent)
	if err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM events WHERE source = 'adapter' AND agent = ? AND pod_run = ?`,
		string(agent), string(run)).Scan(&ackedSeq); err != nil {
		return 0, err
	}
	stored := ackedSeq
	for _, e := range events {
		if e.Seq <= ackedSeq {
			continue // a replay of a stored record
		}
		if e.Seq != ackedSeq+1 {
			return 0, fmt.Errorf("%w: got seq %d, stored up to %d", ErrSeqGap, e.Seq, ackedSeq)
		}
		if running == nil || e.Turn != running.ID { // never storable: the run ends
			why := fmt.Sprintf("the runner sent a record of turn %q, which is not running", e.Turn)
			payload, err := towire.JSON(wire.PodStoppedPayload{PodRun: string(run), Reason: podStoppedTurnMismatch})
			if err != nil {
				return 0, err
			}
			if err := endRun(ctx, tx, agent, run, now, payload, why); err != nil {
				return 0, err
			}
			if err := s.commit(tx); err != nil {
				return 0, err
			}
			return 0, fmt.Errorf("%w: seq %d: %s", ErrRunEnded, e.Seq, why)
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO events (agent, turn, source, pod_run, seq, at, type, payload) VALUES (?, ?, 'adapter', ?, ?, ?, ?, ?)`,
			string(agent), string(e.Turn), string(run), e.Seq, e.At.UTC().UnixNano(), e.Type, []byte(e.Payload))
		if err != nil {
			return 0, err
		}
		if testHookAfterInsert != nil {
			testHookAfterInsert(e.Seq)
		}
		ackedSeq = e.Seq
		e.Agent, e.Source, e.PodRun = agent, domain.SourceAdapter, run
		if domain.IsContext(e) {
			id, err := res.LastInsertId()
			if err != nil {
				return 0, err
			}
			if err := contextChange(ctx, tx, *running, e, id); err != nil {
				return 0, err
			}
		}
		if ended, err := endTurn(ctx, tx, *running, e, now); err != nil {
			return 0, err
		} else if ended {
			running = nil
		}
	}
	if ackedSeq == stored { // nothing new: no commit, so no AfterCommit
		return ackedSeq, nil
	}
	if err := s.commit(tx); err != nil {
		return 0, err
	}
	return ackedSeq, nil
}

// contextChange runs right after the adapter "context" record e, of the
// Running turn t, was inserted as id. It compares e with the last "context"
// of t's session (sessions.context_event): when domain.DiffContext finds a
// difference, one context_change follows, with e's agent, turn and time
// (when the context changed, not when the server learned it). Either way e
// becomes the session's last. A session's first has nothing to compare with.
func contextChange(ctx context.Context, tx *sql.Tx, t domain.Turn, e domain.Event, id int64) error {
	var prev []byte // nil: no context before
	var prevID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT e.id, e.payload FROM sessions s JOIN events e ON e.id = s.context_event WHERE s.id = ?`, string(t.Session)).Scan(&prevID, &prev); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if c := domain.DiffContext(prev, e.Payload); c != nil {
		p := towire.ContextChange(*c)
		p.ContextFrom, p.ContextTo = prevID, id // what it was computed from (rationale 4-8)
		payload, err := towire.JSON(p)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO events (agent, turn, source, at, type, payload) VALUES (?, ?, 'derived', ?, ?, ?)`,
			string(e.Agent), string(e.Turn), e.At.UTC().UnixNano(), domain.DerivedContextChange, payload); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET context_event = ? WHERE id = ?`, id, string(t.Session))
	return err
}

// EventFilter: the zero value lets every record through.
type EventFilter struct {
	Turn   domain.TurnID // "" = any
	Agents *AgentSet     // nil = any; else its agents' records only, up to its AsOf
	Types  []string      // empty = all
}

// AgentSet is a set of agents together with the newest record id when the
// set was read, both in one transaction (Store.AgentSet). A read filtered by
// it looks at no record above that id. An agent that joins the set later (a
// child made after) has its agent_created above it, so its records come on
// a later read, with a set read then, and are never stepped over: a cursor
// that moved past a record the set filtered out would never see it again.
// Only the store makes one, so no set comes without its id.
type AgentSet struct {
	ids  []domain.AgentID
	asOf int64
}

// IDs are the agents of the set, a copy: the set itself does not change.
func (a *AgentSet) IDs() []domain.AgentID { return slices.Clone(a.ids) }

// AsOf is the newest record id when the set was read: a read filtered by
// it has looked at everything there was once it gets here.
func (a *AgentSet) AsOf() int64 { return a.asOf }

// One EventsAfter reads at most this much, so that it holds the store's
// only connection, and memory, for a bounded time: a page ends before the
// record that would bring its payloads over pageBytes (a larger record is a
// page alone, the next time), and a read by type or by agent, which no index
// serves, looks at no more than scanSpan ids. Variables so tests can shorten
// them.
var (
	pageBytes       = 1 << 20
	scanSpan  int64 = 4096
)

// EventsAfter returns up to limit records with an id above afterID that pass
// f, in id order, and next, the id to read after the next time: the last one
// returned when the page is full (limit records, or pageBytes), else the
// highest id it looked at (never below afterID). So a reader whose filter
// lets little through does not scan the same rows again, and comes back for
// more when next moved.
//
// Resuming by id loses nothing: SQLite has one writer at a time from its
// first write to its commit, and ids only grow, so no record becomes visible
// with an id below one already committed. next is read before the records,
// and the records are read up to it: a commit in between waits for the next
// call.
func (s *Store) EventsAfter(ctx context.Context, afterID int64, f EventFilter, limit int) ([]domain.Event, int64, error) {
	var hi int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM events`).Scan(&hi); err != nil {
		return nil, 0, err
	}
	if f.Agents != nil {
		hi = min(hi, f.Agents.asOf)
	}
	if (len(f.Types) > 0 || f.Agents != nil) && hi-afterID > scanSpan {
		hi = afterID + scanSpan
	}
	out, full, err := s.page(ctx, afterID, hi, f, limit, "")
	if err != nil {
		return nil, 0, err
	}
	next := max(afterID, hi)
	if full {
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

// EventsBefore is EventsAfter the other way (Shared agent-update-cli
// rationale 4-8, E1b): up to limit records with an id below beforeID (0:
// from the newest) that pass f, highest id first, with the same bounds, and
// next, the id to read below the next time: the last one returned when the
// page is full, else the lowest id it looked at. next is never below 1, as
// 0 would mean "from the newest" again; at 1 there is nothing left below.
// Records committed after the read began have higher ids and never come
// this way.
func (s *Store) EventsBefore(ctx context.Context, beforeID int64, f EventFilter, limit int) ([]domain.Event, int64, error) {
	var hi int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM events`).Scan(&hi); err != nil {
		return nil, 0, err
	}
	if f.Agents != nil {
		hi = min(hi, f.Agents.asOf)
	}
	if beforeID > 0 {
		hi = min(hi, beforeID-1)
	}
	lo := int64(1)
	if (len(f.Types) > 0 || f.Agents != nil) && hi-lo+1 > scanSpan {
		lo = hi - scanSpan + 1
	}
	out, full, err := s.page(ctx, lo-1, hi, f, limit, " DESC")
	if err != nil {
		return nil, 0, err
	}
	next := lo
	if full {
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

// page reads the records in (above, hi] that pass f, in id order (order "" or
// " DESC"), up to limit records or pageBytes of payloads: a page ends before
// the record that would bring it over (a larger record is a page alone).
// full: it ended for limit or size, not for want of records.
func (s *Store) page(ctx context.Context, above, hi int64, f EventFilter, limit int, order string) (out []domain.Event, full bool, err error) {
	q, args := eventsIn(above, hi, f, limit, order)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var size int
	for !full && rows.Next() {
		var (
			e                           domain.Event
			agent, turn, source, podRun string
			at                          int64
			payload                     []byte
		)
		if err := rows.Scan(&e.ID, &agent, &turn, &source, &podRun, &e.Seq, &at, &e.Type, &payload); err != nil {
			return nil, false, err
		}
		e.Agent, e.Turn, e.Source, e.PodRun = domain.AgentID(agent), domain.TurnID(turn), domain.EventSource(source), domain.PodRunID(podRun)
		e.At, e.Payload = time.Unix(0, at).UTC(), payload
		if len(out) > 0 && size+len(payload) > pageBytes {
			full = true // e is the first of the next page
			break
		}
		out = append(out, e)
		size += len(payload)
		full = len(out) == limit || size >= pageBytes // a record that fills the page ends it: the next is not read
	}
	return out, full, rows.Err()
}

// eventsIn is page's read: the records in (above, hi] that pass f, in id
// order (order "" or " DESC"), at most limit.
func eventsIn(above, hi int64, f EventFilter, limit int, order string) (string, []any) {
	q := `SELECT id, agent, turn, source, COALESCE(pod_run, ''), COALESCE(seq, 0), at, type, payload
	FROM events WHERE id > ? AND id <= ?`
	args := []any{above, hi}
	if f.Turn != "" {
		q += ` AND turn = ? AND turn <> ''` // the partial index events_turn
		args = append(args, string(f.Turn))
	}
	if f.Agents != nil {
		// One bound value however many agents a subtree holds: SQLite caps
		// the number of bound values in one statement.
		ids, _ := towire.JSON(f.Agents.ids)
		q += ` AND agent IN (SELECT value FROM json_each(?))`
		args = append(args, string(ids))
	}
	if len(f.Types) > 0 {
		q += ` AND type IN (?` + strings.Repeat(`, ?`, len(f.Types)-1) + `)`
		for _, t := range f.Types {
			args = append(args, t)
		}
	}
	return q + ` ORDER BY id` + order + ` LIMIT ?`, append(args, limit)
}

// LastEventID is the newest record id, 0 for none: where a Follow without
// Last-Event-ID starts.
func (s *Store) LastEventID(ctx context.Context) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM events`).Scan(&id)
	return id, err
}
