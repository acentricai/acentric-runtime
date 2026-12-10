package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

func (s *Store) CreateAccount(ctx context.Context, acc providers.AccountRecord) (providers.AccountRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return providers.AccountRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE provider = ?`, acc.Provider).Scan(&existingCount); err != nil {
		return providers.AccountRecord{}, err
	}

	// First account for a provider automatically becomes its default.
	if existingCount == 0 {
		acc.Default = true
	}
	if acc.Default {
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET is_default = 0 WHERE provider = ?`, acc.Provider); err != nil {
			return providers.AccountRecord{}, err
		}
	}

	isDefault := 0
	if acc.Default {
		isDefault = 1
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO accounts (id, provider, name, credential, sealed_credential, base_url, signin_email, signin_signed_out, is_default, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		acc.ID, acc.Provider, acc.Name, string(acc.Credential), acc.SealedCredential,
		acc.BaseURL, acc.SignInEmail, acc.SignInSignedOut, isDefault, acc.CreatedAt,
	)
	if err != nil {
		if isUniqueErr(err) {
			return providers.AccountRecord{}, fmt.Errorf("%w: account name %q already exists", kit.ErrNameTaken, acc.Name)
		}
		return providers.AccountRecord{}, err
	}

	if err := tx.Commit(); err != nil {
		return providers.AccountRecord{}, err
	}
	return acc, nil
}

func (s *Store) GetAccount(ctx context.Context, id string) (*providers.AccountRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, provider, name, credential, sealed_credential, base_url, signin_email, signin_signed_out, is_default, created_at
		 FROM accounts WHERE id = ?`,
		id,
	)
	return scanAccount(row)
}

func (s *Store) ListAccounts(ctx context.Context, provider string, limit int, cursor string) ([]providers.AccountRecord, *string, error) {
	var (
		clauses []string
		args    []any
	)
	if provider != "" {
		clauses = append(clauses, "provider = ?")
		args = append(args, provider)
	}
	if cursor != "" {
		curTime, curID, err := decodeKeyCursor(cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor", kit.ErrInvalidRequest)
		}
		clauses = append(clauses, "((created_at < ?) OR (created_at = ? AND id < ?))")
		args = append(args, curTime, curTime, curID)
	}

	query := `SELECT id, provider, name, credential, sealed_credential, base_url, signin_email, signin_signed_out, is_default, created_at FROM accounts`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var items []providers.AccountRecord
	for rows.Next() {
		rec, err := scanAccount(rows)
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

func (s *Store) UpdateAccount(ctx context.Context, acc providers.AccountRecord) (providers.AccountRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return providers.AccountRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if acc.Default {
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET is_default = 0 WHERE provider = ? AND id != ?`, acc.Provider, acc.ID); err != nil {
			return providers.AccountRecord{}, err
		}
	}

	isDefault := 0
	if acc.Default {
		isDefault = 1
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE accounts
		 SET name = ?, credential = ?, sealed_credential = ?, base_url = ?, signin_email = ?, signin_signed_out = ?, is_default = ?
		 WHERE id = ?`,
		acc.Name, string(acc.Credential), acc.SealedCredential, acc.BaseURL, acc.SignInEmail, acc.SignInSignedOut, isDefault, acc.ID,
	)
	if err != nil {
		if isUniqueErr(err) {
			return providers.AccountRecord{}, fmt.Errorf("%w: account name %q already exists", kit.ErrNameTaken, acc.Name)
		}
		return providers.AccountRecord{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return providers.AccountRecord{}, kit.ErrNotFound
	}

	if err := tx.Commit(); err != nil {
		return providers.AccountRecord{}, err
	}
	return acc, nil
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var provider string
	var wasDefault int
	err = tx.QueryRowContext(ctx, `SELECT provider, is_default FROM accounts WHERE id = ?`, id).Scan(&provider, &wasDefault)
	if errors.Is(err, sql.ErrNoRows) {
		return kit.ErrNotFound
	}
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, id); err != nil {
		return err
	}

	if wasDefault == 1 {
		var nextID string
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM accounts WHERE provider = ? ORDER BY created_at DESC, id DESC LIMIT 1`,
			provider,
		).Scan(&nextID)
		if err == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE accounts SET is_default = 1 WHERE id = ?`, nextID); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	return tx.Commit()
}

func (s *Store) GetAccountByName(ctx context.Context, name string) (*providers.AccountRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, provider, name, credential, sealed_credential, base_url, signin_email, signin_signed_out, is_default, created_at
		 FROM accounts WHERE name = ?`,
		name,
	)
	return scanAccount(row)
}

func (s *Store) CountAccountActors(ctx context.Context, accountID string) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT accounts_json FROM actors WHERE status != 'archived'`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		if !strings.Contains(raw, accountID) {
			continue
		}
		var accounts map[string]string
		if err := json.Unmarshal([]byte(raw), &accounts); err != nil {
			continue
		}
		for _, id := range accounts {
			if id == accountID {
				count++
				break
			}
		}
	}
	return count, rows.Err()
}

func scanAccount(row rowScanner) (*providers.AccountRecord, error) {
	var (
		rec        providers.AccountRecord
		credential string
		baseURL    sql.NullString
		email      sql.NullString
		isDefault  int
	)
	err := row.Scan(
		&rec.ID, &rec.Provider, &rec.Name, &credential, &rec.SealedCredential,
		&baseURL, &email, &rec.SignInSignedOut, &isDefault, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Credential = protocol.CredentialKind(credential)
	if baseURL.Valid {
		v := baseURL.String
		rec.BaseURL = &v
	}
	if email.Valid {
		v := email.String
		rec.SignInEmail = &v
	}
	rec.Default = isDefault == 1
	return &rec, nil
}
