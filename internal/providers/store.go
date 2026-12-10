package providers

import (
	"context"
	"encoding/json"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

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

// Store is the narrow persistence contract required by AccountService.
type Store interface {
	CreateAccount(ctx context.Context, account AccountRecord) (AccountRecord, error)
	GetAccount(ctx context.Context, id string) (*AccountRecord, error)
	GetAccountByName(ctx context.Context, name string) (*AccountRecord, error)
	ListAccounts(ctx context.Context, provider string, limit int, cursor string) ([]AccountRecord, *string, error)
	UpdateAccount(ctx context.Context, account AccountRecord) (AccountRecord, error)
	DeleteAccount(ctx context.Context, id string) error
}

// AccountRefCounter reports active (non-archived) actor references for an account.
type AccountRefCounter interface {
	CountAccountActors(ctx context.Context, accountID string) (int, error)
}

// SessionLogStore persists per-actor provider session logs.
type SessionLogStore interface {
	ReadSessionLog(ctx context.Context, actorID, stream string) ([]json.RawMessage, error)
	AppendSessionLog(ctx context.Context, actorID, stream string, entries []json.RawMessage) error
	ReplaceSessionLog(ctx context.Context, actorID, stream string, entries []json.RawMessage) error
	SessionLogStreams(ctx context.Context, actorID string) ([]string, error)
	ClearSessionLog(ctx context.Context, actorID string) error
}

type storeSessionLog struct {
	store   SessionLogStore
	actorID string
}

// ActorSessionLog binds a SessionLogStore to one actorID.
func ActorSessionLog(store SessionLogStore, actorID string) SessionLog {
	return storeSessionLog{store: store, actorID: actorID}
}

func (l storeSessionLog) Read(ctx context.Context, stream string) ([]json.RawMessage, error) {
	return l.store.ReadSessionLog(ctx, l.actorID, stream)
}

func (l storeSessionLog) Append(ctx context.Context, stream string, entries []json.RawMessage) error {
	return l.store.AppendSessionLog(ctx, l.actorID, stream, entries)
}

func (l storeSessionLog) Replace(ctx context.Context, stream string, entries []json.RawMessage) error {
	return l.store.ReplaceSessionLog(ctx, l.actorID, stream, entries)
}

func (l storeSessionLog) Streams(ctx context.Context) ([]string, error) {
	return l.store.SessionLogStreams(ctx, l.actorID)
}

func (l storeSessionLog) Clear(ctx context.Context) error {
	return l.store.ClearSessionLog(ctx, l.actorID)
}
