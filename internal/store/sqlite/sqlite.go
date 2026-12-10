// Package sqlite implements engine.Store over pure-Go SQLite (modernc.org/sqlite).
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/store/sqlstore"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store implements engine.Store backed by SQLite.
type Store struct {
	*sqlstore.Store
}

var _ engine.Store = (*Store)(nil)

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
		// A database made new gives back to the disk what is removed from it, as retention goes
		// ([SRV-030]): it is set before its first table, and changes nothing of one that has them.
		"PRAGMA auto_vacuum = INCREMENTAL;",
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

	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{Store: sqlstore.New(db, sqlstore.DialectSQLite)}, nil
}

// SnapshotTo creates a consistent SQLite database snapshot at dstPath via VACUUM INTO.
func (s *Store) SnapshotTo(ctx context.Context, dstPath string) error {
	escaped := strings.ReplaceAll(dstPath, "'", "''")
	_, err := s.DB().ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped))
	return err
}

func migrate(db *sql.DB) error { return migrateUpTo(db, -1) }

// migrateUpTo applies the first n migrations, or all of them for n < 0.
func migrateUpTo(db *sql.DB, n int) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL DEFAULT (unixepoch() * 1000))`); err != nil {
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
	if err := newer(db, names); err != nil {
		return err
	}
	if n >= 0 && n < len(names) {
		names = names[:n]
	}

	for _, name := range names {
		var exists int
		err := db.QueryRow(`SELECT 1 FROM schema_migrations WHERE name = ?`, name).Scan(&exists)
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
		tx, err := db.Begin()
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

// newer refuses a database a newer version has changed: one that has had a migration this
// version does not know, whose tables it would read and write without knowing them.
func newer(db *sql.DB, known []string) error {
	rows, err := db.Query(`SELECT name FROM schema_migrations`)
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

// Schema is how many migrations this version's database has had: what a database of this
// version is at.
func Schema() int {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			n++
		}
	}
	return n
}

// SchemaOf is how many migrations the database at path has had, read without changing it, and
// false when there is no database there.
func SchemaOf(path string) (int, bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return 0, false, err
	}
	defer db.Close()
	return SchemaIn(db)
}

// SchemaIn is how many migrations the database db has had, and false when it has none.
func SchemaIn(db *sql.DB) (int, bool, error) {
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&tables); err != nil {
		return 0, false, err
	}
	if tables == 0 {
		return 0, false, nil
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		return 0, false, err
	}
	return n, true, nil
}

// MakeOlder makes a database at path of all this version's migrations but the last: as the
// version before this one left it, for tests of an upgrade.
func MakeOlder(path string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return migrateUpTo(db, Schema()-1)
}
