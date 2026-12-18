package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

// Agents, the runs of their pods, sessions and turns (plan A, Shared
// 2026-11-25-store-agents-turns). Closed types are spread over one column per
// field of their variants, and a CHECK keeps each kind's columns filled and
// the others NULL. A CHECK passes when its expression is NULL, so every "this
// kind needs that column" says IS NOT NULL itself. The CHECKs only keep the
// shape: rules such as "Standing <= Disposable" are DecideSpawn's alone.
//
// A pod token is stored hashed, like a device token. An agent has at most one
// live run, so at most one pod token that works.
//
// Sessions and turns have their tables here and their methods with Send:
// there is never an exported "set the state of one turn", as a turn's state
// only changes as part of a larger step (apply a plan, end a turn, delete an
// agent), each one transaction.
const agentsSchema = `
CREATE TABLE IF NOT EXISTS agents (
	id               TEXT    PRIMARY KEY CHECK (id <> ''),
	parent           TEXT    REFERENCES agents (id), -- NULL = a root
	name             TEXT    NOT NULL,
	harness          TEXT    NOT NULL CHECK (harness <> ''),
	model            TEXT    NOT NULL,
	instructions     TEXT    NOT NULL,
	lifetime         TEXT    NOT NULL CHECK (lifetime IN ('standing', 'one_task')),
	pod_mode         TEXT, -- Standing.Pod
	task             TEXT, -- OneTask.Task
	secret_refs      TEXT    NOT NULL CHECK (json_valid(secret_refs) AND json_type(secret_refs) = 'array'),
	login_group      TEXT    NOT NULL, -- '' = no login
	spawn_disposable TEXT    NOT NULL CHECK (spawn_disposable IN ('no', 'approval', 'yes')),
	spawn_standing   TEXT    NOT NULL CHECK (spawn_standing IN ('no', 'approval', 'yes')),
	created_at       INTEGER NOT NULL,
	deleted_at       INTEGER, -- the row stays: audit records keep a name
	CHECK (CASE lifetime
		WHEN 'standing' THEN pod_mode IS NOT NULL AND pod_mode IN ('always', 'on_demand') AND task IS NULL
		ELSE task IS NOT NULL AND pod_mode IS NULL END)
) STRICT;

-- A CHECK cannot hold a subquery: every element of secret_refs is a string,
-- on every write.
CREATE TRIGGER IF NOT EXISTS agents_secret_refs_insert BEFORE INSERT ON agents
	WHEN EXISTS (SELECT 1 FROM json_each(NEW.secret_refs) WHERE type <> 'text')
	BEGIN SELECT RAISE(ABORT, 'secret_refs: every element must be a string'); END;
CREATE TRIGGER IF NOT EXISTS agents_secret_refs_update BEFORE UPDATE OF secret_refs ON agents
	WHEN EXISTS (SELECT 1 FROM json_each(NEW.secret_refs) WHERE type <> 'text')
	BEGIN SELECT RAISE(ABORT, 'secret_refs: every element must be a string'); END;

CREATE TABLE IF NOT EXISTS pod_runs (
	id         TEXT    PRIMARY KEY CHECK (id <> ''),
	agent      TEXT    NOT NULL REFERENCES agents (id),
	token_hash BLOB    NOT NULL UNIQUE CHECK (length(token_hash) = 32),
	started_at INTEGER NOT NULL,
	ended_at   INTEGER
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS pod_runs_live ON pod_runs (agent) WHERE ended_at IS NULL;

CREATE TABLE IF NOT EXISTS sessions (
	id         TEXT    PRIMARY KEY CHECK (id <> ''),
	agent      TEXT    NOT NULL REFERENCES agents (id),
	title      TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE (id, agent) -- what turns points at
) STRICT;

CREATE TABLE IF NOT EXISTS turns (
	id          TEXT    PRIMARY KEY CHECK (id <> ''),
	session     TEXT    NOT NULL,
	agent       TEXT    NOT NULL,
	from_kind   TEXT    NOT NULL CHECK (from_kind IN ('user', 'agent', 'system')),
	from_id     TEXT    NOT NULL, -- device id | agent id | '' for system
	parent_turn TEXT    REFERENCES turns (id),
	send_key    TEXT    NOT NULL, -- Send's key; '' = none
	input       TEXT    NOT NULL,
	state       TEXT    NOT NULL CHECK (state IN ('queued', 'running', 'done')),
	wait_reason TEXT,    -- Queued.Reason; '' is a reason
	started_at  INTEGER, -- Running.StartedAt
	outcome     TEXT,    -- Done.*
	final_text  TEXT,
	error       TEXT,
	ended_at    INTEGER,
	created_at  INTEGER NOT NULL,
	FOREIGN KEY (session, agent) REFERENCES sessions (id, agent), -- a session of the turn's agent
	CHECK ((from_kind = 'system') = (from_id = '')),
	CHECK (parent_turn IS NULL OR from_kind = 'agent'),
	CHECK (CASE state
		WHEN 'queued' THEN wait_reason IS NOT NULL AND wait_reason IN ('', 'pod_starting', 'login_not_ready', 'capacity')
			AND started_at IS NULL AND outcome IS NULL AND final_text IS NULL AND error IS NULL AND ended_at IS NULL
		WHEN 'running' THEN started_at IS NOT NULL
			AND wait_reason IS NULL AND outcome IS NULL AND final_text IS NULL AND error IS NULL AND ended_at IS NULL
		ELSE outcome IS NOT NULL AND outcome IN ('completed', 'aborted', 'failed')
			AND final_text IS NOT NULL AND error IS NOT NULL AND ended_at IS NOT NULL
			AND wait_reason IS NULL AND started_at IS NULL END)
) STRICT;
-- "a repeat with the same key from the same caller returns the first turn"
CREATE UNIQUE INDEX IF NOT EXISTS turns_send_key ON turns (from_kind, from_id, send_key) WHERE send_key <> '';
CREATE INDEX IF NOT EXISTS turns_open ON turns (agent) WHERE state <> 'done';
`

