package store

import (
	"context"

	"github.com/popododo0720/factory/internal/domain"
)

// blobsSchema, migration 6: which agent has uploaded which blob. The bytes
// are in the server's blob directory (internal/blobfile), named by sha256; a
// row is what will let a device read a blob through that agent. The file is
// kept before the row, so a row always has its file.
const blobsSchema = `
CREATE TABLE blobs (
	agent      TEXT    NOT NULL REFERENCES agents (id),
	-- length and GLOB stop at a NUL, so a NUL is refused first. (Not the
	-- byte length: that is 128 in a UTF-16 database.)
	sha256     TEXT    NOT NULL CHECK (instr(sha256, char(0)) = 0 AND length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
	bytes      INTEGER NOT NULL CHECK (bytes >= 0),
	pod_run    TEXT    NOT NULL REFERENCES pod_runs (id), -- the first upload's
	created_at INTEGER NOT NULL,
	PRIMARY KEY (agent, sha256)
) STRICT, WITHOUT ROWID;`

// AddBlob records that the agent's pod run uploaded the blob sha256 of
// bytes bytes, whose file is already kept. created is false when the agent
// had it already; the first row stays. A run that is over, or not the
// agent's, is ErrRunEnded and adds nothing: like its records, an ended run's
// uploads are sealed.
func (s *Store) AddBlob(ctx context.Context, agent domain.AgentID, run domain.PodRunID, sha256 string, bytes int64) (created bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil) // immediate: the write lock is held from here
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := s.clock()
	if !storable(now) {
		return false, errTime
	}
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pod_runs WHERE id = ? AND agent = ? AND ended_at IS NULL`,
		string(run), string(agent)).Scan(&live); err != nil {
		return false, err
	}
	if live == 0 {
		return false, ErrRunEnded
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO blobs (agent, sha256, bytes, pod_run, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (agent, sha256) DO NOTHING`, string(agent), sha256, bytes, string(run), nanos(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil // nothing written: no commit, no AfterCommit
	}
	return true, s.commit(tx)
}
