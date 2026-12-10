package core

import (
	"context"
	"encoding/json"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Shared cross-cutting ops ports re-exported from internal/kit during modular extraction.
type (
	AuditRecorder         = kit.AuditRecorder
	UsageRecorder         = kit.UsageRecorder
	UsageFilter           = kit.UsageFilter
	UsageCallRecord       = kit.UsageCallRecord
	MachineBinaryProvider = kit.MachineBinaryProvider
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
