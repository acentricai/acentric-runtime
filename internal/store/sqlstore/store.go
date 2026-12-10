// Package sqlstore implements module Store interfaces over standard database/sql for SQLite and PostgreSQL.
package sqlstore

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/auth"
	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// Dialect selects SQL parameter binding and database-specific behavior.
type Dialect int

const (
	DialectSQLite Dialect = iota
	DialectPostgres
)

// Store implements Acentric's module Store interfaces over a dialect-aware database/sql handle.
type Store struct {
	raw     *sql.DB
	db      *execer
	dialect Dialect
}

var (
	_ engine.Store                = (*Store)(nil)
	_ auth.Store                  = (*Store)(nil)
	_ agents.Store                = (*Store)(nil)
	_ providers.Store             = (*Store)(nil)
	_ providers.AccountRefCounter = (*Store)(nil)
	_ providers.SessionLogStore   = (*Store)(nil)
	_ machines.Store              = (*Store)(nil)
	_ machines.AgentResolver      = (*Store)(nil)
	_ ops.Store                   = (*Store)(nil)
	_ ops.SettingsStore           = (*Store)(nil)
	_ ops.ResealStore             = (*Store)(nil)
	_ ops.BackupSettingsStore     = (*Store)(nil)
)

// New wraps an open, migrated *sql.DB as a dialect-aware Store.
func New(db *sql.DB, dialect Dialect) *Store {
	return &Store{
		raw:     db,
		db:      &execer{db: db, dialect: dialect},
		dialect: dialect,
	}
}

// DB returns the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB { return s.raw }

// Close closes the underlying database pool.
func (s *Store) Close() error { return s.raw.Close() }

type execer struct {
	db      *sql.DB
	dialect Dialect
}

func (e *execer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return e.db.ExecContext(ctx, rebind(e.dialect, query), args...)
}

func (e *execer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return e.db.QueryContext(ctx, rebind(e.dialect, query), args...)
}

func (e *execer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return e.db.QueryRowContext(ctx, rebind(e.dialect, query), args...)
}

func (e *execer) BeginTx(ctx context.Context, opts *sql.TxOptions) (*txExecer, error) {
	tx, err := e.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &txExecer{Tx: tx, dialect: e.dialect}, nil
}

type txExecer struct {
	*sql.Tx
	dialect Dialect
}

func (t *txExecer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.Tx.ExecContext(ctx, rebind(t.dialect, query), args...)
}

func (t *txExecer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.Tx.QueryContext(ctx, rebind(t.dialect, query), args...)
}

func (t *txExecer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.Tx.QueryRowContext(ctx, rebind(t.dialect, query), args...)
}

// rebind converts `?` placeholders to PostgreSQL `$1, $2, ...` when dialect == DialectPostgres,
// ignoring `?` inside single-quoted string literals.
func rebind(dialect Dialect, query string) string {
	if dialect != DialectPostgres || !strings.ContainsRune(query, '?') {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	inSingle := false
	idx := 1
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if ch == '\'' {
			inSingle = !inSingle
			b.WriteByte(ch)
			continue
		}
		if ch == '?' && !inSingle {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(idx))
			idx++
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// isUniqueErr reports whether err is a unique/primary-key constraint violation in SQLite or PostgreSQL.
func isUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE") ||
		strings.Contains(msg, "PRIMARY KEY") ||
		strings.Contains(msg, "SQLSTATE 23505") ||
		strings.Contains(msg, "duplicate key value")
}
