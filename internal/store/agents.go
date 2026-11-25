package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/popododo0720/factory/internal/domain"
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

// ErrRunLive: the agent already has a live pod run; end it first.
var ErrRunLive = errors.New("store: the agent has a live pod run")

// CreateAgent stores a Standing agent with its agent_created record (agent =
// a.ID, at = a.CreatedAt), whose payload the caller gives. It is the storing
// step of Spawn and holds no rule: DecideSpawn ran before. A OneTask agent is
// refused: it must be stored together with its one turn, as Schedule deletes
// a OneTask agent without an open turn, and that method comes with Spawn.
func (s *Store) CreateAgent(ctx context.Context, a domain.Agent, payload json.RawMessage) error {
	st, ok := a.Lifetime.(domain.Standing)
	if p, isPtr := a.Lifetime.(*domain.Standing); isPtr && p != nil {
		st, ok = *p, true
	}
	if !ok {
		return errors.New("store: CreateAgent stores Standing agents only")
	}
	if !storable(a.CreatedAt) || a.DeletedAt != nil {
		return errors.New("store: a new agent needs a creation time and no deletion")
	}
	refs, err := json.Marshal(append([]string{}, a.Grants.SecretRefs...))
	if err != nil {
		return err
	}
	var parent any
	if a.Parent != nil {
		parent = string(*a.Parent)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO agents (id, parent, name, harness, model, instructions, lifetime, pod_mode,
		secret_refs, login_group, spawn_disposable, spawn_standing, created_at) VALUES (?, ?, ?, ?, ?, ?, 'standing', ?, ?, ?, ?, ?, ?)`,
		string(a.ID), parent, a.Name, string(a.Harness), a.Model, a.Instructions, string(st.Pod),
		string(refs), a.Grants.LoginGroup, string(a.Spawn.Disposable), string(a.Spawn.Standing), nanos(a.CreatedAt)); err != nil {
		return err
	}
	if err := insertServerRecord(ctx, tx, a.ID, domain.ServerAgentCreated, a.CreatedAt, payload); err != nil {
		return err
	}
	return tx.Commit()
}

// Agent returns one agent, a deleted one too; ErrNotFound for none.
func (s *Store) Agent(ctx context.Context, id domain.AgentID) (domain.Agent, error) {
	var (
		a                                          domain.Agent
		parent, podMode, task                      sql.NullString
		harness, lifetime, refs, disposable, stand string
		created                                    int64
		deleted                                    sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `SELECT id, parent, name, harness, model, instructions, lifetime, pod_mode, task,
		secret_refs, login_group, spawn_disposable, spawn_standing, created_at, deleted_at FROM agents WHERE id = ?`, string(id)).
		Scan(&a.ID, &parent, &a.Name, &harness, &a.Model, &a.Instructions, &lifetime, &podMode, &task,
			&refs, &a.Grants.LoginGroup, &disposable, &stand, &created, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Agent{}, ErrNotFound
	}
	if err != nil {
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
		return domain.Agent{}, fmt.Errorf("store: agent %s secret_refs: %w", id, err)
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
	if len(tokenHash) != HashLen {
		return fmt.Errorf("store: token hash has %d bytes, want %d", len(tokenHash), HashLen)
	}
	if !storable(now) {
		return errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var deleted sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT deleted_at FROM agents WHERE id = ?`, string(agent)).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && deleted.Valid {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pod_runs WHERE agent = ? AND ended_at IS NULL`, string(agent)).Scan(&live); err != nil {
		return err
	}
	if live > 0 {
		return ErrRunLive
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pod_runs (id, agent, token_hash, started_at) VALUES (?, ?, ?, ?)`,
		string(run), string(agent), tokenHash, nanos(now)); err != nil {
		return err
	}
	if err := insertServerRecord(ctx, tx, agent, domain.ServerPodStarted, now, payload); err != nil {
		return err
	}
	return tx.Commit()
}

// EndPodRun ends a run at now, in one transaction with its pod_stopped
// record; its token stops working. ErrNotFound for an unknown run. Ending an
// ended run changes nothing and writes no record.
func (s *Store) EndPodRun(ctx context.Context, run domain.PodRunID, now time.Time, payload json.RawMessage) error {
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
	if _, err := tx.ExecContext(ctx, `UPDATE pod_runs SET ended_at = ? WHERE id = ?`, nanos(now), string(run)); err != nil {
		return err
	}
	if err := insertServerRecord(ctx, tx, domain.AgentID(agent), domain.ServerPodStopped, now, payload); err != nil {
		return err
	}
	return tx.Commit()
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
