// Package ops implements usage metering & aggregation, live engine stats,
// immutable audit logging, data retention sweeps, self-updates, server settings,
// Prometheus metrics, file locking, and master-key resealing as an independent vertical module.
//
// Architectural Law (enforced by tools/lint):
// internal/ops may ONLY import Go stdlib, internal/protocol, and internal/kit.
package ops

import (
	"context"
	"encoding/json"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// AuditEventRecord is the persisted immutable control-plane audit row.
type AuditEventRecord struct {
	ID        string
	At        int64
	Principal protocol.AuditPrincipal
	Action    string
	Resource  protocol.AuditResource
	Details   json.RawMessage
}

// UpdateStateRecord caches release feed results and any pending update request.
type UpdateStateRecord struct {
	CheckedAt *int64
	Releases  []protocol.ReleaseInfo
	Request   *protocol.UpdateRequestRecord
}

// ServerSettingRecord stores a server-level setting with optional sealed secret payload.
type ServerSettingRecord struct {
	Key          string
	ValueJSON    []byte
	SealedSecret []byte
	UpdatedAt    int64
}

// BackupSettingsRecord is how the server backs itself up, as set through the API ([SRV-019]):
// in place of the environment's from then on.
type BackupSettingsRecord struct {
	Enabled bool
	EveryMs int64
	Keep    int
	// Bucket is the bucket each backup is copied to as well: nil for none.
	Bucket    *BackupBucketRecord
	ChangedAt int64
	// ChangedBy is the ID of the key that set them, or "" for the owner's session.
	ChangedBy string
}

// BackupBucketRecord is a bucket backups are copied to, its secret sealed.
type BackupBucketRecord struct {
	URL         string
	Endpoint    string
	Region      string
	AccessKeyID string
	Secret      []byte
}

// BackupSettingsStore persists API-configured backup settings.
type BackupSettingsStore interface {
	GetBackupSettings(ctx context.Context) (*BackupSettingsRecord, error)
	PutBackupSettings(ctx context.Context, rec BackupSettingsRecord) error
}

// ReleaseFeed fetches available server releases for a release channel.
type ReleaseFeed interface {
	Fetch(ctx context.Context, channel string) ([]protocol.ReleaseInfo, error)
}

// UpdaterBridge coordinates update requests and live status with an external updater sidecar ([SRV-029]).
type UpdaterBridge interface {
	Status() *protocol.UpdaterStatus
	WriteRequest(req protocol.UpdateRequestRecord) error
	CancelRequest() error
}

// MachineOnlineChecker reports whether a machine daemon currently has an active connection.
type MachineOnlineChecker interface {
	IsOnline(machineID string) bool
}

// ResealStore re-encrypts every sealed value in persistence in a single atomic transaction.
type ResealStore interface {
	ResealAll(ctx context.Context, oldSealer, newSealer kit.Sealer) (int, error)
}

// ActorRef is the minimal actor summary read by ops for usage scoping and live stats.
type ActorRef struct {
	ID      string
	AgentID string
	Status  protocol.ActorStatus
}

// AgentRef is the minimal agent summary read by ops for usage filtering and live stats.
type AgentRef struct {
	ID   string
	Name string
}

// MachineRef is the minimal machine summary read by ops for live stats.
type MachineRef struct {
	ID     string
	Kind   protocol.MachineKind
	Online bool
}

// SettingsStore is the narrow persistence contract required by SettingsService.
type SettingsStore interface {
	GetServerSetting(ctx context.Context, key string) (*ServerSettingRecord, error)
	PutServerSetting(ctx context.Context, rec ServerSettingRecord) error
	DeleteServerSetting(ctx context.Context, key string) error
}

// Store is the narrow persistence contract required by OpsService.
type Store interface {
	RecordUsageCall(ctx context.Context, rec kit.UsageCallRecord) error
	ListUsageCalls(ctx context.Context, filter kit.UsageFilter, limit int, cursor string) ([]kit.UsageCallRecord, *string, error)
	CountRunningTasksByKind(ctx context.Context) (protocol.TaskCounts, error)
	AppendAuditEvent(ctx context.Context, rec AuditEventRecord) error
	ListAuditEvents(ctx context.Context, action, resource string, limit int, cursor string) ([]AuditEventRecord, *string, error)
	GetUpdateState(ctx context.Context) (*UpdateStateRecord, error)
	PutUpdateState(ctx context.Context, rec UpdateStateRecord) error

	DeleteExpiredSessions(ctx context.Context, nowMs int64) (int, error)
	ListArchivedActorsBefore(ctx context.Context, beforeMs int64, limit int) ([]string, error)
	PruneAuditEventsBefore(ctx context.Context, beforeMs int64, limit int) (int, error)
	PruneUsageCallsBefore(ctx context.Context, beforeMs int64, limit int) (int, error)
	ReclaimSpace(ctx context.Context) error
	DeleteActor(ctx context.Context, id string) error

	// Read-only cross-domain summaries for stats and usage filter/scope resolution.
	OpsLookupActor(ctx context.Context, id string) (*ActorRef, error)
	OpsLookupAgent(ctx context.Context, idOrName string) (*AgentRef, error)
	OpsResolveAccountByName(ctx context.Context, name string) (string, error)
	OpsListAgents(ctx context.Context) ([]AgentRef, error)
	OpsListActors(ctx context.Context) ([]ActorRef, error)
	OpsListMachines(ctx context.Context) ([]MachineRef, error)
}
