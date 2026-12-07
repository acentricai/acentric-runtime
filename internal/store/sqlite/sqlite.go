// Package sqlite implements core.Store over pure-Go SQLite (modernc.org/sqlite).
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store implements core.Store backed by SQLite.
type Store struct {
	db *sql.DB
}

var _ core.Store = (*Store)(nil)

// Open initializes a SQLite store at dsn (use ":memory:" for isolated tests) and runs migrations.
func Open(dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single-connection pool avoids SQLITE_BUSY under concurrent writes and preserves ":memory:" state.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
	}
	if dsn != ":memory:" && !strings.Contains(dsn, "mode=memory") {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL;", "PRAGMA synchronous = NORMAL;")
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite pragma %q: %w", p, err)
		}
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL DEFAULT (unixepoch() * 1000))`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var exists int
		err := s.db.QueryRow(`SELECT 1 FROM schema_migrations WHERE name = ?`, name).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		raw, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(raw)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (name) VALUES (?)`, name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) GetOwner(ctx context.Context) (*core.OwnerRecord, error) {
	var rec core.OwnerRecord
	err := s.db.QueryRowContext(ctx, `SELECT email, password_hash, created_at FROM owner WHERE id = 1`).
		Scan(&rec.Email, &rec.PasswordHash, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) CreateOwner(ctx context.Context, owner core.OwnerRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO owner (id, email, password_hash, created_at) VALUES (1, ?, ?, ?)`,
		owner.Email, owner.PasswordHash, owner.CreatedAt,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "PRIMARY KEY") {
			return fmt.Errorf("%w: owner already exists", core.ErrConflict)
		}
		return err
	}
	return nil
}

func (s *Store) UpdateOwnerPassword(ctx context.Context, passwordHash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE owner SET password_hash = ? WHERE id = 1`, passwordHash)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

func (s *Store) CreateSession(ctx context.Context, sess core.SessionRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, token_hash, created_at, expires_at, last_used_at) VALUES (?, ?, ?, ?, ?)`,
		sess.ID, sess.TokenHash, sess.CreatedAt, sess.ExpiresAt, sess.LastUsedAt,
	)
	return err
}

func (s *Store) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*core.SessionRecord, error) {
	var rec core.SessionRecord
	var lastUsed sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, token_hash, created_at, expires_at, last_used_at FROM sessions WHERE token_hash = ?`,
		tokenHash,
	).Scan(&rec.ID, &rec.TokenHash, &rec.CreatedAt, &rec.ExpiresAt, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if lastUsed.Valid {
		v := lastUsed.Int64
		rec.LastUsedAt = &v
	}
	return &rec, nil
}

func (s *Store) TouchSession(ctx context.Context, id string, usedAt int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_used_at = ? WHERE id = ?`, usedAt, id)
	return err
}

func (s *Store) ListSessions(ctx context.Context, now int64) ([]core.SessionRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, token_hash, created_at, expires_at, last_used_at FROM sessions WHERE expires_at > ? ORDER BY created_at DESC, id DESC`,
		now,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.SessionRecord
	for rows.Next() {
		var rec core.SessionRecord
		var lastUsed sql.NullInt64
		if err := rows.Scan(&rec.ID, &rec.TokenHash, &rec.CreatedAt, &rec.ExpiresAt, &lastUsed); err != nil {
			return nil, err
		}
		if lastUsed.Valid {
			v := lastUsed.Int64
			rec.LastUsedAt = &v
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

func (s *Store) DeleteOtherSessions(ctx context.Context, keepID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id != ?`, keepID)
	return err
}

func (s *Store) CreateAPIKey(ctx context.Context, key core.APIKeyRecord) error {
	scopeJSON, err := json.Marshal(key.Scope)
	if err != nil {
		return err
	}
	permsJSON, err := json.Marshal(key.Permissions)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO api_keys (id, name, prefix, token_hash, scope_json, permissions_json, expires_at, last_used_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		key.ID, key.Name, key.Prefix, key.TokenHash, string(scopeJSON), string(permsJSON), key.ExpiresAt, key.LastUsedAt, key.CreatedAt,
	)
	return err
}

func (s *Store) GetAPIKey(ctx context.Context, id string) (*core.APIKeyRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, prefix, token_hash, scope_json, permissions_json, expires_at, last_used_at, created_at FROM api_keys WHERE id = ?`,
		id,
	)
	return scanAPIKey(row)
}

func (s *Store) GetAPIKeyByTokenHash(ctx context.Context, tokenHash string) (*core.APIKeyRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, prefix, token_hash, scope_json, permissions_json, expires_at, last_used_at, created_at FROM api_keys WHERE token_hash = ?`,
		tokenHash,
	)
	return scanAPIKey(row)
}

func (s *Store) TouchAPIKey(ctx context.Context, id string, usedAt int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ?`, usedAt, id)
	return err
}

func (s *Store) ListAPIKeys(ctx context.Context, limit int, cursor string) ([]core.APIKeyRecord, *string, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if cursor == "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, name, prefix, token_hash, scope_json, permissions_json, expires_at, last_used_at, created_at
			 FROM api_keys
			 ORDER BY created_at DESC, id DESC
			 LIMIT ?`,
			limit+1,
		)
	} else {
		curTime, curID, parseErr := decodeKeyCursor(cursor)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor", core.ErrInvalidRequest)
		}
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, name, prefix, token_hash, scope_json, permissions_json, expires_at, last_used_at, created_at
			 FROM api_keys
			 WHERE (created_at < ?) OR (created_at = ? AND id < ?)
			 ORDER BY created_at DESC, id DESC
			 LIMIT ?`,
			curTime, curTime, curID, limit+1,
		)
	}
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var items []core.APIKeyRecord
	for rows.Next() {
		rec, err := scanAPIKey(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var nextCursor *string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		c := encodeKeyCursor(last.CreatedAt, last.ID)
		nextCursor = &c
	}
	return items, nextCursor, nil
}

func (s *Store) DeleteAPIKey(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAPIKey(row rowScanner) (*core.APIKeyRecord, error) {
	var (
		rec       core.APIKeyRecord
		scopeJSON string
		permsJSON string
		expiresAt sql.NullInt64
		lastUsed  sql.NullInt64
	)
	err := row.Scan(
		&rec.ID, &rec.Name, &rec.Prefix, &rec.TokenHash,
		&scopeJSON, &permsJSON, &expiresAt, &lastUsed, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(scopeJSON), &rec.Scope); err != nil {
		return nil, fmt.Errorf("decode key scope: %w", err)
	}
	if err := json.Unmarshal([]byte(permsJSON), &rec.Permissions); err != nil {
		return nil, fmt.Errorf("decode key permissions: %w", err)
	}
	if expiresAt.Valid {
		v := expiresAt.Int64
		rec.ExpiresAt = &v
	}
	if lastUsed.Valid {
		v := lastUsed.Int64
		rec.LastUsedAt = &v
	}
	return &rec, nil
}

func encodeKeyCursor(createdAt int64, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(createdAt, 10) + ":" + id))
}

func decodeKeyCursor(cursor string) (int64, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, "", err
	}
	parts := strings.SplitN(string(raw), ":", 2)
	if len(parts) != 2 || parts[1] == "" {
		return 0, "", errors.New("malformed cursor")
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, "", err
	}
	return ts, parts[1], nil
}

// Keep protocol referenced cleanly.
var _ protocol.KeyScope
