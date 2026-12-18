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

const loginsSchema = `
CREATE TABLE IF NOT EXISTS logins (
	id                TEXT    PRIMARY KEY CHECK (id <> ''),
	harness           TEXT    NOT NULL CHECK (harness <> ''),
	grp               TEXT    NOT NULL CHECK (grp <> ''),
	state             TEXT    NOT NULL CHECK (state IN ('ready', 'needs_human', 'cooling')),
	state_until       INTEGER,
	state_why         TEXT,
	credential        BLOB,
	valid_until       INTEGER,
	keeper_token_hash BLOB    UNIQUE CHECK (keeper_token_hash IS NULL OR length(keeper_token_hash) = 32),
	created_at        INTEGER NOT NULL,
	deleted_at        INTEGER,
	CHECK (CASE state
		WHEN 'ready'       THEN valid_until IS NOT NULL AND credential IS NOT NULL AND state_until IS NULL AND state_why IS NULL
		WHEN 'cooling'     THEN state_until IS NOT NULL AND state_why IS NULL
		ELSE                    state_until IS NULL AND credential IS NULL AND valid_until IS NULL END)
) STRICT;
CREATE INDEX IF NOT EXISTS logins_live ON logins (harness, grp, created_at, id) WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS pod_run_logins (
	pod_run      TEXT    PRIMARY KEY REFERENCES pod_runs (id),
	login        TEXT    NOT NULL REFERENCES logins (id),
	delivered_at INTEGER NOT NULL
) STRICT;
`

const qLiveLogins = `SELECT id, harness, grp, state, state_until, state_why, valid_until, created_at FROM logins WHERE deleted_at IS NULL ORDER BY created_at, id`

var ErrExpiredCredential = errors.New("store: credential valid_until is not in the future")

type LoginRecord struct {
	Login     domain.Login
	CreatedAt time.Time
}

func (s *Store) CreateLogin(ctx context.Context, now time.Time, l domain.Login, payload json.RawMessage) (LoginRecord, error) {
	if !storable(now) {
		return LoginRecord{}, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LoginRecord{}, err
	}
	defer tx.Rollback()
	l.State = domain.ApplyKeeperNeedsLogin("needs login")
	if _, err := tx.ExecContext(ctx, `INSERT INTO logins (id, harness, grp, state, state_why, created_at)
		VALUES (?, ?, ?, 'needs_human', 'needs login', ?)`,
		string(l.ID), string(l.Harness), l.Group, nanos(now)); err != nil {
		return LoginRecord{}, err
	}
	if err := insertServerRecord(ctx, tx, "", domain.ServerLoginAdded, now, payload); err != nil {
		return LoginRecord{}, err
	}
	if err := s.commit(tx); err != nil {
		return LoginRecord{}, err
	}
	return LoginRecord{Login: l, CreatedAt: now.UTC()}, nil
}

