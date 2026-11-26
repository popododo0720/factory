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

// Paired devices and one-time pairing codes (rationale 4-7). Only hashes of
// device tokens and codes are stored. Hashing is the caller's job
// (internal/api): the schema can only check that a value is a 32-byte BLOB,
// which a raw code or token of another length or type is not, but it cannot
// tell a digest from 32 raw bytes. The rules (who may issue a code, ten
// minutes, locking after wrong codes) are internal/api's too. This file keeps
// the state and writes each change with its server record in one
// transaction. The store decides that record's type, source, time and scope
// (no agent, no turn); the caller gives only the payload, which is a wire
// type internal/api owns.
const devicesSchema = `
CREATE TABLE IF NOT EXISTS devices (
	id         TEXT    PRIMARY KEY CHECK (id <> ''),
	name       TEXT    NOT NULL,
	token_hash BLOB    NOT NULL UNIQUE CHECK (length(token_hash) = 32),
	created_at INTEGER NOT NULL, -- unix nanoseconds, UTC
	last_seen  INTEGER NOT NULL,
	revoked_at INTEGER
) STRICT;
CREATE TABLE IF NOT EXISTS pairing_codes (
	code_hash  BLOB    PRIMARY KEY CHECK (length(code_hash) = 32),
	expires_at INTEGER NOT NULL,
	issued_by  TEXT -- the device that asked for it; NULL for a 'factoryd pair' code
) STRICT;
`

// HashLen is the length of a token or code hash.
const HashLen = 32

var (
	// ErrNotFound: no such device.
	ErrNotFound = errors.New("store: not found")
	// ErrCodeInvalid: the pairing code is unknown, expired or already used.
	// The three are not told apart.
	ErrCodeInvalid = errors.New("store: pairing code invalid")
)

// AddPairingCode stores a new code, valid until expiresAt. issuedBy is the
// device that asked for it, "" for a code from `factoryd pair`. Expired codes
// are removed on the way.
func (s *Store) AddPairingCode(ctx context.Context, codeHash []byte, expiresAt time.Time, issuedBy domain.DeviceID, now time.Time) error {
	if len(codeHash) != HashLen {
		return fmt.Errorf("store: code hash has %d bytes, want %d", len(codeHash), HashLen)
	}
	if !storable(expiresAt) || !storable(now) {
		return errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM pairing_codes WHERE expires_at <= ?`, nanos(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pairing_codes (code_hash, expires_at, issued_by) VALUES (?, ?, ?)`,
		codeHash, nanos(expiresAt), nullable(string(issuedBy))); err != nil {
		return err
	}
	return s.commit(tx)
}

// PairDevice uses up a pairing code and adds the device with its token hash,
// in one transaction with its device_paired record at now. The code must be
// stored and not expired at now; else the error is ErrCodeInvalid and nothing
// changes, except that an expired code is removed. dev.ID must be new;
// dev.LastSeen is set to dev.CreatedAt.
//
// payload builds the record's payload from the device that issued the code
// ("" for `factoryd pair`). It runs inside the write transaction, which holds
// the store's only connection: it must only encode, never call the store,
// and return a JSON object. An error or anything but an object aborts the
// pairing; a nil payload is refused before the transaction.
func (s *Store) PairDevice(ctx context.Context, codeHash []byte, now time.Time, dev domain.Device, tokenHash []byte,
	payload func(issuedBy domain.DeviceID) (json.RawMessage, error)) error {
	if len(codeHash) != HashLen || len(tokenHash) != HashLen {
		return fmt.Errorf("store: hashes must have %d bytes", HashLen)
	}
	if payload == nil {
		return errors.New("store: no payload func")
	}
	if !storable(dev.CreatedAt) || !storable(now) {
		return errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var (
		expires  int64
		issuedBy sql.NullString
	)
	err = tx.QueryRowContext(ctx, `DELETE FROM pairing_codes WHERE code_hash = ? RETURNING expires_at, issued_by`, codeHash).Scan(&expires, &issuedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCodeInvalid
	}
	if err != nil {
		return err
	}
	if expires <= nanos(now) {
		// Used up even though expired: commit the delete, then refuse.
		if err := s.commit(tx); err != nil {
			return err
		}
		return ErrCodeInvalid
	}
	p, err := payload(domain.DeviceID(issuedBy.String))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices (id, name, token_hash, created_at, last_seen) VALUES (?, ?, ?, ?, ?)`,
		string(dev.ID), dev.Name, tokenHash, nanos(dev.CreatedAt), nanos(dev.CreatedAt)); err != nil {
		return err
	}
	if err := insertServerRecord(ctx, tx, "", domain.ServerDevicePaired, now, p); err != nil {
		return err
	}
	return s.commit(tx)
}

// DeviceByTokenHash returns the device a token belongs to, revoked or not;
// ErrNotFound when none does. The caller refuses a revoked one.
func (s *Store) DeviceByTokenHash(ctx context.Context, tokenHash []byte) (domain.Device, error) {
	return scanDevice(s.db.QueryRowContext(ctx,
		`SELECT id, name, created_at, last_seen, revoked_at FROM devices WHERE token_hash = ?`, tokenHash))
}

// TouchDevice records that the device was just used.
func (s *Store) TouchDevice(ctx context.Context, id domain.DeviceID, now time.Time) error {
	if !storable(now) {
		return errTime
	}
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET last_seen = ? WHERE id = ? AND last_seen < ?`, nanos(now), string(id), nanos(now))
	return err
}

