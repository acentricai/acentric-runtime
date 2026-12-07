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

// AgentRecord is the persisted representation of a deployed agent codebase.
type AgentRecord struct {
	ID             string
	Name           string
	ActiveVersion  int
	ActiveDeployID string
	LatestVersion  int
	LatestDeployID string
	CreatedAt      int64
}

// DeploymentRecord is the persisted representation of one immutable agent deployment.
type DeploymentRecord struct {
	ID         string
	AgentID    string
	Version    int
	Hash       string
	BlobDigest string
	Manifest   protocol.DeploymentManifest
	Definition protocol.AgentDefinition
	CreatedAt  int64
}

// SealedSecretRecord stores one sealed secret for an agent or actor.
type SealedSecretRecord struct {
	Name        string
	SealedValue []byte
	UpdatedAt   int64
}

// ActorMCPRecord stores one actor MCP server entry with sealed headers.
type ActorMCPRecord struct {
	Name          string
	URL           string
	Description   *string
	HeaderNames   []string
	SealedHeaders []byte
	UpdatedAt     int64
}

// ActorRecord is the persisted representation of a durable actor.
type ActorRecord struct {
	ID                 string
	Name               *string
	ExternalID         *string
	AgentID            string
	DeploymentID       string
	DeploymentVersion  int
	Pinned             bool
	Behind             *protocol.ActorBehind
	Model              protocol.ActorModel
	Accounts           map[string]string
	Configuration      map[string]any
	CachedInstructions string
	MachineID          *string
	MachineCwd         *string
	ParentID           *string
	ParentName         *string
	Status             protocol.ActorStatus
	LastTurn           *protocol.TurnEnd
	Epoch              int64
	CreatedAt          int64
	ArchivedAt         *int64
}

// ActorListFilter specifies optional filters for Store.ListActors.
type ActorListFilter struct {
	AgentID    string
	Provider   string
	Status     string
	Name       string
	ExternalID string
	ParentID   string
}

// ActorInputRecord is one mailbox entry for an actor.
type ActorInputRecord struct {
	ID          string
	ActorID     string
	Type        string
	Payload     []byte
	ExternalID  *string
	Status      string // "pending" | "delivered" | "quiet"
	CreatedAt   int64
	DeliveredAt *int64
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
	GetAccountByName(ctx context.Context, name string) (*AccountRecord, error)
	ListAccounts(ctx context.Context, provider string, limit int, cursor string) ([]AccountRecord, *string, error)
	UpdateAccount(ctx context.Context, account AccountRecord) (AccountRecord, error)
	DeleteAccount(ctx context.Context, id string) error
	CountAccountActors(ctx context.Context, id string) (int, error)

	// Agents, Deployments & Agent Secrets
	CreateAgentWithDeployment(ctx context.Context, agent AgentRecord, dep DeploymentRecord) error
	AddDeployment(ctx context.Context, dep DeploymentRecord, activate bool) (AgentRecord, error)
	GetAgent(ctx context.Context, idOrName string) (*AgentRecord, error)
	ListAgents(ctx context.Context, nameFilter string, limit int, cursor string) ([]AgentRecord, *string, error)
	SetAgentActiveVersion(ctx context.Context, agentID string, version int) (AgentRecord, error)
	DeleteAgent(ctx context.Context, agentID string, force bool) error
	GetDeployment(ctx context.Context, agentID, deployID string) (*DeploymentRecord, error)
	GetDeploymentByVersion(ctx context.Context, agentID string, version int) (*DeploymentRecord, error)
	ListDeployments(ctx context.Context, agentID string, limit int, cursor string) ([]DeploymentRecord, *string, error)

	ListAgentSecrets(ctx context.Context, agentID string) ([]SealedSecretRecord, error)
	GetAgentSecret(ctx context.Context, agentID, name string) (*SealedSecretRecord, error)
	SetAgentSecret(ctx context.Context, agentID string, sec SealedSecretRecord) error
	DeleteAgentSecret(ctx context.Context, agentID, name string) error

	// Actors & Sealed Sub-Resources
	CreateActor(ctx context.Context, actor ActorRecord, secrets []SealedSecretRecord, mcps []ActorMCPRecord, env []SealedSecretRecord) (ActorRecord, error)
	GetActor(ctx context.Context, id string) (*ActorRecord, error)
	GetActorByExternalID(ctx context.Context, agentID, externalID string) (*ActorRecord, error)
	ListActors(ctx context.Context, filter ActorListFilter, limit int, cursor string) ([]ActorRecord, *string, error)
	UpdateActor(ctx context.Context, actor ActorRecord, expectedEpoch int64) (ActorRecord, error)
	DeleteActor(ctx context.Context, id string) error

	ListActorSecrets(ctx context.Context, actorID string) ([]SealedSecretRecord, error)
	GetActorSecret(ctx context.Context, actorID, name string) (*SealedSecretRecord, error)
	SetActorSecret(ctx context.Context, actorID string, sec SealedSecretRecord) error
	DeleteActorSecret(ctx context.Context, actorID, name string) error

	ListActorMCPs(ctx context.Context, actorID string) ([]ActorMCPRecord, error)
	UpsertActorMCP(ctx context.Context, actorID string, mcp ActorMCPRecord) error
	DeleteActorMCP(ctx context.Context, actorID, name string) error

	ListActorEnv(ctx context.Context, actorID string) ([]SealedSecretRecord, error)
	SetActorEnv(ctx context.Context, actorID string, env SealedSecretRecord) error
	DeleteActorEnv(ctx context.Context, actorID, name string) error

	// Inputs, Messages, Store KV, Blobs
	CreateActorInput(ctx context.Context, in ActorInputRecord) (ActorInputRecord, bool, error)
	ListActorInputs(ctx context.Context, actorID string, pendingOnly bool, limit int, cursor string) ([]ActorInputRecord, *string, error)
	CountPendingInputs(ctx context.Context, actorID string) (int, error)

	AppendMessage(ctx context.Context, actorID, role string, data []byte, createdAt int64) (protocol.ConversationEntry, error)
	ListMessages(ctx context.Context, actorID string, afterSeq, beforeSeq int64, asc bool, limit int) ([]protocol.ConversationEntry, *string, error)

	SetActorStoreKV(ctx context.Context, actorID, key string, value []byte, updatedAt int64) error
	ListActorStoreKV(ctx context.Context, actorID, keyFilter string) ([]protocol.StoreEntry, error)

	LinkActorBlob(ctx context.Context, actorID, digest, mediaType string, size int64) error
	HasActorBlob(ctx context.Context, actorID, digest string) (string, bool, error)
}
