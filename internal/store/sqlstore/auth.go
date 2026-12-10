package sqlstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/auth"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func (s *Store) GetOwner(ctx context.Context) (*auth.OwnerRecord, error) {
	var rec auth.OwnerRecord
	err := s.db.QueryRowContext(ctx, `SELECT email, password_hash, created_at FROM owner WHERE id = 1`).
		Scan(&rec.Email, &rec.PasswordHash, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) CreateOwner(ctx context.Context, owner auth.OwnerRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO owner (id, email, password_hash, created_at) VALUES (1, ?, ?, ?)`,
		owner.Email, owner.PasswordHash, owner.CreatedAt,
	)
	if err != nil {
		if isUniqueErr(err) {
			return fmt.Errorf("%w: owner already exists", kit.ErrConflict)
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
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) CreateSession(ctx context.Context, sess auth.SessionRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, token_hash, created_at, expires_at, last_used_at) VALUES (?, ?, ?, ?, ?)`,
		sess.ID, sess.TokenHash, sess.CreatedAt, sess.ExpiresAt, sess.LastUsedAt,
	)
	return err
}

func (s *Store) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*auth.SessionRecord, error) {
	var rec auth.SessionRecord
	var lastUsed sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, token_hash, created_at, expires_at, last_used_at FROM sessions WHERE token_hash = ?`,
		tokenHash,
	).Scan(&rec.ID, &rec.TokenHash, &rec.CreatedAt, &rec.ExpiresAt, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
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

func (s *Store) ListSessions(ctx context.Context, now int64) ([]auth.SessionRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, token_hash, created_at, expires_at, last_used_at FROM sessions WHERE expires_at > ? ORDER BY created_at DESC, id DESC`,
		now,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []auth.SessionRecord
	for rows.Next() {
		var rec auth.SessionRecord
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
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) DeleteOtherSessions(ctx context.Context, keepID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id != ?`, keepID)
	return err
}

func (s *Store) CreateAPIKey(ctx context.Context, key auth.APIKeyRecord) error {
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

func (s *Store) GetAPIKey(ctx context.Context, id string) (*auth.APIKeyRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, prefix, token_hash, scope_json, permissions_json, expires_at, last_used_at, created_at FROM api_keys WHERE id = ?`,
		id,
	)
	return scanAPIKey(row)
}

func (s *Store) GetAPIKeyByTokenHash(ctx context.Context, tokenHash string) (*auth.APIKeyRecord, error) {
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

func (s *Store) ListAPIKeys(ctx context.Context, limit int, cursor string) ([]auth.APIKeyRecord, *string, error) {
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
			return nil, nil, fmt.Errorf("%w: invalid cursor", kit.ErrInvalidRequest)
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

	var items []auth.APIKeyRecord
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
		return kit.ErrNotFound
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAPIKey(row rowScanner) (*auth.APIKeyRecord, error) {
	var (
		rec       auth.APIKeyRecord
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
		return nil, kit.ErrNotFound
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

var _ protocol.KeyScope
