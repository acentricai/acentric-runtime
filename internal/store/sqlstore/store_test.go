package sqlstore

import (
	"errors"
	"testing"
)

func TestRebindDialects(t *testing.T) {
	q := `SELECT id FROM actors WHERE agent_id = ? AND name != 'what?' AND status = ?`
	if got := rebind(DialectSQLite, q); got != q {
		t.Fatalf("SQLite rebind mutated query: %q", got)
	}
	wantPG := `SELECT id FROM actors WHERE agent_id = $1 AND name != 'what?' AND status = $2`
	if got := rebind(DialectPostgres, q); got != wantPG {
		t.Fatalf("Postgres rebind = %q, want %q", got, wantPG)
	}
	// Queries without placeholders pass through unchanged.
	plain := `SELECT 1 FROM owner`
	if got := rebind(DialectPostgres, plain); got != plain {
		t.Fatalf("plain rebind = %q, want %q", got, plain)
	}
}

func TestIsUniqueErr(t *testing.T) {
	for _, msg := range []string{
		"UNIQUE constraint failed: agents.name",
		"PRIMARY KEY constraint failed",
		"ERROR: duplicate key value violates unique constraint (SQLSTATE 23505)",
	} {
		if !isUniqueErr(errors.New(msg)) {
			t.Errorf("isUniqueErr(%q) = false, want true", msg)
		}
	}
	if isUniqueErr(nil) || isUniqueErr(errors.New("connection refused")) {
		t.Fatal("expected false for nil or non-unique errors")
	}
}
