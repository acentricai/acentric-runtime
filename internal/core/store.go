package core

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

// AccountRecord is the persisted representation of a configured LLM provider account.
type AccountRecord struct {
	ID               string
	Provider         string
	Name             string
	Credential       protocol.CredentialKind
	SealedCredential []byte
	BaseURL          *string
	SignInEmail      *string
	SignInSignedOut  string
	Default          bool
	CreatedAt        int64
}

// Store is the persistence seam for acentric-runtime.
// Implementations: SQLite (default single-node) and Postgres (multi-node scaling).
type Store interface {
	// Owner & Sessions
	GetOwner(ctx context.Context) (*OwnerRecord, error)
	CreateOwner(ctx context.Context, owner OwnerRecord) error
	UpdateOwnerPassword(ctx context.Context, passwordHash string) error

	CreateSession(ctx context.Context, session SessionRecord) error
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (*SessionRecord, error)
	TouchSession(ctx context.Context, id string, usedAt int64) error
	ListSessions(ctx context.Context, now int64) ([]SessionRecord, error)
	DeleteSession(ctx context.Context, id string) error
	DeleteOtherSessions(ctx context.Context, keepID string) error

	// API Keys
	CreateAPIKey(ctx context.Context, key APIKeyRecord) error
	GetAPIKey(ctx context.Context, id string) (*APIKeyRecord, error)
	GetAPIKeyByTokenHash(ctx context.Context, tokenHash string) (*APIKeyRecord, error)
	TouchAPIKey(ctx context.Context, id string, usedAt int64) error
	ListAPIKeys(ctx context.Context, limit int, cursor string) ([]APIKeyRecord, *string, error)
	DeleteAPIKey(ctx context.Context, id string) error

	// Accounts
	CreateAccount(ctx context.Context, account AccountRecord) (AccountRecord, error)
	GetAccount(ctx context.Context, id string) (*AccountRecord, error)
	ListAccounts(ctx context.Context, provider string, limit int, cursor string) ([]AccountRecord, *string, error)
	UpdateAccount(ctx context.Context, account AccountRecord) (AccountRecord, error)
	DeleteAccount(ctx context.Context, id string) error
	CountAccountActors(ctx context.Context, id string) (int, error)
}
