package core

import (
	"context"
	"encoding/json"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// AuditRecorder is implemented by OpsService so domain services can append immutable audit events.
type AuditRecorder interface {
	RecordAudit(ctx context.Context, p protocol.Principal, action, resType, resID, resName string, details map[string]any)
}

// UsageRecorder is implemented by OpsService so Harness records every model call immutably.
type UsageRecorder interface {
	RecordUsage(ctx context.Context, rec UsageCallRecord) error
}

// UsageFilter filters immutable model call records for GET /v1/usage and GET /v1/usage/calls.
type UsageFilter struct {
	FromMs   *int64
	ToMs     *int64
	Agent    string
	Actor    string
	Root     string
	Account  string
	Provider string
	Model    string
	Kind     string
	Failed   *bool
}

// UsageCallRecord is the persisted immutable model call row.
type UsageCallRecord struct {
	ID          string
	ActorID     string
	RootActorID string
	AgentID     string
	Version     int
	AccountID   string
	Provider    string
	Model       string
	Kind        string
	Failed      bool
	Failure     *protocol.FailureKind
	TotalInput  int64
	Input       int64
	CachedInput int64
	CacheWrite  int64
	Output      int64
	Reasoning   int64
	WebSearches int
	Cost        *float64
	CostSource  *string
	DurationMs  int64
	At          int64
}

// AuditEventRecord is the persisted immutable control-plane audit row.
type AuditEventRecord struct {
	ID        string
	At        int64
	Principal protocol.AuditPrincipal
	Action    string
	Resource  protocol.AuditResource
	Details   json.RawMessage
}

// BackupSettingsRecord stores backup destination config with S3 secrets sealed at rest.
type BackupSettingsRecord struct {
	Destination    string
	LocalDir       string
	S3Endpoint     string
	S3Region       string
	S3Bucket       string
	S3Prefix       string
	S3AccessKeyID  string
	S3SealedSecret []byte
	Cron           string
	TZ             string
	Retention      int
	UpdatedAt      int64
}

// BackupRecord is one persisted backup execution history row.
type BackupRecord struct {
	ID          string
	Destination string
	Location    string
	Status      string
	SizeBytes   int64
	SHA256      string
	Error       *string
	StartedAt   int64
	FinishedAt  *int64
}

// UpdateStateRecord caches release feed results and any pending update request.
type UpdateStateRecord struct {
	CheckedAt *int64
	Releases  []protocol.ReleaseInfo
	Request   *protocol.UpdateRequestRecord
}

// BackupDestConfig carries unsealed backup destination parameters into BackupExecutor.
type BackupDestConfig struct {
	Destination   string
	LocalDir      string
	S3Endpoint    string
	S3Region      string
	S3Bucket      string
	S3Prefix      string
	S3AccessKeyID string
	S3SecretKey   protocol.Secret
}

// BackupArtifact describes a completed backup archive written to a destination.
type BackupArtifact struct {
	Location  string
	SizeBytes int64
	SHA256    string
}

// BackupExecutor verifies destination writability and executes consistent DB + blob archives.
type BackupExecutor interface {
	Verify(ctx context.Context, dest BackupDestConfig) error
	Run(ctx context.Context, backupID string, dest BackupDestConfig) (BackupArtifact, error)
}

// BackupDeleter is optionally implemented by BackupExecutor to prune excess archives beyond retention.
type BackupDeleter interface {
	Delete(ctx context.Context, dest BackupDestConfig, location string) error
}

// ReleaseFeed fetches available server releases for a release channel.
type ReleaseFeed interface {
	Fetch(ctx context.Context, channel string) ([]protocol.ReleaseInfo, error)
}

// MachineBinaryProvider serves bundled acentric-machine binaries and SHA-256 digests.
type MachineBinaryProvider interface {
	GetBinary(osName, arch string) (data []byte, sha256Hex string, err error)
}