// agentNamesSchema is migration 2. A live agent's name is unique among its
// siblings (roots are siblings of each other). The rule and its answer are
// DecideSpawn's (name_taken); this index is the second lock, for a writer
// that forgets the rule, and its violation is a store error, never turned
// into name_taken. The limits (children, depth, always-on) need counts and
// the config, and stay out of the schema.
const agentNamesSchema = `
CREATE UNIQUE INDEX agents_live_name ON agents (COALESCE(parent, ''), name) WHERE deleted_at IS NULL;
`

// turnStatesSchema is migration 3 (Shared 2026-11-25-control-loop): what the
// schema holds of "a turn's state changes only by the store's steps".
//
//   - an agent runs one turn at a time;
//   - a done turn does not change, and no turn is ever deleted;
//   - abort_at: an abort was asked for a running turn and its runner has
//     not ended it yet. Only a running turn has one.
//
// These hold for the plain INSERT and UPDATE the store writes. INSERT OR
// REPLACE and UPDATE OR REPLACE get around a unique index and the triggers;
// the store never writes them. The state columns are written by setTurnState
// alone.
const turnStatesSchema = `
CREATE UNIQUE INDEX turns_running ON turns (agent) WHERE state = 'running';
CREATE INDEX sessions_newest ON sessions (agent, created_at);
CREATE TRIGGER turns_done_final BEFORE UPDATE ON turns WHEN OLD.state = 'done'
	BEGIN SELECT RAISE(ABORT, 'a done turn does not change'); END;
CREATE TRIGGER turns_no_delete BEFORE DELETE ON turns
	BEGIN SELECT RAISE(ABORT, 'turns are never deleted'); END;
ALTER TABLE turns ADD COLUMN abort_at INTEGER CHECK (abort_at IS NULL OR state = 'running');
`

// turnStatesHint: a database from before migration 3 may hold two running
// turns of one agent (no factoryd wrote a turn then, but SQL can).
const turnStatesHint = `; an agent has two running turns. Find them with
  SELECT agent, group_concat(id) FROM turns WHERE state = 'running' GROUP BY agent HAVING COUNT(*) > 1;
end all but one (UPDATE turns SET state = 'done', started_at = NULL, outcome = 'failed', final_text = '', error = 'two running turns', ended_at = <unix ns> WHERE id = '<id>';) and start again`