func (s *Store) Login(ctx context.Context, id domain.LoginID) (LoginRecord, error) {
	rec, err := scanLogin(s.db.QueryRowContext(ctx,
		`SELECT id, harness, grp, state, state_until, state_why, valid_until, created_at FROM logins WHERE id = ? AND deleted_at IS NULL`,
		string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return LoginRecord{}, ErrNotFound
	}
	return rec, err
}

func (s *Store) Logins(ctx context.Context) ([]LoginRecord, error) {
	rows, err := s.db.QueryContext(ctx, qLiveLogins)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LoginRecord
	for rows.Next() {
		rec, err := scanLogin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteLogin(ctx context.Context, now time.Time, id domain.LoginID, payload json.RawMessage) error {
	if !storable(now) {
		return errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE logins SET deleted_at = ?, state = 'needs_human', state_until = NULL, state_why = 'deleted', credential = NULL, valid_until = NULL, keeper_token_hash = NULL
		WHERE id = ? AND deleted_at IS NULL`, nanos(now), string(id))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if err := insertServerRecord(ctx, tx, "", domain.ServerLoginDeleted, now, payload); err != nil {
		return err
	}
	return s.commit(tx)
}

func (s *Store) SetLoginCredential(ctx context.Context, now time.Time, id domain.LoginID, cred []byte, validUntil time.Time) (LoginRecord, error) {
	if !storable(now) || !storable(validUntil) {
		return LoginRecord{}, errTime
	}
	if !validUntil.After(now) {
		return LoginRecord{}, ErrExpiredCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LoginRecord{}, err
	}
	defer tx.Rollback()
	rec, err := scanLogin(tx.QueryRowContext(ctx,
		`SELECT id, harness, grp, state, state_until, state_why, valid_until, created_at FROM logins WHERE id = ? AND deleted_at IS NULL`,
		string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return LoginRecord{}, ErrNotFound
	}
	if err != nil {
		return LoginRecord{}, err
	}
	nextState, ok := domain.ApplyKeeperCredential(rec.Login.State, validUntil, now)
	if !ok {
		return LoginRecord{}, ErrExpiredCredential
	}
	rec.Login.State = nextState
	var untilCol, whyCol any
	stateName := wire.LoginReady
	if c, isCooling := nextState.(domain.LoginCooling); isCooling {
		stateName = wire.LoginCooling
		untilCol = nanos(c.Until)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE logins SET state = ?, state_until = ?, state_why = ?, credential = ?, valid_until = ? WHERE id = ?`,
		stateName, untilCol, whyCol, cred, nanos(validUntil), string(id)); err != nil {
		return LoginRecord{}, err
	}
	if err := emitLoginStateRecordTx(ctx, tx, now, rec.Login, nil, nil); err != nil {
		return LoginRecord{}, err
	}
	if err := s.commit(tx); err != nil {
		return LoginRecord{}, err
	}
	return rec, nil
}

func (s *Store) SetLoginNeedsHuman(ctx context.Context, now time.Time, id domain.LoginID, why string) (LoginRecord, error) {
	if !storable(now) {
		return LoginRecord{}, errTime
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LoginRecord{}, err
	}
	defer tx.Rollback()
	rec, err := scanLogin(tx.QueryRowContext(ctx,
		`SELECT id, harness, grp, state, state_until, state_why, valid_until, created_at FROM logins WHERE id = ? AND deleted_at IS NULL`,
		string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return LoginRecord{}, ErrNotFound
	}
	if err != nil {
		return LoginRecord{}, err
	}
	rec.Login.State = domain.ApplyKeeperNeedsLogin(why)
	st := rec.Login.State.(domain.LoginNeedsHuman)
	if _, err := tx.ExecContext(ctx, `UPDATE logins SET state = 'needs_human', state_until = NULL, state_why = ?, credential = NULL, valid_until = NULL WHERE id = ?`,
		st.Why, string(id)); err != nil {
		return LoginRecord{}, err
	}
	if err := emitLoginStateRecordTx(ctx, tx, now, rec.Login, nil, nil); err != nil {
		return LoginRecord{}, err
	}
	if err := s.commit(tx); err != nil {
		return LoginRecord{}, err
	}
	return rec, nil
}

func (s *Store) LoginCredential(ctx context.Context, id domain.LoginID) ([]byte, time.Time, error) {
	var (
		cred       []byte
		validUntil sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `SELECT credential, valid_until FROM logins WHERE id = ? AND deleted_at IS NULL`, string(id)).Scan(&cred, &validUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, ErrNotFound
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(cred) == 0 || !validUntil.Valid {
		return nil, time.Time{}, ErrNotFound
	}
	return cred, time.Unix(0, validUntil.Int64).UTC(), nil
}

func (s *Store) SetKeeperToken(ctx context.Context, id domain.LoginID, tokenHash []byte) error {
	if len(tokenHash) != 32 {
		return errors.New("store: keeper token hash must be 32 bytes")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE logins SET keeper_token_hash = ? WHERE id = ? AND deleted_at IS NULL`, tokenHash, string(id))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) LoginByKeeperTokenHash(ctx context.Context, tokenHash []byte) (domain.Login, error) {
	rec, err := scanLogin(s.db.QueryRowContext(ctx,
		`SELECT id, harness, grp, state, state_until, state_why, valid_until, created_at FROM logins WHERE keeper_token_hash = ? AND deleted_at IS NULL`,
		tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Login{}, ErrNotFound
	}
	return rec.Login, err
}

func applyLoginChangeTx(ctx context.Context, tx *sql.Tx, now time.Time, id domain.LoginID, to domain.LoginState, causeAgent *domain.AgentID, causeTurn *domain.TurnID) error {
	rec, err := scanLogin(tx.QueryRowContext(ctx,
		`SELECT id, harness, grp, state, state_until, state_why, valid_until, created_at FROM logins WHERE id = ? AND deleted_at IS NULL`,
		string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	rec.Login.State = to
	switch st := to.(type) {
	case domain.LoginReady:
		if _, err := tx.ExecContext(ctx, `UPDATE logins SET state = 'ready', state_until = NULL, state_why = NULL WHERE id = ?`, string(id)); err != nil {
			return err
		}
	case domain.LoginCooling:
		if !storable(st.Until) {
			return errTime
		}
		if _, err := tx.ExecContext(ctx, `UPDATE logins SET state = 'cooling', state_until = ?, state_why = NULL WHERE id = ?`, nanos(st.Until), string(id)); err != nil {
			return err
		}
	case domain.LoginNeedsHuman:
		if _, err := tx.ExecContext(ctx, `UPDATE logins SET state = 'needs_human', state_until = NULL, state_why = ?, credential = NULL, valid_until = NULL WHERE id = ?`, st.Why, string(id)); err != nil {
			return err
		}
	default:
		return fmt.Errorf("store: unexpected login state %T", to)
	}
	return emitLoginStateRecordTx(ctx, tx, now, rec.Login, causeAgent, causeTurn)
}

func emitLoginStateRecordTx(ctx context.Context, tx *sql.Tx, now time.Time, l domain.Login, causeAgent *domain.AgentID, causeTurn *domain.TurnID) error {
	ws, err := towire.LoginState(l.State)
	if err != nil {
		return err
	}
	var ca, ct *string
	if causeAgent != nil {
		s := string(*causeAgent)
		ca = &s
	}
	if causeTurn != nil {
		s := string(*causeTurn)
		ct = &s
	}
	payload, err := towire.JSON(wire.LoginStatePayload{
		Login:      string(l.ID),
		Harness:    string(l.Harness),
		Group:      l.Group,
		State:      ws,
		CauseAgent: ca,
		CauseTurn:  ct,
	})
	if err != nil {
		return err
	}
	return insertServerRecord(ctx, tx, "", domain.ServerLoginStateChange, now, payload)
}

func scanLogin(r scanner) (LoginRecord, error) {
	var (
		l                                   domain.Login
		id, harness, grp, state             string
		stateUntil, validUntil, createdAtNs sql.NullInt64
		stateWhy                            sql.NullString
	)
	if err := r.Scan(&id, &harness, &grp, &state, &stateUntil, &stateWhy, &validUntil, &createdAtNs); err != nil {
		return LoginRecord{}, err
	}
	l.ID = domain.LoginID(id)
	l.Harness = domain.HarnessName(harness)
	l.Group = grp
	switch state {
	case wire.LoginReady:
		if !validUntil.Valid {
			return LoginRecord{}, errors.New("store: ready login missing valid_until")
		}
		l.State = domain.LoginReady{ValidUntil: time.Unix(0, validUntil.Int64).UTC()}
	case wire.LoginCooling:
		if !stateUntil.Valid {
			return LoginRecord{}, errors.New("store: cooling login missing state_until")
		}
		l.State = domain.LoginCooling{Until: time.Unix(0, stateUntil.Int64).UTC()}
	case wire.LoginNeedsHuman:
		l.State = domain.LoginNeedsHuman{Why: stateWhy.String}
	default:
		return LoginRecord{}, fmt.Errorf("store: unknown login state %q", state)
	}
	return LoginRecord{
		Login:     l,
		CreatedAt: time.Unix(0, createdAtNs.Int64).UTC(),
	}, nil
}
