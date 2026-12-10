package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/kit"
)

// --- Code scripts: what a running `code` script runs with, and its calls ([HAR-026]) ---

func (s *Store) StartCodeScript(ctx context.Context, rec engine.CodeScriptRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO code_scripts (actor_id, script_key, call_id, started_at, seed, catalog_json)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (actor_id, script_key) DO NOTHING`,
		rec.ActorID, rec.Key, rec.CallID, rec.StartedAt, int64(rec.Seed), string(rec.Catalog),
	)
	return err
}

const codeScriptColumns = `actor_id, script_key, call_id, started_at, seed, catalog_json`

func scanCodeScript(row rowScanner) (*engine.CodeScriptRecord, error) {
	var (
		rec     engine.CodeScriptRecord
		seed    int64
		catalog string
	)
	err := row.Scan(&rec.ActorID, &rec.Key, &rec.CallID, &rec.StartedAt, &seed, &catalog)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Seed = uint32(seed)
	rec.Catalog = json.RawMessage(catalog)
	return &rec, nil
}

func (s *Store) GetCodeScript(ctx context.Context, actorID, key string) (*engine.CodeScriptRecord, error) {
	return scanCodeScript(s.db.QueryRowContext(ctx,
		`SELECT `+codeScriptColumns+` FROM code_scripts WHERE actor_id = ? AND script_key = ?`, actorID, key))
}

func (s *Store) FindCodeScriptByCall(ctx context.Context, actorID, callID string) (*engine.CodeScriptRecord, error) {
	if callID == "" {
		return nil, kit.ErrNotFound
	}
	return scanCodeScript(s.db.QueryRowContext(ctx,
		`SELECT `+codeScriptColumns+` FROM code_scripts WHERE actor_id = ? AND call_id = ?`, actorID, callID))
}

func (s *Store) EndCodeScript(ctx context.Context, actorID, key string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM code_script_calls WHERE actor_id = ? AND script_key = ?`, actorID, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE code_scripts SET catalog_json = '{}' WHERE actor_id = ? AND script_key = ?`, actorID, key); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteCodeScript(ctx context.Context, actorID, key string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM code_script_calls WHERE actor_id = ? AND script_key = ?`, actorID, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM code_scripts WHERE actor_id = ? AND script_key = ?`, actorID, key); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) AddCodeCall(ctx context.Context, actorID, key string, c engine.CodeCallRecord) error {
	rs := 0
	if c.RetrySafe {
		rs = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO code_script_calls (actor_id, script_key, call_id, name, args_json, retry_safe, started_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		actorID, key, c.ID, c.Name, c.Args, rs, c.StartedAt,
	)
	return err
}

func (s *Store) FinishCodeCall(ctx context.Context, actorID, key string, id, seq int, at int64, outcome json.RawMessage) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE code_script_calls SET done_seq = ?, done_at = ?, outcome_json = ?
		 WHERE actor_id = ? AND script_key = ? AND call_id = ?`,
		seq, at, string(outcome), actorID, key, id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) ListCodeCalls(ctx context.Context, actorID, key string) ([]engine.CodeCallRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT call_id, name, args_json, retry_safe, started_at, done_seq, done_at, outcome_json
		 FROM code_script_calls WHERE actor_id = ? AND script_key = ? ORDER BY call_id ASC`,
		actorID, key,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []engine.CodeCallRecord
	for rows.Next() {
		var (
			c       engine.CodeCallRecord
			rs      int
			outcome sql.NullString
		)
		if err := rows.Scan(&c.ID, &c.Name, &c.Args, &rs, &c.StartedAt, &c.DoneSeq, &c.DoneAt, &outcome); err != nil {
			return nil, err
		}
		c.RetrySafe = rs == 1
		if outcome.Valid {
			c.Outcome = json.RawMessage(outcome.String)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
