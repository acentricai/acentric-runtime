// Package machines implements connected machines, Ed25519 enrollment, direct commands/files,
// sandbox providers/accounts/templates/sandboxes, coalesced auto-wake, and idle sleep.
//
// Architectural Law (enforced by tools/lint):
// internal/machines is an independent vertical module. Its root package imports ONLY
// Go stdlib (no database/sql, net/http, os/exec), internal/protocol, and internal/kit.
// Concrete transport/daemon/sandbox adapters live in subpackages (hub, daemon, sandbox, install).
package machines

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// MachineRecord is the persisted representation of a connected host or sandbox machine.
type MachineRecord struct {
	ID             string
	Name           string
	Kind           protocol.MachineKind
	Agents         protocol.MachineAgents
	Enrolled       bool
	PublicKey      []byte // Raw 32-byte Ed25519 public key once enrolled
	EnrolTokenHash string
	EnrolExpiresAt *int64
	Online         bool
	OS             *string
	Arch           *string
	Home           *string
	Hostname       *string
	Version        *string
	Sandbox        *protocol.SandboxDetails
	CreatedAt      int64
	EnrolledAt     *int64
	LastSeenAt     *int64
	LastActivityAt int64
}

// MachineCommandRecord persists direct machine commands (/v1/machines/{machine}/commands).
type MachineCommandRecord struct {
	ID        string
	MachineID string
	Command   string
	Cwd       string
	Timeout   int
	Status    string
	Exit      *int
	StoppedBy string
	RanMs     int64
	Bytes     int64
	Lines     int
	Tail      string
	Log       string
	Error     string
	Images    []protocol.ShownImage
	StartedAt int64
	EndedAt   *int64
}

// SandboxAccountRecord persists a configured sandbox backend account.
type SandboxAccountRecord struct {
	ID           string
	Provider     string
	Name         string
	AccountLabel *string
	Config       map[string]string
	SealedAPIKey []byte
	CreatedAt    int64
}

// SandboxTemplateRecord persists a sandbox template under a sandbox account.
type SandboxTemplateRecord struct {
	ID                 string
	AccountID          string
	Name               string
	Base               bool
	ProviderTemplateID *string
	Script             string
	Status             string
	Output             string
	Error              *string
	CreatedAt          int64
	FinishedAt         *int64
}

// AgentResolver resolves an agent ID or name to its canonical agent ID without coupling
// internal/machines to internal/agents.
type AgentResolver interface {
	ResolveAgentID(ctx context.Context, idOrName string) (string, error)
}

// Store is the narrow persistence contract required by MachineService.
type Store interface {
	CreateMachine(ctx context.Context, m MachineRecord) error
	GetMachine(ctx context.Context, idOrName string) (*MachineRecord, error)
	ListMachines(ctx context.Context, name, kind, accountID string) ([]MachineRecord, error)
	// MachinesOfActors are the machines the actors of the agents that are not archived, or the
	// actors, work on.
	MachinesOfActors(ctx context.Context, agentIDs, actorIDs []string) ([]string, error)
	UpdateMachine(ctx context.Context, m MachineRecord) error
	DeleteMachine(ctx context.Context, id string) error

	NextMachineCommandID(ctx context.Context, machineID string) (string, error)
	CreateMachineCommand(ctx context.Context, c MachineCommandRecord) error
	GetMachineCommand(ctx context.Context, machineID, cmdID string) (*MachineCommandRecord, error)
	ListMachineCommands(ctx context.Context, machineID string, limit int) ([]MachineCommandRecord, error)
	UpdateMachineCommand(ctx context.Context, c MachineCommandRecord) error

	CreateSandboxAccount(ctx context.Context, acc SandboxAccountRecord) error
	GetSandboxAccount(ctx context.Context, idOrName string) (*SandboxAccountRecord, error)
	ListSandboxAccounts(ctx context.Context, provider string) ([]SandboxAccountRecord, error)
	UpdateSandboxAccount(ctx context.Context, acc SandboxAccountRecord) error
	DeleteSandboxAccount(ctx context.Context, id string) error
	CountAccountSandboxes(ctx context.Context, accountID string) (int, error)

	CreateSandboxTemplate(ctx context.Context, tpl SandboxTemplateRecord) error
	GetSandboxTemplate(ctx context.Context, accountID, idOrName string) (*SandboxTemplateRecord, error)
	ListSandboxTemplates(ctx context.Context, accountID string) ([]SandboxTemplateRecord, error)
	UpdateSandboxTemplate(ctx context.Context, tpl SandboxTemplateRecord) error
	DeleteSandboxTemplate(ctx context.Context, accountID, id string) error
}
