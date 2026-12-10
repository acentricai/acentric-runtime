// Package postgres implements engine.Store over pure-Go PostgreSQL (pgx/v5/stdlib, [SRV-031]).
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"sort"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/store/sqlstore"
)

const migrationAdvisoryLockID int64 = 72748573

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store implements engine.Store backed by PostgreSQL.
type Store struct {
	*sqlstore.Store
	dsn string
}

var _ engine.Store = (*Store)(nil)

// Open connects to PostgreSQL at dsn, runs advisory-locked idempotent migrations, and returns a Store.
func Open(ctx context.Context, dsn string) (*Store, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres database URL is required")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(64)
	db.SetMaxIdleConns(24)
	db.SetConnMaxLifetime(30 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	if err := migrate(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{
		Store: sqlstore.New(db, sqlstore.DialectPostgres),
		dsn:   dsn,
	}, nil
}

// SnapshotTo creates a logical PostgreSQL snapshot using pg_dump when available on PATH.
func (s *Store) SnapshotTo(ctx context.Context, dstPath string) error {
	bin, err := exec.LookPath("pg_dump")
	if err != nil {
		return fmt.Errorf("pg_dump not found on PATH for postgres backup snapshot: %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, "--format=custom", "--file="+dstPath, s.dsn)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("pg_dump failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	// Acquire a dedicated connection so pg_advisory_lock and pg_advisory_unlock share the same session.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationAdvisoryLockID); err != nil {
		return fmt.Errorf("acquire postgres migration advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLockID)
	}()

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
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
	if err := newer(ctx, conn, names); err != nil {
		return err
	}

	for _, name := range names {
		var exists int
		err := conn.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE name = $1`, name).Scan(&exists)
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
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(raw)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply postgres migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (name, applied_at) VALUES ($1, $2)`, name, time.Now().UnixMilli()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record postgres migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit postgres migration %s: %w", name, err)
		}
	}
	return nil
}

// newer refuses a database a newer version has changed: one that has had a migration this
// version does not know, whose tables it would read and write without knowing them.
func newer(ctx context.Context, conn *sql.Conn, known []string) error {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()
	knows := make(map[string]bool, len(known))
	for _, name := range known {
		knows[name] = true
	}
	had, unknown := 0, false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		had++
		unknown = unknown || !knows[name]
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if unknown {
		return fmt.Errorf("the database is at schema %d, and this server knows %d: it was made by a newer version", had, len(known))
	}
	return nil
}