// ListDevices returns every device, revoked ones too, oldest first.
func (s *Store) ListDevices(ctx context.Context) ([]domain.Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, created_at, last_seen, revoked_at FROM devices ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RevokeDevice marks the device revoked at now, in one transaction with its
// device_revoked record at now, whose payload (a JSON object) the caller
// gives. ErrNotFound
// for an unknown device. Revoking a revoked device changes nothing and writes
// no record.
func (s *Store) RevokeDevice(ctx context.Context, id domain.DeviceID, now time.Time, payload json.RawMessage) error {
	if !storable(now) {
		return errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var revoked sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT revoked_at FROM devices WHERE id = ?`, string(id)).Scan(&revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || revoked.Valid {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE devices SET revoked_at = ? WHERE id = ?`, nanos(now), string(id)); err != nil {
		return err
	}
	if err := insertServerRecord(ctx, tx, "", domain.ServerDeviceRevoked, now, payload); err != nil {
		return err
	}
	return s.commit(tx)
}

// insertServerRecord writes one server record (SourceServer) of no turn;
// see insertRecord.
func insertServerRecord(ctx context.Context, tx *sql.Tx, agent domain.AgentID, typ string, at time.Time, payload json.RawMessage) error {
	return insertRecord(ctx, tx, agent, "", typ, at, payload)
}

// insertRecord writes one server record (SourceServer) of type typ at at,
// inside tx; agent is "" for a record of no agent, turn "" for one of no
// turn. Server records are never deduplicated. The payload must be a JSON
// object; its fields are internal/api's or towire's.
func insertRecord(ctx context.Context, tx *sql.Tx, agent domain.AgentID, turn domain.TurnID, typ string, at time.Time, payload json.RawMessage) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return fmt.Errorf("store: %s payload is not a JSON object", typ)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO events (agent, turn, source, at, type, payload) VALUES (?, ?, 'server', ?, ?, ?)`,
		string(agent), string(turn), nanos(at), typ, []byte(payload))
	return err
}

type scanner interface{ Scan(dest ...any) error }

func scanDevice(r scanner) (domain.Device, error) {
	var (
		d                 domain.Device
		id                string
		created, lastSeen int64
		revoked           sql.NullInt64
	)
	if err := r.Scan(&id, &d.Name, &created, &lastSeen, &revoked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Device{}, ErrNotFound
		}
		return domain.Device{}, err
	}
	d.ID, d.CreatedAt, d.LastSeen = domain.DeviceID(id), time.Unix(0, created).UTC(), time.Unix(0, lastSeen).UTC()
	if revoked.Valid {
		t := time.Unix(0, revoked.Int64).UTC()
		d.RevokedAt = &t
	}
	return d, nil
}

func nanos(t time.Time) int64 { return t.UTC().UnixNano() }

var errTime = errors.New("store: times must be set and within 1678-2262")

// storable: set, and int64 unix nanoseconds hold it exactly.
func storable(t time.Time) bool { return !t.IsZero() && time.Unix(0, t.UnixNano()).Equal(t) }

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
