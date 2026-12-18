package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Who may write what (stage 3 module-map rule 11), asked of the two that
// know. SQLite says what a statement writes when it compiles it (the
// authorizer: the table, and for an UPDATE the column, whatever the text of
// the statement looks like and wherever its pieces came from). The Go
// runtime says which function handed it that statement (the one that called
// Exec or Query). Every connection the test binary opens has the authorizer,
// so every statement the tests run is asked. Nothing here reads SQL or
// source, and nothing is decided by a file name or by a part of a function's
// name: a function is a writer when it IS one of the functions below.
//
// A statement nobody runs writes nothing and is not asked.

// writers: for each thing that is kept, the functions that may write it.
// pod_runs and unstarted are kept whole: every way to write them is a line.
var writers = map[string][]any{
	"pod_runs: a row is made":                            {(*Store).startPodRun},
	"pod_runs.ended_at":                                  {endRun},
	"pod_runs.connected_at":                              {(*Store).RunConnected},
	"pod_runs: another column, or a row is deleted":      {},
	"unstarted: a row is made or changed":                {endRun},
	"unstarted: a row is deleted":                        {(*Store).RunConnected},
	"the schema or the connection (not rows of a table)": {migrateOne, checkVersion, setWAL},
}

// kept: what the action writes, as a key of writers; "" for what anyone may
// do. What anyone may do is named here; an action that is not named is "the
// schema or the connection", so a kind of statement this list does not know
// is refused outside the migrations, not let through. The engine gives the
// table and the column as they were declared, and SQLite's names differ
// only in ASCII letters' case: a table made as "POD_RUNS" is pod_runs
// (review #123 r1).
func kept(action sqlite.AuthorizerActionCode, table, column string) string {
	table, column = asciiLower(table), asciiLower(column)
	switch action {
	case sqlite.AuthSelect, sqlite.AuthRead, sqlite.AuthFunction, sqlite.AuthRecursive, sqlite.AuthTransaction:
		return ""
	case sqlite.AuthPragma:
		// SQLite FTS5 virtual table operations check read-only PRAGMA data_version internally.
		if table == "data_version" && column == "" {
			return ""
		}
	case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
		switch {
		case strings.HasPrefix(table, "sqlite_"):
		case table == "pod_runs" && action == sqlite.AuthInsert:
			return "pod_runs: a row is made"
		case table == "pod_runs" && action == sqlite.AuthUpdate && column == "ended_at":
			return "pod_runs.ended_at"
		case table == "pod_runs" && action == sqlite.AuthUpdate && column == "connected_at":
			return "pod_runs.connected_at"
		case table == "pod_runs":
			// Also any other column: with OR REPLACE such an UPDATE deletes
			// the rows it collides with, and the engine does not say so.
			return "pod_runs: another column, or a row is deleted"
		case table == "unstarted" && action == sqlite.AuthDelete:
			return "unstarted: a row is deleted"
		case table == "unstarted":
			return "unstarted: a row is made or changed"
		default:
			return ""
		}
	}
	return "the schema or the connection (not rows of a table)"
}

// asciiLower: SQLite's case folding of names (sqlite3StrICmp), A-Z only.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

func nameOf(f any) string { return runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name() }

func names(fs ...any) map[string]bool {
	m := map[string]bool{}
	for _, f := range fs {
		m[nameOf(f)] = true
	}
	return m
}

// oneShot: the calls of database/sql that compile a statement and run it
// before they return. What is kept is written by a statement its writer
// hands straight to one of these. A statement compiled to be run later
// (Prepare, Tx.Stmt, Conn.Raw) is run by whoever holds it, and SQLite asks
// only when it compiles: so it is nobody's, and refused.
var oneShot = names(
	(*sql.DB).Exec, (*sql.DB).ExecContext, (*sql.DB).Query, (*sql.DB).QueryContext, (*sql.DB).QueryRow, (*sql.DB).QueryRowContext,
	(*sql.Tx).Exec, (*sql.Tx).ExecContext, (*sql.Tx).Query, (*sql.Tx).QueryContext, (*sql.Tx).QueryRow, (*sql.Tx).QueryRowContext,
	(*sql.Conn).ExecContext, (*sql.Conn).QueryContext, (*sql.Conn).QueryRowContext,
)

// byHand: the tests' own statements that write what is kept (they build old
// databases, add triggers, read PRAGMAs, make runs without a token). A test
// says so by going through one of these two; a statement straight from a
// test function is refused like anyone's. Code that is not a test cannot
// call them: they are not in its build.
var byHand = names(execByHand, queryRowByHand)

type execQuerier interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

