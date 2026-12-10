// Package auth implements single-owner setup, password authentication with throttling,
// owner sessions, and scoped API keys as an independent vertical module.
//
// Architectural Law (enforced by tools/lint):
// auth may ONLY import Go stdlib (no database/sql, net/http, os/exec),
// golang.org/x/crypto/argon2, internal/protocol, and internal/kit.
package auth

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// OwnerRecord is the persisted representation of the single owner account.
type OwnerRecord struct {
	Email        string
	PasswordHash string
	CreatedAt    int64
}

// SessionRecord is the persisted representation of an owner session.
type SessionRecord struct {
	ID         string
	TokenHash  string
	CreatedAt  int64
	ExpiresAt  int64
	LastUsedAt *int64
}

// APIKeyRecord is the persisted representation of a scoped API key.
type APIKeyRecord struct {
	ID          string
	Name        string
	Prefix      string
	TokenHash   string
	Scope       protocol.KeyScope
	Permissions []protocol.Permission
	ExpiresAt   *int64
	LastUsedAt  *int64
	CreatedAt   int64
}

// Store is the narrow persistence contract required by the auth module.
type Store interface {
	GetOwner(ctx context.Context) (*OwnerRecord, error)
	CreateOwner(ctx context.Context, owner OwnerRecord) error
	UpdateOwnerPassword(ctx context.Context, passwordHash string) error

	CreateSession(ctx context.Context, session SessionRecord) error
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (*SessionRecord, error)
	TouchSession(ctx context.Context, id string, usedAt int64) error
	ListSessions(ctx context.Context, now int64) ([]SessionRecord, error)
	DeleteSession(ctx context.Context, id string) error
	DeleteOtherSessions(ctx context.Context, keepID string) error

	CreateAPIKey(ctx context.Context, key APIKeyRecord) error
	GetAPIKey(ctx context.Context, id string) (*APIKeyRecord, error)
	GetAPIKeyByTokenHash(ctx context.Context, tokenHash string) (*APIKeyRecord, error)
	TouchAPIKey(ctx context.Context, id string, usedAt int64) error
	ListAPIKeys(ctx context.Context, limit int, cursor string) ([]APIKeyRecord, *string, error)
	DeleteAPIKey(ctx context.Context, id string) error
}
