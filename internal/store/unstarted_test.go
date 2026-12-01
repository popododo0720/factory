package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

// unstartedOf: the table, as Schedule's snapshot gives it.
func unstartedOf(t *testing.T, s *Store, now time.Time) map[domain.AgentID]domain.Unstarted {
	t.Helper()
	var out map[domain.AgentID]domain.Unstarted
	if _, err := s.Schedule(ctx, now, func(sn domain.Snapshot) domain.Plan {
		if sn.Managed {
			t.Error("the store's snapshot says Managed: only the loop with a cluster does")
		}
		out = sn.Unstarted
		return domain.Plan{}
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// derived: the same, counted from the pod runs themselves: for each agent,
// its ended runs from the newest back (in the order they were made) until
// one that connected.
func derived(t *testing.T, s *Store) map[domain.AgentID]domain.Unstarted {
	t.Helper()
	rows, err := s.db.Query(`SELECT agent, ended_at, connected_at FROM pod_runs ORDER BY rowid DESC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[domain.AgentID]domain.Unstarted{}
	closed := map[string]bool{}
	for rows.Next() {
		var agent string
		var ended, connected sql.NullInt64
		if err := rows.Scan(&agent, &ended, &connected); err != nil {
			t.Fatal(err)
		}
		if closed[agent] {
			continue
		}
		if connected.Valid {
			closed[agent] = true
			continue
		}
		if !ended.Valid {
			continue
		}
		u := out[domain.AgentID(agent)]
		if u.N == 0 {
			u.LastEnd = time.Unix(0, ended.Int64).UTC()
		}
		u.N++
		out[domain.AgentID(agent)] = u
	}
	return out
}

// Whatever is done to pod runs, in whatever order, the count the schedule
// reads is the one the runs themselves give: every step of 300 random
// histories of starts, replacements, connections and ends (also of ended
// and unknown runs, and the same end twice).
func TestUnstartedIsWhatTheRunsSay(t *testing.T) {
	for seed := range uint64(300) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel() // each on a database of its own: the commits' fsyncs, not the checks, take the time
			history(t, seed)
		})
	}
}

// history: one of TestUnstartedIsWhatTheRunsSay's histories.
func history(t *testing.T, seed uint64) {
	s := newStore(t)
	agents := []domain.AgentID{"ag_1", "ag_2", "ag_3"}
	for _, a := range agents {
		ag := agent(a)
		ag.Name = string(a)
		if err := createAgent(s, ag, created); err != nil {
			t.Fatal(err)
		}
	}
	r := rand.New(rand.NewPCG(seed, 1))
	now := t0
	var runs []domain.PodRunID
	pick := func() domain.PodRunID {
		if len(runs) == 0 || r.IntN(10) == 0 {
			return "pr_none"
		}
		return runs[r.IntN(len(runs))]
	}
	var did []string
	for step := range 60 {
		now = now.Add(time.Duration(r.IntN(3)) * time.Second) // the clock may stand still
		a := agents[r.IntN(len(agents))]
		switch r.IntN(5) {
		case 0, 1:
			run := domain.PodRunID(fmt.Sprintf("pr_%d_%d", seed, step))
			hash := make([]byte, HashLen)
			copy(hash, run)
			var err error
			if r.IntN(3) == 0 {
				_, err = s.ReplacePodRun(ctx, a, run, hash, now, json.RawMessage(`{}`), "replaced")
			} else {
				err = s.StartPodRun(ctx, a, run, hash, now, json.RawMessage(`{}`))
			}
			if err == nil {
				runs = append(runs, run)
			} else if !errors.Is(err, ErrRunLive) {
				t.Fatal(err)
			}
			did = append(did, fmt.Sprintf("start %s %s: %v", a, run, err))
		case 2:
			run := pick()
			err := s.RunConnected(ctx, run, now)
			if err != nil && !errors.Is(err, ErrRunEnded) && !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			did = append(did, fmt.Sprintf("connect %s: %v", run, err))
		default:
			run := pick()
			for range 1 + r.IntN(2) { // sometimes twice
				if err := s.EndPodRun(ctx, run, now, json.RawMessage(`{}`)); err != nil && !errors.Is(err, ErrNotFound) {
					t.Fatal(err)
				}
			}
			did = append(did, fmt.Sprintf("end %s", run))
		}
		got, want := unstartedOf(t, s, now), derived(t, s)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("seed %d step %d:\n%s\nunstarted %v\nthe runs say %v", seed, step, strings.Join(did, "\n"), got, want)
		}
	}
}

// The end of an ended run counts nothing and moves no time, and neither
// does the connection of an ended run.
func TestAnEndCountsOnce(t *testing.T) {
	s := newStore(t)
	if err := createAgent(s, agent("ag_1"), created); err != nil {
		t.Fatal(err)
	}
	hash := make([]byte, HashLen)
	if err := s.StartPodRun(ctx, "ag_1", "pr_1", hash, t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	end := t0.Add(time.Second)
	for i := range 5 {
		if err := s.EndPodRun(ctx, "pr_1", end.Add(time.Duration(i)*time.Hour), json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RunConnected(ctx, "pr_1", end); !errors.Is(err, ErrRunEnded) {
		t.Fatalf("RunConnected of an ended run: %v", err)
	}
	if got, want := unstartedOf(t, s, end)["ag_1"], (domain.Unstarted{N: 1, LastEnd: end}); got != want {
		t.Errorf("unstarted %+v, want %+v", got, want)
	}
}

// sqlUnit is a piece of the package's source that SQL is read from as a
// whole: a function or method (its body, with every string in it), one
// declared constant or variable, or one element of migrations.
type sqlUnit struct {
	owner string // "endRun", "Store.RunConnected", "var q", "migrations[8]"
	words map[string]bool
	// firsts: the first SQL word of each string; semicolon: a string has
	// one; execs: the unit calls a method named Exec or ExecContext.
	firsts    []string
	semicolon bool
	execs     bool
}

// sqlUnits: the units of files and the SQL words (lower case; spaces, line
// breaks, quotes and brackets do not matter) of all the strings in each.
// A unit is read whole, not string by string: the name of a table in one
// string and the verb in another are one statement once concatenated
// (review #107 r1, r2).
func sqlUnits(files []*ast.File) []sqlUnit {
	word := regexp.MustCompile(`[a-z_][a-z0-9_]*`)
	read := func(owner string, n ast.Node) sqlUnit {
		u := sqlUnit{owner: owner, words: map[string]bool{}}
		ast.Inspect(n, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Exec" || sel.Sel.Name == "ExecContext") {
					u.execs = true
				}
			}
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				text, err := strconv.Unquote(lit.Value)
				if err != nil {
					text = lit.Value
				}
				ws := word.FindAllString(strings.ToLower(text), -1)
				for _, w := range ws {
					u.words[w] = true
				}
				if len(ws) > 0 {
					u.firsts = append(u.firsts, ws[0])
				}
				u.semicolon = u.semicolon || strings.Contains(text, ";")
			}
			return true
		})
		return u
	}
	var out []sqlUnit
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				out = append(out, read(funcOwner(d), d))
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					v, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for k, name := range v.Names {
						if k >= len(v.Values) {
							continue
						}
						owner := d.Tok.String() + " " + name.Name
						if c, ok := v.Values[k].(*ast.CompositeLit); ok && d.Tok == token.VAR && name.Name == "migrations" {
							for e, el := range c.Elts {
								out = append(out, read(fmt.Sprintf("migrations[%d]", e), el))
							}
							continue
						}
						out = append(out, read(owner, v.Values[k]))
					}
				}
			}
		}
	}
	return out
}

// funcOwner: "endRun", or "Store.RunConnected" for a method.
func funcOwner(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	typ := fn.Recv.List[0].Type
	if s, ok := typ.(*ast.StarExpr); ok {
		typ = s.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return "?." + fn.Name.Name
}

// historyRule: what in units breaks module-map rule 11. The start history
// (unstarted, connected_at) is written by endRun and Store.RunConnected,
// read by snapshot, which has no writing verb at all, and made by the
// migrations' schema: an element that names it has no writing verb. No
// other unit names it.
func historyRule(units []sqlUnit) []string {
	writing := []string{"insert", "update", "delete", "replace"}
	var out []string
	wrote := map[string]bool{}
	for _, u := range units {
		names := u.words["unstarted"] || u.words["connected_at"]
		writes := slices.ContainsFunc(writing, func(w string) bool { return u.words[w] })
		switch {
		case u.owner == "endRun" || u.owner == "Store.RunConnected":
			wrote[u.owner] = names && writes
		case u.owner == "snapshot":
			// Read only, by what is there, not by what is not (review
			// #107 r3: an ALTER TABLE had none of the writing verbs): no
			// Exec, every string a single SELECT.
			if writes || u.execs || u.semicolon || slices.ContainsFunc(u.firsts, func(w string) bool { return w != "select" }) {
				out = append(out, fmt.Sprintf("snapshot runs more than SELECTs (first words %v, Exec %v, ';' %v, a writing verb %v): it reads the start history and changes nothing (stage 3 module-map rule 11)", u.firsts, u.execs, u.semicolon, writes))
			}
		case strings.HasPrefix(u.owner, "migrations["):
			if names && writes {
				out = append(out, fmt.Sprintf("%s names the start history and writes rows: a migration only makes its schema (stage 3 module-map rule 11)", u.owner))
			}
		case names:
			out = append(out, fmt.Sprintf("%s names unstarted or connected_at in its SQL: only endRun and Store.RunConnected write the start history, snapshot reads it (stage 3 module-map rule 11)", u.owner))
		}
	}
	if !wrote["endRun"] || !wrote["Store.RunConnected"] {
		out = append(out, fmt.Sprintf("endRun writes the history: %v, Store.RunConnected: %v; want both", wrote["endRun"], wrote["Store.RunConnected"]))
	}
	return out
}

func parseGo(t *testing.T, fset *token.FileSet, name string, src any) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Only endRun and RunConnected write what counts failed starts (stage 3
// module-map rule 11): the package's source.
func TestOnlyTwoFunctionsWriteStartHistory(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, n := range names {
		if !strings.HasSuffix(n, "_test.go") {
			files = append(files, parseGo(t, fset, n, nil))
		}
	}
	for _, p := range historyRule(sqlUnits(files)) {
		t.Error(p)
	}
}

// The rule catches a writer however its SQL is spelled (review #107 r1: a
// line break after UPDATE, connected_at as the second SET item).
func TestTheStartHistoryRuleCatches(t *testing.T) {
	const good = "package store\n\n" +
		"func endRun() { exec(`UPDATE pod_runs SET ended_at = ? WHERE id = ? AND ended_at IS NULL RETURNING connected_at`); exec(`INSERT INTO unstarted (agent) VALUES (?)`) }\n\n" +
		"type Store struct{}\n\n" +
		"func (s *Store) RunConnected() { exec(`UPDATE pod_runs SET connected_at = ?`); exec(`DELETE FROM unstarted WHERE agent = ?`) }\n\n" +
		"func snapshot() { exec(`SELECT agent, n, last_end FROM unstarted`) }\n\n" +
		"var migrations = []string{`CREATE TABLE turns (id TEXT); UPDATE turns SET id = id`, `CREATE TABLE unstarted (agent TEXT)`}\n\n" +
		"func exec(string, ...any) {}\n"
	for _, c := range []struct{ name, add, want string }{
		{"as it is", "", ""},
		{"UPDATE on a line of its own", "func f() { exec(`UPDATE\n\t\tunstarted SET n = n + 1`) }", "f names"},
		{"connected_at as the second SET item", "func g() { exec(`UPDATE pod_runs SET ended_at = ?, connected_at = 42 WHERE id = ?`) }", "g names"},
		{"quoted and in another case", "func h() { exec(`delete from \"Unstarted\"`) }", "h names"},
		{"in a piece of a concatenation", "func k() { exec(\"UPDATE pod_runs SET ended_at = ?, \" + \"connected_at = ?\") }", "k names"},
		{"as a Sprintf argument", "func m() { exec(fmt.Sprintf(\"DELETE FROM %s\", \"unstarted\")) }", "m names"},
		{"a constant outside functions", "const forget = `DELETE FROM unstarted`", "const forget names"},
		{"a variable declared with migrations", "var (\n\tforget = `DELETE FROM unstarted`\n\tmigrations2 = 1\n)", "var forget names"},
		{"a RunConnected of another type", "type T struct{}\n\nfunc (T) RunConnected() { exec(`DELETE FROM unstarted`) }", "T.RunConnected names"},
		{"another list of SQL", "var more = []string{`INSERT INTO unstarted VALUES (1)`}", "var more names"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fset := token.NewFileSet()
			files := []*ast.File{parseGo(t, fset, "a.go", good)}
			if c.add != "" {
				files = append(files, parseGo(t, fset, "b.go", "package store\n\n"+c.add+"\n"))
			}
			got := historyRule(sqlUnits(files))
			if c.want == "" {
				if len(got) != 0 {
					t.Errorf("the good source breaks the rule: %q", got)
				}
				return
			}
			if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Errorf("got %q, want one with %q", got, c.want)
			}
		})
	}
	// Changes to the good source itself: a write in snapshot, also split
	// in two strings (review #107 r2), and a migration that writes rows.
	for _, c := range []struct{ name, from, to, want string }{
		{"snapshot writes", "SELECT agent, n, last_end FROM unstarted", "DELETE FROM unstarted", "snapshot runs more than SELECTs"},
		{"snapshot writes in two strings", "exec(`SELECT agent, n, last_end FROM unstarted`)", "exec(`SELECT agent, n, last_end FROM unstarted`); exec(\"DELETE \" + \"FROM unstarted\")", "snapshot runs more than SELECTs"},
		{"snapshot alters the table", "exec(`SELECT agent, n, last_end FROM unstarted`)", "exec(`SELECT agent, n, last_end FROM unstarted`); exec(`ALTER TABLE unstarted RENAME TO old_start_history`)", "snapshot runs more than SELECTs"},
		{"snapshot drops it after a SELECT", "SELECT agent, n, last_end FROM unstarted", "SELECT 1; DROP TABLE unstarted", "snapshot runs more than SELECTs"},
		{"snapshot calls Exec", "exec(`SELECT agent, n, last_end FROM unstarted`)", "exec(`SELECT agent, n, last_end FROM unstarted`); tx.ExecContext(nil, `SELECT 1`)", "snapshot runs more than SELECTs"},
		{"a migration writes the history", "`CREATE TABLE unstarted (agent TEXT)`", "`CREATE TABLE unstarted (agent TEXT); INSERT INTO unstarted VALUES (1)`", "migrations[1] names the start history and writes rows"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(good, c.from) {
				t.Fatalf("%q is not in the good source", c.from)
			}
			fset := token.NewFileSet()
			f := parseGo(t, fset, "a.go", strings.Replace(good, c.from, c.to, 1))
			got := historyRule(sqlUnits([]*ast.File{f}))
			if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Errorf("got %q, want one with %q", got, c.want)
			}
		})
	}
}

