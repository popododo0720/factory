package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/towire"
)

const eventsFTSSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS events_fts USING fts5(
	type,
	agent,
	turn,
	body,
	tokenize = 'unicode61'
);
INSERT INTO events_fts (rowid, type, agent, turn, body)
SELECT id, type, agent, turn, CAST(payload AS TEXT) FROM events;
CREATE TRIGGER IF NOT EXISTS events_fts_ai AFTER INSERT ON events BEGIN
	INSERT INTO events_fts (rowid, type, agent, turn, body)
	VALUES (NEW.id, NEW.type, NEW.agent, NEW.turn, CAST(NEW.payload AS TEXT));
END;
`

const (
	defaultSearchLimit = 50
	maxSearchLimit     = 200
	maxSessionEvents   = 2000
)

type SearchQuery struct {
	Query  string
	Agents *AgentSet
	Types  []string
	Limit  int
}

type SearchHit struct {
	Event   domain.Event
	Snippet string
}

var ErrInvalidSearchQuery = errors.New("store: search query is empty")

func buildFTS5Query(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ErrInvalidSearchQuery
	}
	var tokens []string
	var buf strings.Builder
	inQuote := false
	flush := func() {
		tok := strings.TrimSpace(buf.String())
		buf.Reset()
		if tok == "" {
			return
		}
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		tokens = append(tokens, `"`+escaped+`"`)
	}
	for _, r := range s {
		switch {
		case r == '"':
			if inQuote {
				flush()
				inQuote = false
			} else {
				flush()
				inQuote = true
			}
		case !inQuote && unicode.IsSpace(r):
			flush()
		default:
			buf.WriteRune(r)
		}
	}
	flush()
	if len(tokens) == 0 {
		return "", ErrInvalidSearchQuery
	}
	return strings.Join(tokens, " AND "), nil
}

func (s *Store) SearchEvents(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	matchExpr, err := buildFTS5Query(q.Query)
	if err != nil {
		return nil, err
	}
	if q.Agents != nil && len(q.Agents.ids) == 0 {
		return []SearchHit{}, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	} else if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	sqlQuery := `SELECT e.id, e.agent, e.turn, e.source, COALESCE(e.pod_run, ''), COALESCE(e.seq, 0), e.at, e.type, e.payload, snippet(events_fts, 3, '<<', '>>', '...', 24)
	FROM events_fts
	JOIN events e ON e.id = events_fts.rowid
	WHERE events_fts MATCH ?`
	args := []any{matchExpr}

	if q.Agents != nil {
		ids, _ := towire.JSON(q.Agents.ids)
		sqlQuery += ` AND e.id <= ? AND e.agent IN (SELECT value FROM json_each(?))`
		args = append(args, q.Agents.asOf, string(ids))
	}
	if len(q.Types) > 0 {
		sqlQuery += ` AND e.type IN (?` + strings.Repeat(`, ?`, len(q.Types)-1) + `)`
		for _, t := range q.Types {
			args = append(args, t)
		}
	}
	sqlQuery += ` ORDER BY bm25(events_fts), e.id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("store: search events: %w", err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var (
			e                                    domain.Event
			agent, turn, source, podRun, snippet string
			at                                   int64
			payload                              []byte
		)
		if err := rows.Scan(&e.ID, &agent, &turn, &source, &podRun, &e.Seq, &at, &e.Type, &payload, &snippet); err != nil {
			return nil, err
		}
		e.Agent, e.Turn, e.Source, e.PodRun = domain.AgentID(agent), domain.TurnID(turn), domain.EventSource(source), domain.PodRunID(podRun)
		e.At, e.Payload = time.Unix(0, at).UTC(), payload
		hits = append(hits, SearchHit{Event: e, Snippet: snippet})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if hits == nil {
		hits = []SearchHit{}
	}
	return hits, nil
}

func (s *Store) SessionEvents(ctx context.Context, agent domain.AgentID, session domain.SessionID) (domain.SessionID, []domain.Event, error) {
	if _, err := s.Agent(ctx, agent); err != nil {
		return "", nil, err
	}
	targetSession := session
	if targetSession == "" {
		var sid string
		err := s.db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE agent = ? ORDER BY created_at DESC, id DESC LIMIT 1`, string(agent)).Scan(&sid)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		targetSession = domain.SessionID(sid)
	} else {
		var exists int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ? AND agent = ?`, string(targetSession), string(agent)).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, ErrNotFound
		}
		if err != nil {
			return "", nil, err
		}
	}

	rows, err := s.db.QueryContext(ctx, `SELECT e.id, e.agent, e.turn, e.source, COALESCE(e.pod_run, ''), COALESCE(e.seq, 0), e.at, e.type, e.payload
	FROM events e
	JOIN turns t ON t.id = e.turn
	WHERE t.agent = ? AND t.session = ?
	ORDER BY e.id ASC
	LIMIT ?`, string(agent), string(targetSession), maxSessionEvents)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()

	var evs []domain.Event
	for rows.Next() {
		var (
			e                        domain.Event
			ag, turn, source, podRun string
			at                       int64
			payload                  []byte
		)
		if err := rows.Scan(&e.ID, &ag, &turn, &source, &podRun, &e.Seq, &at, &e.Type, &payload); err != nil {
			return "", nil, err
		}
		e.Agent, e.Turn, e.Source, e.PodRun = domain.AgentID(ag), domain.TurnID(turn), domain.EventSource(source), domain.PodRunID(podRun)
		e.At, e.Payload = time.Unix(0, at).UTC(), payload
		evs = append(evs, e)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	return targetSession, evs, nil
}