func execByHand(db execQuerier, q string, args ...any) (sql.Result, error) {
	return db.Exec(q, args...)
}
func queryRowByHand(db execQuerier, q string, args ...any) *sql.Row { return db.QueryRow(q, args...) }

// plumbing: the driver and database/sql, between SQLite and the function
// that handed the statement over.
func plumbing(function string) bool {
	return strings.HasPrefix(function, "database/sql.") || strings.HasPrefix(function, "modernc.org/")
}

// asker: the function that handed over the statement SQLite is compiling
// (the first one on the stack, outward from authorize, that is not the
// driver or database/sql), and the function it called. The driver is Go all
// the way down and database/sql compiles on the goroutine that called it,
// so that function is on this stack.
func asker() (who, through string) {
	pcs := make([]uintptr, 512)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)]) // not Callers, asker, authorize
	for {
		f, more := frames.Next()
		if !plumbing(f.Function) {
			return f.Function, through
		}
		if !more {
			return "", through
		}
		through = f.Function
	}
}

// may: who handed the statement straight to a call that runs it, and is a
// writer of what, or one of the tests' two.
func may(what, who, through string) bool {
	return oneShot[through] && (byHand[who] || slices.ContainsFunc(writers[what], func(f any) bool { return nameOf(f) == who }))
}

// A refused statement ends the test process at once, with the reason and
// exit status 1: nothing the code does next (drop the error, recover, exit
// with 0) can hide it. It is also written to the file named in the
// environment, which a child process inherits: TestMain's crash child opens
// a store too, and the parent would not see how it died.
const (
	ruleBroken  = "FAIL: module-map rule 11 (who writes the start history, who changes the schema): "
	refusalsEnv = "STORE_TEST_REFUSALS"
)

var (
	refusing     sync.Mutex
	refusalsMade string // the file, in the process that made it
)

func init() {
	sqlite.RegisterConnectionHook(func(c sqlite.ExecQuerierContext, _ string) error {
		a, ok := c.(sqlite.AuthorizerRegisterer)
		if !ok {
			return errors.New("store tests: this SQLite driver has no authorizer")
		}
		return a.RegisterAuthorizer(authorize)
	})
}

func authorize(action sqlite.AuthorizerActionCode, a1, a2, _, trigger string) sqlite.AuthorizerReturnCode {
	what := kept(action, a1, a2)
	if what == "" {
		return sqlite.AuthorizerOK
	}
	who, through := asker()
	if may(what, who, through) {
		return sqlite.AuthorizerOK
	}
	if who == nameOf(stray) {
		return sqlite.AuthorizerDeny // TestOnlyTwoFunctionsWriteStartHistory's own
	}
	say := fmt.Sprintf("%s wrote %s (action %d %q %q)", who, what, action, a1, a2)
	if trigger != "" {
		say += " through " + trigger
	}
	if !oneShot[through] {
		say += ", and not straight through Exec or Query of database/sql but through " + through
	}
	refusing.Lock()
	fmt.Fprintln(os.Stderr, ruleBroken+say)
	if refusalsMade != "" {
		os.Remove(refusalsMade) // this exit says it; nobody reads the file
	} else if f, err := os.OpenFile(os.Getenv(refusalsEnv), os.O_APPEND|os.O_WRONLY, 0); err == nil {
		fmt.Fprintln(f, say)
		f.Close()
	}
	os.Exit(1)
	return sqlite.AuthorizerDeny
}

// writersKept runs the tests (TestMain: os.Exit(writersKept(m))) and fails
// the run when a child process was refused.
func writersKept(m *testing.M) int {
	f, err := os.CreateTemp("", "store-refusals-")
	if err != nil {
		panic(err)
	}
	f.Close()
	defer os.Remove(f.Name())
	refusalsMade = f.Name()
	os.Setenv(refusalsEnv, f.Name())
	code := m.Run()
	if said, err := os.ReadFile(f.Name()); err != nil || len(said) != 0 {
		fmt.Fprintf(os.Stderr, "%sin a child process (%v):\n%s", ruleBroken, err, said)
		return max(code, 1)
	}
	return code
}

// stray stands for a function that is none of the writers. authorize
// refuses it like any other and does not count it against the run.
func stray(db *sql.DB, q string) error {
	_, err := db.Exec(q)
	return err
}

