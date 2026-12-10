package kit

import (
	"context"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// BlobStore persists content-addressed binary payloads (attachments, screenshots, bundles).
// Default implementation: local filesystem. Scaled implementation: S3/R2.
type BlobStore interface {
	Put(ctx context.Context, data []byte) (digest string, err error)
	Get(ctx context.Context, digest string) ([]byte, error)
	Delete(ctx context.Context, digest string) error
}

// EventBus fans out live runtime events (actor messages, status updates) to subscribers.
// Default implementation: in-memory. Scaled implementation: Postgres LISTEN/NOTIFY or Redis.
type EventBus interface {
	Publish(ctx context.Context, topic string, payload []byte) error
	Subscribe(ctx context.Context, topic string) (<-chan []byte, func(), error)
}

// AuditRecorder appends immutable control-plane audit events across modules.
type AuditRecorder interface {
	RecordAudit(ctx context.Context, p protocol.Principal, action, resType, resID, resName string, details map[string]any)
}

// UsageRecorder records immutable model call metering records from the engine.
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

// MachineBinaryProvider serves bundled acentric-machine binaries and SHA-256 digests.
type MachineBinaryProvider interface {
	GetBinary(osName, arch string) (data []byte, sha256Hex string, err error)
}

// StorageBackend identifies the persistence mode of an acentric-server instance.
type StorageBackend string

const (
	StorageSQLite   StorageBackend = "sqlite"
	StoragePostgres StorageBackend = "postgres"
)

// ParseFeatureToggle interprets common boolean/on-off environment flag values ("on", "true", "1", "yes").
func ParseFeatureToggle(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "1", "yes":
		return true
	default:
		return false
	}
}
