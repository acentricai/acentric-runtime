package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

// --- Session logs ---

func (s *Store) ReadSessionLog(ctx context.Context, actorID, stream string) ([]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT entry FROM actor_session_logs WHERE actor_id = ? AND stream = ? ORDER BY seq ASC`,
		actorID, stream,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var entry string
		if err := rows.Scan(&entry); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(entry))
	}
	return out, rows.Err()
}

func (s *Store) AppendSessionLog(ctx context.Context, actorID, stream string, entries []json.RawMessage) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if s.dialect == DialectPostgres {
		var locked int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM actors WHERE id = ? FOR UPDATE`, actorID).Scan(&locked); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return kit.ErrNotFound
			}
			return err
		}
	}
	var last int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM actor_session_logs WHERE actor_id = ? AND stream = ?`,
		actorID, stream,
	).Scan(&last); err != nil {
		return err
	}
	if err := insertSessionEntries(ctx, tx, actorID, stream, last, entries); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ReplaceSessionLog(ctx context.Context, actorID, stream string, entries []json.RawMessage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM actor_session_logs WHERE actor_id = ? AND stream = ?`, actorID, stream,
	); err != nil {
		return err
	}
	if err := insertSessionEntries(ctx, tx, actorID, stream, 0, entries); err != nil {
		return err
	}
	return tx.Commit()
}

func insertSessionEntries(ctx context.Context, tx *txExecer, actorID, stream string, after int64, entries []json.RawMessage) error {
	for i, entry := range entries {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_session_logs (actor_id, stream, seq, entry) VALUES (?, ?, ?, ?)`,
			actorID, stream, after+int64(i)+1, string(entry),
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SessionLogStreams(ctx context.Context, actorID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT stream FROM actor_session_logs WHERE actor_id = ? ORDER BY stream ASC`, actorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var stream string
		if err := rows.Scan(&stream); err != nil {
			return nil, err
		}
		out = append(out, stream)
	}
	return out, rows.Err()
}

func (s *Store) ClearSessionLog(ctx context.Context, actorID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM actor_session_logs WHERE actor_id = ?`, actorID)
	return err
}
