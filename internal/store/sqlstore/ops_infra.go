package sqlstore

import (
	"context"
	"fmt"

	"github.com/acentricai/acentric-runtime/internal/core"
)

func (s *Store) DeleteExpiredSessions(ctx context.Context, nowMs int64) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, nowMs)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) ListArchivedActorsBefore(ctx context.Context, beforeMs int64, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM actors WHERE status = 'archived' AND archived_at IS NOT NULL AND archived_at <= ? ORDER BY archived_at ASC LIMIT ?`,
		beforeMs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) PruneAuditEventsBefore(ctx context.Context, beforeMs int64, limit int) (int, error) {
	if limit <= 0 {
		limit = 500
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM audit_events WHERE seq IN (SELECT seq FROM audit_events WHERE at <= ? ORDER BY seq ASC LIMIT ?)`,
		beforeMs, limit)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) PruneUsageCallsBefore(ctx context.Context, beforeMs int64, limit int) (int, error) {
	if limit <= 0 {
		limit = 500
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM usage_calls WHERE seq IN (SELECT seq FROM usage_calls WHERE at <= ? ORDER BY seq ASC LIMIT ?)`,
		beforeMs, limit)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) ReclaimSpace(ctx context.Context) error {
	if s.dialect == DialectSQLite {
		_, _ = s.raw.ExecContext(ctx, `PRAGMA incremental_vacuum`)
		_, _ = s.raw.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return nil
}

// SealedColumns are the columns of the database that hold sealed values, as table.column: what
// ResealAll seals again, and what a backup says the keys of.
var SealedColumns = []string{
	"accounts.sealed_credential",
	"agent_secrets.sealed_value",
	"actor_secrets.sealed_value",
	"actor_mcps.sealed_headers",
	"actor_env.sealed_value",
	"server_settings.sealed_secret",
	"sandbox_accounts.sealed_api_key",
	"backup_settings.bucket_sealed_secret",
}

// ResealAll re-encrypts every sealed column across all tables in a single atomic transaction ([SRV-027]).
// If any ciphertext fails decryption under oldSealer, the entire transaction rolls back cleanly.
func (s *Store) ResealAll(ctx context.Context, oldSealer, newSealer core.Sealer) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	type tableSpec struct {
		label     string
		selectSQL string
		updateSQL string
		twoKeys   bool
	}
	specs := []tableSpec{
		{
			label:     "accounts",
			selectSQL: `SELECT id, '' AS k2, sealed_credential FROM accounts WHERE sealed_credential IS NOT NULL`,
			updateSQL: `UPDATE accounts SET sealed_credential = ? WHERE id = ?`,
		},
		{
			label:     "agent_secrets",
			selectSQL: `SELECT agent_id, name, sealed_value FROM agent_secrets WHERE sealed_value IS NOT NULL`,
			updateSQL: `UPDATE agent_secrets SET sealed_value = ? WHERE agent_id = ? AND name = ?`,
			twoKeys:   true,
		},
		{
			label:     "actor_secrets",
			selectSQL: `SELECT actor_id, name, sealed_value FROM actor_secrets WHERE sealed_value IS NOT NULL`,
			updateSQL: `UPDATE actor_secrets SET sealed_value = ? WHERE actor_id = ? AND name = ?`,
			twoKeys:   true,
		},
		{
			label:     "actor_mcps",
			selectSQL: `SELECT actor_id, name, sealed_headers FROM actor_mcps WHERE sealed_headers IS NOT NULL`,
			updateSQL: `UPDATE actor_mcps SET sealed_headers = ? WHERE actor_id = ? AND name = ?`,
			twoKeys:   true,
		},
		{
			label:     "actor_env",
			selectSQL: `SELECT actor_id, name, sealed_value FROM actor_env WHERE sealed_value IS NOT NULL`,
			updateSQL: `UPDATE actor_env SET sealed_value = ? WHERE actor_id = ? AND name = ?`,
			twoKeys:   true,
		},
		{
			label:     "server_settings",
			selectSQL: `SELECT key, '' AS k2, sealed_secret FROM server_settings WHERE sealed_secret IS NOT NULL`,
			updateSQL: `UPDATE server_settings SET sealed_secret = ? WHERE key = ?`,
		},
		{
			label:     "sandbox_accounts",
			selectSQL: `SELECT id, '' AS k2, sealed_api_key FROM sandbox_accounts WHERE sealed_api_key IS NOT NULL`,
			updateSQL: `UPDATE sandbox_accounts SET sealed_api_key = ? WHERE id = ?`,
		},
		{
			label:     "backup_settings",
			selectSQL: `SELECT CAST(id AS TEXT), '' AS k2, bucket_sealed_secret FROM backup_settings WHERE bucket_sealed_secret IS NOT NULL`,
			updateSQL: `UPDATE backup_settings SET bucket_sealed_secret = ? WHERE CAST(id AS TEXT) = ?`,
		},
	}

	type pendingUpdate struct {
		sql  string
		args []any
	}
	var updates []pendingUpdate

	for _, sp := range specs {
		rows, err := tx.QueryContext(ctx, sp.selectSQL)
		if err != nil {
			return 0, fmt.Errorf("reseal scan %s: %w", sp.label, err)
		}
		for rows.Next() {
			var k1, k2 string
			var blob []byte
			if err := rows.Scan(&k1, &k2, &blob); err != nil {
				_ = rows.Close()
				return 0, fmt.Errorf("reseal scan row %s: %w", sp.label, err)
			}
			if len(blob) == 0 {
				continue
			}
			plain, err := oldSealer.Open(blob)
			if err != nil {
				_ = rows.Close()
				return 0, fmt.Errorf("reseal open %s (%s): %w", sp.label, k1, err)
			}
			fresh, err := newSealer.Seal(plain)
			if err != nil {
				_ = rows.Close()
				return 0, fmt.Errorf("reseal seal %s (%s): %w", sp.label, k1, err)
			}
			if sp.twoKeys {
				updates = append(updates, pendingUpdate{sql: sp.updateSQL, args: []any{fresh, k1, k2}})
			} else {
				updates = append(updates, pendingUpdate{sql: sp.updateSQL, args: []any{fresh, k1}})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, err
		}
		_ = rows.Close()
	}

	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, u.sql, u.args...); err != nil {
			return 0, fmt.Errorf("reseal update: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(updates), nil
}
