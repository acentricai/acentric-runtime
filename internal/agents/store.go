// Package agents implements deployed agent management, immutable deployments,
// active version promotion/rollback, and sealed agent secrets as an independent vertical module.
//
// Architectural Law (enforced by tools/lint):
// internal/agents may ONLY import Go stdlib (no database/sql, net/http, os/exec),
// internal/protocol, and internal/kit.
package agents

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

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

// BundleInspector extracts static agent definitions from ES module bundles without
// coupling internal/agents to internal/executors.
type BundleInspector interface {
	Inspect(ctx context.Context, key, code string) (protocol.AgentDefinition, error)
}

// Store is the narrow persistence contract required by the agents module.
type Store interface {
	CreateAgentWithDeployment(ctx context.Context, agent AgentRecord, dep DeploymentRecord) error
	// AddDeployment atomically allocates the next monotonic version (or deduplicates if the
	// current latest deployment already has the same Hash) and returns the updated agent,
	// persisted deployment, and whether a new deployment was created.
	AddDeployment(ctx context.Context, dep DeploymentRecord, activate bool) (AgentRecord, DeploymentRecord, bool, error)
	GetAgent(ctx context.Context, idOrName string) (*AgentRecord, error)
	ListAgents(ctx context.Context, nameFilter string, limit int, cursor string) ([]AgentRecord, *string, error)
	SetAgentActiveVersion(ctx context.Context, agentID string, version int) (AgentRecord, error)
	DeleteAgent(ctx context.Context, agentID string, force bool) error
	GetDeployment(ctx context.Context, agentID, deployID string) (*DeploymentRecord, error)
	GetDeploymentByVersion(ctx context.Context, agentID string, version int) (*DeploymentRecord, error)
	ListDeployments(ctx context.Context, agentID string, limit int, cursor string) ([]DeploymentRecord, *string, error)

	ListAgentSecrets(ctx context.Context, agentID string) ([]kit.SealedSecretRecord, error)
	GetAgentSecret(ctx context.Context, agentID, name string) (*kit.SealedSecretRecord, error)
	SetAgentSecret(ctx context.Context, agentID string, sec kit.SealedSecretRecord) error
	DeleteAgentSecret(ctx context.Context, agentID, name string) error
}
