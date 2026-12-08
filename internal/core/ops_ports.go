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
	CacheRead   int64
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

// UpdateStateRecord caches release feed results and any pending update request.
type UpdateStateRecord struct {
	CheckedAt *int64
	Releases  []protocol.ReleaseInfo
	Request   *protocol.UpdateRequestRecord
}

// ReleaseFeed fetches available server releases for a release channel.
type ReleaseFeed interface {
	Fetch(ctx context.Context, channel string) ([]protocol.ReleaseInfo, error)
}

// MachineBinaryProvider serves bundled acentric-machine binaries and SHA-256 digests.
type MachineBinaryProvider interface {
	GetBinary(osName, arch string) (data []byte, sha256Hex string, err error)
}