// The guard is on and refuses: without this, a driver that stopped calling
// the hook would pass everything. What it catches in the real files is the
// mutation list of the PR (each run on the package as it is, one change).
func TestOnlyTwoFunctionsWriteStartHistory(t *testing.T) {
	s := newStore(t)
	for _, q := range []string{
		`DELETE FROM unstarted`,
		`INSERT INTO unstarted (agent, n, last_end) VALUES ('a', 1, 1)`,
		`UPDATE pod_runs SET connected_at = 1`,
		"update \"POD_RUNS\"\nset ended_at = ended_at, [Connected_At] = 2",
		`REPLACE INTO unstarted VALUES ('a', 1, 1)`,
		`UPDATE pod_runs SET (ended_at, connected_at) = (1, 2)`,
		`INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('r', 'a', x'00', 1) ON CONFLICT DO UPDATE SET connected_at = 3`,
		`REPLACE INTO pod_runs SELECT * FROM pod_runs`,
		`DELETE FROM pod_runs`,
		`UPDATE pod_runs SET ended_at = ended_at`,
		`UPDATE OR REPLACE pod_runs SET token_hash = x'00'`,
		`WITH gone AS (SELECT agent FROM unstarted) DELETE FROM unstarted WHERE agent IN gone`,
		`ALTER TABLE pod_runs DROP COLUMN connected_at`,
		`VACUUM INTO 'x'`,
		`DROP TABLE unstarted`,
		`CREATE TRIGGER sneak AFTER INSERT ON turns BEGIN DELETE FROM unstarted; END`,
		`ATTACH ':memory:' AS other`,
		`ALTER TABLE unstarted RENAME TO x`,
		`PRAGMA writable_schema = 1`,
	} {
		var refused *sqlite.Error
		if err := stray(s.db, q); !errors.As(err, &refused) || refused.Code() != sqlite3.SQLITE_AUTH {
			t.Errorf("%s from a function that is not a writer: %v, want it refused", q, err)
		}
	}
	if err := stray(s.db, `UPDATE agents SET name = name`); err != nil {
		t.Errorf("a write of another table: %v", err)
	}
	// The engine names a table and a column as they were declared, not as
	// the statement spells them (review #123 r1): the same tables declared
	// in capitals, written in small letters and in their own spelling.
	other, err := sql.Open("sqlite", "file:"+t.TempDir()+"/declared.db")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for _, q := range []string{
		`CREATE TABLE "POD_RUNS" (ID TEXT, ENDED_AT INTEGER, Connected_At INTEGER, TOKEN_HASH BLOB)`,
		`CREATE TABLE UnStarted (AGENT TEXT, N INTEGER)`,
	} {
		if _, err := execByHand(other, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`UPDATE pod_runs SET connected_at = 1`,
		`UPDATE POD_RUNS SET ENDED_AT = 1`,
		`UPDATE pod_runs SET token_hash = x'00'`,
		`INSERT INTO pod_runs (id) VALUES ('r')`,
		`DELETE FROM "unstarted"`,
		`INSERT INTO UNSTARTED VALUES ('a', 1)`,
	} {
		var refused *sqlite.Error
		if err := stray(other, q); !errors.As(err, &refused) || refused.Code() != sqlite3.SQLITE_AUTH {
			t.Errorf("%s, the tables declared in capitals, from a function that is not a writer: %v, want it refused", q, err)
		}
	}
	for _, c := range []struct{ table, column, want string }{
		{"POD_RUNS", "Connected_At", "pod_runs.connected_at"},
		{"Pod_Runs", "ENDED_AT", "pod_runs.ended_at"},
		{"UNSTARTED", "N", "unstarted: a row is made or changed"},
		{"SQLITE_MASTER", "", "the schema or the connection (not rows of a table)"},
		{"pod_run\u017f", "", ""}, // only A-Z fold, as in SQLite: another table
	} {
		if got := kept(sqlite.AuthUpdate, c.table, c.column); got != c.want {
			t.Errorf("kept(UPDATE, %q, %q) = %q, want %q", c.table, c.column, got, c.want)
		}
	}
	// Each writer, its own thing, through a call that runs it; nothing else.
	exec, connected := nameOf((*sql.Tx).ExecContext), "pod_runs.connected_at"
	runConnected := nameOf((*Store).RunConnected)
	for _, c := range []struct {
		what, who, through string
		want               bool
	}{
		{connected, runConnected, exec, true},
		{connected, nameOf(endRun), exec, false},
		{connected, runConnected, nameOf((*sql.DB).Prepare), false},
		{connected, runConnected, nameOf((*sql.Conn).Raw), false},
		{connected, runConnected + ".func1", exec, false},
		{connected, nameOf(execByHand), exec, true},
		{connected, nameOf(TestOnlyTwoFunctionsWriteStartHistory), exec, false},
		{"pod_runs: another column, or a row is deleted", runConnected, exec, false},
	} {
		if may(c.what, c.who, c.through) != c.want {
			t.Errorf("may(%q, %s, %s) is not %t", c.what, c.who, c.through, c.want)
		}
	}
}