// endRun counts only what its own UPDATE ended: called (in its caller's
// transaction) on a run that has ended it fails and counts nothing, and a
// run whose runner connected ends uncounted (rationale 12-4: the count
// rides on the statement that ends the row).
func TestEndRunCountsOnlyWhatItEnds(t *testing.T) {
	s := newStore(t)
	if err := createAgent(s, agent("ag_1"), created); err != nil {
		t.Fatal(err)
	}
	hash := func(run string) []byte {
		h := make([]byte, HashLen)
		copy(h, run)
		return h
	}
	if err := s.StartPodRun(ctx, "ag_1", "pr_1", hash("pr_1"), t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	end := t0.Add(time.Second)
	if err := s.EndPodRun(ctx, "pr_1", end, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = endRun(ctx, tx, "ag_1", "pr_1", end.Add(time.Hour), json.RawMessage(`{}`), "again")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("endRun of an ended run: %v, want sql.ErrNoRows", err)
	}
	var n int
	var last int64
	if err := tx.QueryRowContext(ctx, `SELECT n, last_end FROM unstarted WHERE agent = 'ag_1'`).Scan(&n, &last); err != nil || n != 1 || last != nanos(end) {
		t.Errorf("in endRun's transaction: n %d, last_end %d (%v); want 1, %d", n, last, err, nanos(end))
	}
	tx.Rollback()

	if err := s.StartPodRun(ctx, "ag_1", "pr_2", hash("pr_2"), end, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.RunConnected(ctx, "pr_2", end); err != nil {
		t.Fatal(err)
	}
	if err := s.EndPodRun(ctx, "pr_2", end.Add(time.Minute), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got := unstartedOf(t, s, end); len(got) != 0 {
		t.Errorf("unstarted %v after a run that connected ended, want none", got)
	}
}

// A database of version 8 (before the start history) migrates to 9: its
// runs, ended and live, have no connection recorded and its agents no
// failed start; from then on the live run's end is counted and its
// connection recorded as on a new database. The ends before the migration
// are not counted (pr_1): the count starts with it, so it is not what
// derived reads from all the runs.
func TestStartHistoryMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(strings.Join(migrations[:8], "\n") + `
		PRAGMA user_version = 8;
		INSERT INTO agents (id, name, harness, model, instructions, lifetime, pod_mode, secret_refs, login_group, spawn_disposable, spawn_standing, created_at)
			VALUES ('ag_1', 'lead', 'pi', 'm', '', 'standing', 'always', '[]', '', 'no', 'no', 1),
			       ('ag_2', 'bot', 'pi', 'm', '', 'standing', 'on_demand', '[]', '', 'no', 'no', 1);
		INSERT INTO pod_runs (id, agent, token_hash, started_at, ended_at) VALUES ('pr_1', 'ag_1', randomblob(32), 1, 2);
		INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('pr_2', 'ag_1', randomblob(32), 3);
		INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES ('pr_3', 'ag_2', randomblob(32), 3);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v := userVersion(t, path); v != 9 || len(migrations) != 9 {
		t.Fatalf("version %d of %d migrations, want 9", v, len(migrations))
	}
	var (
		agent          string
		started, ended int64
	)
	if err := s.db.QueryRow(`SELECT agent, started_at, ended_at FROM pod_runs WHERE id = 'pr_1'`).Scan(&agent, &started, &ended); err != nil || agent != "ag_1" || started != 1 || ended != 2 {
		t.Errorf("the ended pr_1 after the migration: %s %d %d (%v), want ag_1 1 2", agent, started, ended, err)
	}
	var connected int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pod_runs WHERE connected_at IS NOT NULL`).Scan(&connected); err != nil || connected != 0 {
		t.Errorf("%d runs with a connection after the migration (%v), want 0", connected, err)
	}
	if got := unstartedOf(t, s, t0); len(got) != 0 {
		t.Errorf("unstarted %v after the migration, want none", got)
	}
	end := t0.Add(time.Minute)
	if err := s.RunConnected(ctx, "pr_3", end); err != nil {
		t.Fatal(err)
	}
	for _, run := range []domain.PodRunID{"pr_2", "pr_3"} {
		if err := s.EndPodRun(ctx, run, end, json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := unstartedOf(t, s, end), map[domain.AgentID]domain.Unstarted{"ag_1": {N: 1, LastEnd: end}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("unstarted %v, want %v", got, want)
	}
}