// agentNamesHint: a database from before migration 2 may hold two live agents
// with one parent and one name (no factoryd wrote one, but SQL can).
const agentNamesHint = `; two live agents share a parent and a name. Find them with
  SELECT COALESCE(parent, '') AS parent, name, group_concat(id) FROM agents WHERE deleted_at IS NULL GROUP BY 1, 2 HAVING COUNT(*) > 1;
rename all but one (UPDATE agents SET name = '<new name>' WHERE id = '<id>';) and start again`

// ErrRunLive: the agent already has a live pod run; end it first.
var ErrRunLive = errors.New("store: the agent has a live pod run")

// Spawn runs one creation step in ONE write transaction (every transaction
// of this store begins immediate, so a second writer, in this process or
// another one on the same file, waits at BEGIN):
//
//  1. load the world, as much of it as the rules read: every live agent
//     with its id, parent and name only (for names, depth and children);
//     the ancestors of on that are deleted, by id and parent (depth counts
//     them); and the agent on in full, deleted or not (the parent: what a
//     child takes from it, or "parent_gone"); AlwaysOnPods = live agents that are
//     Standing{AlwaysOn}. Registered and Limits are left empty: decide fills
//     them in. The rest of an agent (instructions above all) is not read
//     under the write lock. When approvals come, Approver reads ancestors'
//     Spawn and Lifetime and this load grows to them;
//  2. call decide;
//  3. write what it decided, with the payload it returned, at now:
//     SpawnAllowed: the agent row as given (decide sets ID and CreatedAt)
//     and agent_created on the new agent. SpawnRefused: spawn_refused only,
//     on the agent on if it exists (deleted or not), else on none.
//     Anything else (SpawnNeedsApproval, a OneTask agent, nil) is an error
//     and nothing is written: approvals and one-task agents do not exist yet.
//
// on is the agent a refusal is recorded on: the parent a human named, ""
// for a root. It comes from the request, so it is used only once found.
//
// decide runs inside the transaction, which holds the store's only
// connection: it must only decide and encode, never call the store. An error
// from it aborts the step. The decision is returned as decided: a refusal is
// a result, not an error.
func (s *Store) Spawn(ctx context.Context, now time.Time, on domain.AgentID,
	decide func(domain.World) (domain.SpawnDecision, json.RawMessage, error)) (domain.SpawnDecision, error) {
	if !storable(now) {
		return nil, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	w := domain.World{Agents: map[domain.AgentID]domain.Agent{}}
	rows, err := tx.QueryContext(ctx, `SELECT id, parent, name FROM agents WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			a      domain.Agent
			parent sql.NullString
		)
		if err := rows.Scan(&a.ID, &parent, &a.Name); err != nil {
			return nil, err
		}
		if parent.Valid {
			p := domain.AgentID(parent.String)
			a.Parent = &p
		}
		w.Agents[a.ID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if on != "" {
		// The ancestors of on, deleted or not: a deleted one still counts
		// for depth. Id and parent only, deleted_at marked: names and
		// children count live agents alone.
		rows, err := tx.QueryContext(ctx, `WITH RECURSIVE up(id) AS (
				SELECT parent FROM agents WHERE id = ? AND parent IS NOT NULL
				UNION SELECT a.parent FROM agents a JOIN up ON a.id = up.id WHERE a.parent IS NOT NULL)
			SELECT a.id, a.parent, a.deleted_at FROM agents a JOIN up ON a.id = up.id WHERE a.deleted_at IS NOT NULL`, string(on))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				a       domain.Agent
				parent  sql.NullString
				deleted int64
			)
			if err := rows.Scan(&a.ID, &parent, &deleted); err != nil {
				return nil, err
			}
			if parent.Valid {
				p := domain.AgentID(parent.String)
				a.Parent = &p
			}
			at := time.Unix(0, deleted).UTC()
			a.DeletedAt = &at
			w.Agents[a.ID] = a
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
		a, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, string(on)))
		switch {
		case err == nil:
			w.Agents[a.ID] = a
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE deleted_at IS NULL AND lifetime = 'standing' AND pod_mode = 'always'`).
		Scan(&w.AlwaysOnPods); err != nil {
		return nil, err
	}
	w.Tree = domain.NewTree(w.Agents)
	d, payload, err := decide(w)
	if err != nil {
		return nil, err
	}
	switch d := d.(type) {
	case domain.SpawnAllowed:
		a := d.Resolved
		if err := insertAgent(ctx, tx, a); err != nil {
			return nil, err
		}
		if err := insertServerRecord(ctx, tx, a.ID, domain.ServerAgentCreated, now, payload); err != nil {
			return nil, err
		}
	case domain.SpawnRefused:
		if _, ok := w.Agents[on]; !ok {
			on = ""
		}
		if err := insertServerRecord(ctx, tx, on, domain.ServerSpawnRefused, now, payload); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("store: Spawn stores an allowed or a refused spawn, not %T", d)
	}
	if err := s.commit(tx); err != nil {
		return nil, err
	}
	return d, nil
}

// insertAgent writes a new Standing agent. A OneTask agent is refused: it is
// stored together with its one turn, which comes with turns.
func insertAgent(ctx context.Context, tx *sql.Tx, a domain.Agent) error {
	st, ok := a.Lifetime.(domain.Standing)
	if p, isPtr := a.Lifetime.(*domain.Standing); isPtr && p != nil {
		st, ok = *p, true
	}
	if !ok {
		return errors.New("store: only Standing agents are stored yet")
	}
	if !storable(a.CreatedAt) || a.DeletedAt != nil {
		return errors.New("store: a new agent needs a creation time and no deletion")
	}
	refs, err := towire.JSON(append([]string{}, a.Grants.SecretRefs...))
	if err != nil {
		return err
	}
	var parent any
	if a.Parent != nil {
		parent = string(*a.Parent)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agents (id, parent, name, harness, model, instructions, lifetime, pod_mode,
		secret_refs, login_group, spawn_disposable, spawn_standing, created_at) VALUES (?, ?, ?, ?, ?, ?, 'standing', ?, ?, ?, ?, ?, ?)`,
		string(a.ID), parent, a.Name, string(a.Harness), a.Model, a.Instructions, string(st.Pod),
		string(refs), a.Grants.LoginGroup, string(a.Spawn.Disposable), string(a.Spawn.Standing), nanos(a.CreatedAt))
	return err
}

func insertOneTaskAgent(ctx context.Context, tx *sql.Tx, a domain.Agent) error {
	ot, ok := a.Lifetime.(domain.OneTask)
	if p, isPtr := a.Lifetime.(*domain.OneTask); isPtr && p != nil {
		ot, ok = *p, true
	}
	if !ok {
		return errors.New("store: expected OneTask agent lifetime")
	}
	if !storable(a.CreatedAt) || a.DeletedAt != nil {
		return errors.New("store: a new agent needs a creation time and no deletion")
	}
	refs, err := towire.JSON(append([]string{}, a.Grants.SecretRefs...))
	if err != nil {
		return err
	}
	var parent any
	if a.Parent != nil {
		parent = string(*a.Parent)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agents (id, parent, name, harness, model, instructions, lifetime, task,
		secret_refs, login_group, spawn_disposable, spawn_standing, created_at) VALUES (?, ?, ?, ?, ?, ?, 'one_task', ?, ?, ?, ?, ?, ?)`,
		string(a.ID), parent, a.Name, string(a.Harness), a.Model, a.Instructions, ot.Task,
		string(refs), a.Grants.LoginGroup, string(a.Spawn.Disposable), string(a.Spawn.Standing), nanos(a.CreatedAt))
	return err
}

const agentColumns = `id, parent, name, harness, model, instructions, lifetime, pod_mode, task,
	secret_refs, login_group, spawn_disposable, spawn_standing, created_at, deleted_at`

// Agent returns one agent, a deleted one too; ErrNotFound for none.
func (s *Store) Agent(ctx context.Context, id domain.AgentID) (domain.Agent, error) {
	a, err := scanAgent(s.db.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Agent{}, ErrNotFound
	}
	return a, err
}

// AgentPage asks for one page of the live agents, oldest first (created_at,
// then id).
type AgentPage struct {
	After     domain.AgentID // "" = from the first; else after that agent, a deleted one too
	Name      string         // "" = any; else exactly that name
	SubtreeOf domain.AgentID // "" = any; else only that agent and its live descendants
	Limit     int            // the most agents in the page, 1 and up
	// Fits is asked of each agent before it is put in the page: false ends
	// the page before it, unless the page is empty (an agent alone is a
	// page). nil = every agent fits.
	Fits func(domain.Agent) bool
}

// agentPageQuery is Agents' read: by name (?), after (?, ?), limit (?).
// Migration 8's indexes serve each of its four shapes: a page reads its
// rows in order from the cursor and stops, it does not sort all live agents
// (TestAgentPagesUseAnIndex).
func agentPageQuery(byName, after bool) string {
	q := `SELECT ` + agentColumns + ` FROM agents WHERE deleted_at IS NULL`
	if byName {
		q += ` AND name = ?`
	}
	if after {
		q += ` AND (created_at, id) > (?, ?)`
	}
	return q + ` ORDER BY created_at, id LIMIT ?`
}

func agentSubtreePageQuery(byName, after bool) string {
	q := `WITH RECURSIVE sub(id) AS (SELECT ? UNION SELECT a.id FROM agents a JOIN sub ON a.parent = sub.id WHERE a.deleted_at IS NULL) ` +
		`SELECT ` + agentColumns + ` FROM agents WHERE deleted_at IS NULL AND id IN (SELECT id FROM sub)`
	if byName {
		q += ` AND name = ?`
	}
	if after {
		q += ` AND (created_at, id) > (?, ?)`
	}
	return q + ` ORDER BY created_at, id LIMIT ?`
}

// Agents returns a page of the live agents, and end: no live agent after
// the page passed p when it was read. A page goes on from After by
// (created_at, id), which a row never changes, so a reader that pages until
// end sees every agent live all along once, also when After's agent was
// deleted in between. ErrNotFound for an After that is no agent's id.
func (s *Store) Agents(ctx context.Context, p AgentPage) (page []domain.Agent, end bool, err error) {
	args := []any{}
	if p.SubtreeOf != "" {
		args = append(args, string(p.SubtreeOf))
	}
	if p.Name != "" {
		args = append(args, p.Name)
	}
	if p.After != "" {
		var at int64
		err := s.db.QueryRowContext(ctx, `SELECT created_at FROM agents WHERE id = ?`, string(p.After)).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrNotFound
		}
		if err != nil {
			return nil, false, err
		}
		args = append(args, at, string(p.After))
	}
	q := agentPageQuery(p.Name != "", p.After != "")
	if p.SubtreeOf != "" {
		q = agentSubtreePageQuery(p.Name != "", p.After != "")
	}
	rows, err := s.db.QueryContext(ctx, q, append(args, p.Limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, false, err
		}
		if len(page) == p.Limit || (p.Fits != nil && !p.Fits(a) && len(page) > 0) {
			return page, false, nil
		}
		page = append(page, a)
	}
	return page, true, rows.Err()
}

