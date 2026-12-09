package core

import (
	"context"
	"encoding/json"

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
	// ParentCall is the call of its parent's that spawned it.
	ParentCall *string
	Status     protocol.ActorStatus
	LastTurn   *protocol.TurnEnd
	Epoch      int64
	CreatedAt  int64
	ArchivedAt *int64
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
	ID      string
	ActorID string
	Type    string
	Payload []byte
	// Content is what the agent's handler made of Payload as it was sent ([ACT-010]), as
	// {text, parts}: what the actor reads. None for the engine's own inputs.
	Content     []byte
	ExternalID  *string
	Status      string // "pending" | "delivered" | "quiet"
	CreatedAt   int64
	DeliveredAt *int64
}

// PendingToolCallRecord persists an owed tool call BEFORE execution for crash recovery.
type PendingToolCallRecord struct {
	ActorID   string
	CallID    string
	ToolName  string
	ArgsJSON  []byte
	RetrySafe bool
	Ordinal   int
	// ResultJSON is the call's result, once it finished: stored before the other calls of its
	// answer finish, so that a restart runs again none that had.
	ResultJSON []byte
}

// ActorTurnRecord is what a turn keeps beyond its conversation: where it started, and how many
// times a restart found its call of the model owed.
type ActorTurnRecord struct {
	ActorID  string
	StartSeq int64
	CutOffs  int
}

// TaskRecord persists a background code/bash task or schedule (s1, b1, t1...).
type TaskRecord struct {
	ID                string
	ActorID           string
	Kind              protocol.TaskKind
	Label             string
	Status            protocol.TaskStatus
	SpecJSON          []byte
	ResultJSON        []byte
	Logs              string
	Error             string
	Runs              int
	MaxRuns           int
	NextRunAt         *int64
	ConsecutiveErrors int
	CreatedAt         int64
	UpdatedAt         int64
}

// CodeScriptRecord is what a `code` script runs with, stored before it first runs, so that after
// an engine restart it runs again exactly as it did ([HAR-026]). Key is the task ID of a `code`
// call ("s3") or "<schedule>/r<run>" for one run of a scheduled script. CallID is the model's tool
// call that started it, when one did.
type CodeScriptRecord struct {
	ActorID   string
	Key       string
	CallID    string
	StartedAt int64
	Seed      uint32
	Catalog   json.RawMessage
}

// CodeCallRecord is one call a script made, stored before it is made, and its result, stored with
// its place (DoneSeq, from 1) among the script's results once it has one. DoneSeq is 0 until then.
type CodeCallRecord struct {
	ID        int
	Name      string
	Args      string // JSON of the arguments, "null" when there were none
	RetrySafe bool
	StartedAt int64
	DoneSeq   int
	DoneAt    int64
	Outcome   json.RawMessage
}

// CompactionRecord persists one non-destructive conversation compaction overlay.
type CompactionRecord struct {
	ID          string
	ActorID     string
	AtSeq       int64
	Kind        protocol.CompactionKind
	Replacement []json.RawMessage
	KeepFromSeq int64
	CreatedAt   int64
	// Provider and Account made it. A native ("older" or "all") compaction is sent as it is
	// only to the same provider and account. Empty for a record made before they were kept.
	Provider string
	Account  string
}

// ReasoningRecord is what an actor's last model call was sent, for deciding which reasoning
// its next call may be sent back ([HAR-023]): the provider, account and prompt fingerprint
// (instructions and tools) of that call, and the watermark before which stored answers are
// sent without their reasoning. ReasoningFrom only ever grows.
type ReasoningRecord struct {
	ActorID       string
	Provider      string
	Account       string
	Fingerprint   string
	ReasoningFrom int64
	// Sent is the reasoning level the actor's calls go on being sent with, where its level was
	// changed by a message in its conversation ([HAR-033]): the request's own stays what it was,
	// so that what the provider keeps of the conversation stays good. Empty when its calls are
	// sent with the actor's own level.
	Sent protocol.Reasoning
	// Tools is the tools the actor's calls go on being sent with, as JSON, where its model takes
	// a change of tools in its conversation: tools added since are said in the conversation,
	// and those taken away left out of what it may call. Empty when its calls are sent with its
	// own.
	Tools string
}