// AgentAncestry builds a domain.Tree covering the ancestor chains of ids via PK lookups.
func (s *Store) AgentAncestry(ctx context.Context, ids ...domain.AgentID) (domain.Tree, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return ancestorTree(ctx, tx, ids...)
}

func ancestorTree(ctx context.Context, tx *sql.Tx, ids ...domain.AgentID) (domain.Tree, error) {
	agents := map[domain.AgentID]domain.Agent{}
	for _, root := range ids {
		if root == "" {
			continue
		}
		rows, err := tx.QueryContext(ctx, `WITH RECURSIVE up(id) AS (
			SELECT ?
			UNION SELECT a.parent FROM agents a JOIN up ON a.id = up.id WHERE a.parent IS NOT NULL
		) SELECT a.id, a.parent FROM agents a JOIN up ON a.id = up.id`, string(root))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				a      domain.Agent
				parent sql.NullString
			)
			if err := rows.Scan(&a.ID, &parent); err != nil {
				rows.Close()
				return nil, err
			}
			if parent.Valid {
				p := domain.AgentID(parent.String)
				a.Parent = &p
			}
			agents[a.ID] = a
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return domain.NewTree(agents), nil
}

// AgentSet is root and, when below, every live agent under it, with the
// newest record id, read in ONE transaction: no agent made after that id is
// in the set, and every agent made up to it is. ErrNotFound for no such
// root; a deleted root is found.
func (s *Store) AgentSet(ctx context.Context, root domain.AgentID, below bool) (AgentSet, error) {
	// Read only: a snapshot without the write lock (_txlock=immediate would
	// take it, and wait behind another process's write).
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return AgentSet{}, err
	}
	defer tx.Rollback()
	set := AgentSet{ids: []domain.AgentID{root}}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM events`).Scan(&set.asOf); err != nil {
		return AgentSet{}, err
	}
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id = ?`, string(root)).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return AgentSet{}, ErrNotFound
	case err != nil:
		return AgentSet{}, err
	}
	if !below {
		return set, nil // a read: the deferred Rollback ends it
	}
	// Until agents can be deleted, the live agents are all there are; the
	// change that adds deleting reads the deleted ones here too.
	as, err := scanAgents(tx.QueryContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE deleted_at IS NULL`))
	if err != nil {
		return AgentSet{}, err
	}
	m := make(map[domain.AgentID]domain.Agent, len(as))
	for _, a := range as {
		m[a.ID] = a
	}
	tree := domain.NewTree(m)
	for i := 0; i < len(set.ids); i++ {
		set.ids = append(set.ids, tree.Children(set.ids[i])...)
	}
	return set, nil
}

// UpdateAgent changes an agent's model and instructions in ONE write
// transaction:
//
//  1. the agent as stored, a deleted one too; none is ErrNotFound;
//  2. change(agent) returns the model and the instructions it should have,
//     and the agent_changed payload. Its error aborts the step, nothing is
//     written, and the error is returned as it is: this is where
//     internal/api refuses, with the agent the transaction sees. A nil
//     payload means nothing changes: nothing is written and there is no
//     commit (so no AfterCommit, no wake);
//  3. UPDATE agents SET model, instructions; agent_changed on the agent, of
//     no turn, at now.
//
// It returns the agent as it is after. The callback can only name these two
// values: there is no way to move, rename or re-grant an agent through it.
//
// It writes no turn and no pod run. The loop's next pass (woken by the
// commit) reads the new values in RunningTurns and tells them with every
// "turn" from then on. A pass that read before the commit still tells the
// old ones once (control's TestChangeBetweenReadAndTell).
//
// change runs inside the transaction, which holds the store's only
// connection: it only decides and encodes, and never calls the store.
func (s *Store) UpdateAgent(ctx context.Context, now time.Time, id domain.AgentID,
	change func(a domain.Agent) (model, instructions string, agentChanged json.RawMessage, err error)) (domain.Agent, error) {
	if !storable(now) {
		return domain.Agent{}, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Agent{}, err
	}
	defer tx.Rollback()
	a, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Agent{}, ErrNotFound
	}
	if err != nil {
		return domain.Agent{}, err
	}
	model, instructions, payload, err := change(a)
	if err != nil || payload == nil {
		return a, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agents SET model = ?, instructions = ? WHERE id = ?`, model, instructions, string(id)); err != nil {
		return domain.Agent{}, err
	}
	if err := insertServerRecord(ctx, tx, id, domain.ServerAgentChanged, now, payload); err != nil {
		return domain.Agent{}, err
	}
	if err := s.commit(tx); err != nil {
		return domain.Agent{}, err
	}
	a.Model, a.Instructions = model, instructions
	return a, nil
}