// ServerSettingRecord stores a server-level setting with optional sealed secret payload.
type ServerSettingRecord struct {
	Key          string
	ValueJSON    []byte
	SealedSecret []byte
	UpdatedAt    int64
}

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
	Source             protocol.SandboxTemplateSource
	Status             string
	Output             string
	Error              *string
	CreatedAt          int64
	FinishedAt         *int64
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
	FindActorInput(ctx context.Context, actorID, externalID string) (ActorInputRecord, error)
	ListActorInputs(ctx context.Context, actorID string, pendingOnly bool, limit int, cursor string) ([]ActorInputRecord, *string, error)
	DrainPendingInputs(ctx context.Context, actorID string, deliveredAt int64) ([]ActorInputRecord, error)
	MarkPendingInputsQuiet(ctx context.Context, actorID string) (int, error)
	CountPendingInputs(ctx context.Context, actorID string) (int, error)

	AppendMessage(ctx context.Context, actorID, role string, data []byte, createdAt int64) (protocol.ConversationEntry, error)
	ListMessages(ctx context.Context, actorID string, afterSeq, beforeSeq int64, asc bool, limit int) ([]protocol.ConversationEntry, *string, error)

	SetActorStoreKV(ctx context.Context, actorID, key string, value []byte, updatedAt int64) error
	DeleteActorStoreKV(ctx context.Context, actorID, key string) error
	ListActorStoreKV(ctx context.Context, actorID, keyFilter string) ([]protocol.StoreEntry, error)
	ActorStoreTotalBytes(ctx context.Context, actorID string) (int64, error)

	LinkActorBlob(ctx context.Context, actorID, digest, mediaType string, size int64) error
	HasActorBlob(ctx context.Context, actorID, digest string) (string, bool, error)

	// Pending Tool Calls & Boot Recovery (Crash Recovery)
	SavePendingToolCalls(ctx context.Context, actorID string, calls []PendingToolCallRecord) error
	ListPendingToolCalls(ctx context.Context, actorID string) ([]PendingToolCallRecord, error)
	DeletePendingToolCall(ctx context.Context, actorID, callID string) error
	ClearPendingToolCalls(ctx context.Context, actorID string) error
	SetPendingToolCallResult(ctx context.Context, actorID, callID string, result []byte) error

	// The turn under way: ErrNotFound when there is none.
	GetActorTurn(ctx context.Context, actorID string) (ActorTurnRecord, error)
	PutActorTurn(ctx context.Context, turn ActorTurnRecord) error
	// LeaveOutMessages marks the actor's entries from fromSeq on as kept, and never sent to the model.
	LeaveOutMessages(ctx context.Context, actorID string, fromSeq int64) error
	ListUnfinishedActorIDs(ctx context.Context) ([]string, error)
	MarkActorStopping(ctx context.Context, actorID string, createdAt int64) error
	ClearActorStopping(ctx context.Context, actorID string) error
	ListStoppingActorIDs(ctx context.Context) ([]string, error)

	// Tasks & Schedules
	NextTaskID(ctx context.Context, actorID, prefix string) (string, error)
	CreateTask(ctx context.Context, task TaskRecord) error
	GetTask(ctx context.Context, actorID, taskID string) (*TaskRecord, error)
	ListTasks(ctx context.Context, actorID string, runningOnly bool) ([]TaskRecord, error)
	ListRunningDetachedTasks(ctx context.Context) ([]TaskRecord, error)
	UpdateTask(ctx context.Context, task TaskRecord) error
	ListDueSchedules(ctx context.Context, nowMs int64) ([]TaskRecord, error)

	// Code scripts: what each running `code` script runs with, and its calls, for replay ([HAR-026]).
	StartCodeScript(ctx context.Context, rec CodeScriptRecord) error
	GetCodeScript(ctx context.Context, actorID, key string) (*CodeScriptRecord, error)
	FindCodeScriptByCall(ctx context.Context, actorID, callID string) (*CodeScriptRecord, error)
	// EndCodeScript lets go of a script's journal once its task has its end: its calls go, and
	// what is kept is only which call started it, so a turn that still owes that call finds it.
	EndCodeScript(ctx context.Context, actorID, key string) error
	DeleteCodeScript(ctx context.Context, actorID, key string) error
	AddCodeCall(ctx context.Context, actorID, key string, call CodeCallRecord) error
	FinishCodeCall(ctx context.Context, actorID, key string, id, seq int, at int64, outcome json.RawMessage) error
	ListCodeCalls(ctx context.Context, actorID, key string) ([]CodeCallRecord, error)

	// Compactions
	CreateCompaction(ctx context.Context, comp CompactionRecord) error
	LatestCompaction(ctx context.Context, actorID string) (*CompactionRecord, error)
	ListCompactions(ctx context.Context, actorID string) ([]CompactionRecord, error)

	// Reasoning watermark ([HAR-023]). GetActorReasoning returns ErrNotFound for an actor that
	// has none yet.
	GetActorReasoning(ctx context.Context, actorID string) (*ReasoningRecord, error)
	PutActorReasoning(ctx context.Context, rec ReasoningRecord) error

	// Session logs: what a provider that keeps a session of its own writes of an actor's
	// session, in named streams of JSON entries, kept in order. See SessionLog.
	ReadSessionLog(ctx context.Context, actorID, stream string) ([]json.RawMessage, error)
	AppendSessionLog(ctx context.Context, actorID, stream string, entries []json.RawMessage) error
	ReplaceSessionLog(ctx context.Context, actorID, stream string, entries []json.RawMessage) error
	SessionLogStreams(ctx context.Context, actorID string) ([]string, error)
	ClearSessionLog(ctx context.Context, actorID string) error

	// Server Settings
	GetServerSetting(ctx context.Context, key string) (*ServerSettingRecord, error)
	PutServerSetting(ctx context.Context, rec ServerSettingRecord) error
	DeleteServerSetting(ctx context.Context, key string) error

	// Machines, Commands, Sandbox Accounts & Templates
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

	// Usage, Stats, Audit, Backups & Updates
	RecordUsageCall(ctx context.Context, rec UsageCallRecord) error
	ListUsageCalls(ctx context.Context, filter UsageFilter, limit int, cursor string) ([]UsageCallRecord, *string, error)
	CountRunningTasksByKind(ctx context.Context) (protocol.TaskCounts, error)
	AppendAuditEvent(ctx context.Context, rec AuditEventRecord) error
	ListAuditEvents(ctx context.Context, action, resource string, limit int, cursor string) ([]AuditEventRecord, *string, error)
	GetBackupSettings(ctx context.Context) (*BackupSettingsRecord, error)
	PutBackupSettings(ctx context.Context, rec BackupSettingsRecord) error
	GetUpdateState(ctx context.Context) (*UpdateStateRecord, error)
	PutUpdateState(ctx context.Context, rec UpdateStateRecord) error

	// Retention & master key rotation ([SRV-026], [SRV-027])
	DeleteExpiredSessions(ctx context.Context, nowMs int64) (int, error)
	ListArchivedActorsBefore(ctx context.Context, beforeMs int64, limit int) ([]string, error)
	PruneAuditEventsBefore(ctx context.Context, beforeMs int64, limit int) (int, error)
	PruneUsageCallsBefore(ctx context.Context, beforeMs int64, limit int) (int, error)
	ReclaimSpace(ctx context.Context) error
	ResealAll(ctx context.Context, oldSealer, newSealer Sealer) (int, error)
}