func scanAgents(rows *sql.Rows, err error) ([]domain.Agent, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func scanAgent(r scanner) (domain.Agent, error) {
	var (
		a                                          domain.Agent
		parent, podMode, task                      sql.NullString
		harness, lifetime, refs, disposable, stand string
		created                                    int64
		deleted                                    sql.NullInt64
	)
	if err := r.Scan(&a.ID, &parent, &a.Name, &harness, &a.Model, &a.Instructions, &lifetime, &podMode, &task,
		&refs, &a.Grants.LoginGroup, &disposable, &stand, &created, &deleted); err != nil {
		return domain.Agent{}, err
	}
	if parent.Valid {
		p := domain.AgentID(parent.String)
		a.Parent = &p
	}
	a.Harness = domain.HarnessName(harness)
	if lifetime == "standing" {
		a.Lifetime = domain.Standing{Pod: domain.PodMode(podMode.String)}
	} else {
		a.Lifetime = domain.OneTask{Task: task.String}
	}
	if err := json.Unmarshal([]byte(refs), &a.Grants.SecretRefs); err != nil {
		return domain.Agent{}, fmt.Errorf("store: agent %s secret_refs: %w", a.ID, err)
	}
	if len(a.Grants.SecretRefs) == 0 {
		a.Grants.SecretRefs = nil
	}
	a.Spawn = domain.SpawnPolicy{Disposable: domain.Permission(disposable), Standing: domain.Permission(stand)}
	a.CreatedAt = time.Unix(0, created).UTC()
	if deleted.Valid {
		t := time.Unix(0, deleted.Int64).UTC()
		a.DeletedAt = &t
	}
	return a, nil
}

// StartPodRun stores a new run of the agent's pod, with its token hash, in one
// transaction with its pod_started record at now. ErrRunLive when the agent
// already has a live run; ErrNotFound for an unknown or deleted agent.
func (s *Store) StartPodRun(ctx context.Context, agent domain.AgentID, run domain.PodRunID, tokenHash []byte, now time.Time, payload json.RawMessage) error {
	_, err := s.startPodRun(ctx, agent, run, tokenHash, now, payload, "")
	return err
}

// ReplacePodRun is StartPodRun for `factoryd pod-run`: the agent's live run,
// if any, ends first (pod_stopped with reason, its Running turn with it, as
// EndPodRun does), in the same transaction. If the new run cannot be stored,
// the old one lives on. It returns the run it ended, "" for none.
func (s *Store) ReplacePodRun(ctx context.Context, agent domain.AgentID, run domain.PodRunID, tokenHash []byte, now time.Time, payload json.RawMessage, reason string) (domain.PodRunID, error) {
	if reason == "" {
		return "", errors.New("store: no reason")
	}
	return s.startPodRun(ctx, agent, run, tokenHash, now, payload, reason)
}

// startPodRun: replace "" refuses when a run is live; else it ends that run
// with that reason.
func (s *Store) startPodRun(ctx context.Context, agent domain.AgentID, run domain.PodRunID, tokenHash []byte, now time.Time, payload json.RawMessage, replace string) (domain.PodRunID, error) {
	var old domain.PodRunID
	if len(tokenHash) != HashLen {
		return "", fmt.Errorf("store: token hash has %d bytes, want %d", len(tokenHash), HashLen)
	}
	if !storable(now) {
		return "", errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var deleted sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT deleted_at FROM agents WHERE id = ?`, string(agent)).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && deleted.Valid {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	var live string
	err = tx.QueryRowContext(ctx, `SELECT id FROM pod_runs WHERE agent = ? AND ended_at IS NULL`, string(agent)).Scan(&live)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", err
	case replace == "":
		return "", ErrRunLive
	default:
		old = domain.PodRunID(live)
		stopped, err := towire.JSON(wire.PodStoppedPayload{PodRun: live, Reason: replace})
		if err != nil {
			return "", err
		}
		if err := endRun(ctx, tx, agent, old, now, stopped, "the pod stopped during the turn"); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES (?, ?, ?, ?)`,
		string(run), string(agent), tokenHash, nanos(now)); err != nil {
		return "", err
	}
	if err := insertServerRecord(ctx, tx, agent, domain.ServerPodStarted, now, payload); err != nil {
		return "", err
	}
	return old, s.commit(tx)
}

// EndPodRun ends a run at now, in one transaction with its pod_stopped
// record; its token stops working. ErrNotFound for an unknown run. Ending an
// ended run changes nothing and writes no record.
//
// The agent's Running turn ends with it (Shared 2026-11-25-control-loop: a
// Running turn ends by its runner's turn_end or by the end of its pod run):
// Done{Aborted} when an abort was asked for, else Done{Failed, "the pod
// stopped during the turn"}. The run's records stop at once (ErrRunEnded),
// so none of that turn comes after its end.
func (s *Store) EndPodRun(ctx context.Context, run domain.PodRunID, now time.Time, payload json.RawMessage) error {
	return s.endPodRun(ctx, run, "", now, payload)
}

// EndAbortedPodRun is EndPodRun for the abort deadline: it ends the run only
// while turn is its agent's Running turn and an abort of it was asked for,
// checked in the same transaction. Otherwise (the turn has ended, say by a
// turn_end that came first) it changes nothing and writes nothing.
func (s *Store) EndAbortedPodRun(ctx context.Context, run domain.PodRunID, turn domain.TurnID, now time.Time, payload json.RawMessage) error {
	if turn == "" {
		return errors.New("store: no turn")
	}
	return s.endPodRun(ctx, run, turn, now, payload)
}

// endPodRun: turn "" ends the run whatever it runs.
func (s *Store) endPodRun(ctx context.Context, run domain.PodRunID, turn domain.TurnID, now time.Time, payload json.RawMessage) error {
	if !storable(now) {
		return errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var (
		agent string
		ended sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `SELECT agent, ended_at FROM pod_runs WHERE id = ?`, string(run)).Scan(&agent, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || ended.Valid {
		return err
	}
	if turn != "" {
		t, abort, err := runningTurn(ctx, tx, domain.AgentID(agent))
		if err != nil || t == nil || t.ID != turn || !abort {
			return err
		}
	}
	if err := endRun(ctx, tx, domain.AgentID(agent), run, now, payload, "the pod stopped during the turn"); err != nil {
		return err
	}
	return s.commit(tx)
}

// endRun ends a live pod run in the caller's transaction: ended_at, the
// pod_stopped record (payload), and the agent's Running turn, if any:
// Done{Aborted} when an abort was asked for, else Done{Failed, why}.
//
// It is also the one place an agent's failed starts are counted
// (domain.Unstarted): the statement that ends the row says whether its
// runner ever connected, and a row ends once. So an end is counted once,
// when it commits, at the time it commits.
func endRun(ctx context.Context, tx *sql.Tx, agent domain.AgentID, run domain.PodRunID, now time.Time, payload json.RawMessage, why string) error {
	var connected sql.NullInt64
	if err := tx.QueryRowContext(ctx, `UPDATE pod_runs SET ended_at = ? WHERE id = ? AND ended_at IS NULL RETURNING connected_at`,
		nanos(now), string(run)).Scan(&connected); err != nil {
		return err // sql.ErrNoRows: the caller did not hold a live run
	}
	if !connected.Valid {
		if _, err := tx.ExecContext(ctx, `INSERT INTO unstarted (agent, n, last_end) VALUES (?, 1, ?)
			ON CONFLICT (agent) DO UPDATE SET n = n + 1, last_end = excluded.last_end`, string(agent), nanos(now)); err != nil {
			return err
		}
	}
	if err := insertServerRecord(ctx, tx, agent, domain.ServerPodStopped, now, payload); err != nil {
		return err
	}
	t, abort, err := runningTurn(ctx, tx, agent)
	if err != nil || t == nil {
		return err
	}
	end := now // never before its start, whatever the clock says
	if r, ok := t.State.(domain.Running); ok && end.Before(r.StartedAt) {
		end = r.StartedAt
	}
	to := domain.Done{Outcome: domain.Failed, Error: why, EndedAt: end}
	if abort {
		to = domain.Done{Outcome: domain.Aborted, EndedAt: end}
	}
	return setTurnState(ctx, tx, *t, to, now)
}

// RunConnected: the runner of run is connected, at now. The first time, the
// run is marked and its agent's failed starts are forgotten
// (domain.Unstarted), in one transaction; after that it writes nothing.
// ErrRunEnded for a run that has ended, ErrNotFound for none: a connection
// of an ended run proves nothing, whoever still lists it.
func (s *Store) RunConnected(ctx context.Context, run domain.PodRunID, now time.Time) error {
	if !storable(now) {
		return errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var (
		agent            string
		ended, connected sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `SELECT agent, ended_at, connected_at FROM pod_runs WHERE id = ?`, string(run)).Scan(&agent, &ended, &connected)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case ended.Valid:
		return ErrRunEnded
	case connected.Valid:
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pod_runs SET connected_at = ? WHERE id = ?`, nanos(now), string(run)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM unstarted WHERE agent = ?`, agent); err != nil {
		return err
	}
	return s.commit(tx)
}

// PodRunByTokenHash finds the live run of a live agent that a pod token
// belongs to. ErrNotFound for an unknown token, an ended run or a deleted
// agent; the three are not told apart.
func (s *Store) PodRunByTokenHash(ctx context.Context, tokenHash []byte) (domain.AgentID, domain.PodRunID, error) {
	var agent, run string
	err := s.db.QueryRowContext(ctx, `SELECT r.agent, r.id FROM pod_runs r JOIN agents a ON a.id = r.agent
		WHERE r.token_hash = ? AND r.ended_at IS NULL AND a.deleted_at IS NULL`, tokenHash).Scan(&agent, &run)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	return domain.AgentID(agent), domain.PodRunID(run), nil
}
