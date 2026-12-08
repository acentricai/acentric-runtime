package protocol

import "encoding/json"

// --- Usage & Live Stats ---

// UsageCall is one immutable recorded model call (turn or compaction, answered or failed).
type UsageCall struct {
	ID          string       `json:"id"`
	Actor       string       `json:"actor"`
	Root        string       `json:"root"`
	Agent       string       `json:"agent"`
	Version     int          `json:"version"`
	Account     string       `json:"account"`
	Provider    string       `json:"provider"`
	Model       string       `json:"model"`
	Kind        string       `json:"kind"` // "turn" | "compaction"
	Failed      bool         `json:"failed"`
	Failure     *FailureKind `json:"failure,omitempty"`
	TotalInput  int64        `json:"totalInput"`
	Input       int64        `json:"input"`
	CacheRead   int64        `json:"cacheRead"`
	CacheWrite  int64        `json:"cacheWrite"`
	Output      int64        `json:"output"`
	Reasoning   int64        `json:"reasoning"`
	WebSearches int          `json:"webSearches"`
	Cost        *float64     `json:"cost"`
	CostSource  *string      `json:"costSource"` // "reported" | "estimated" | null
	DurationMs  int64        `json:"durationMs"`
	At          int64        `json:"at"`
}

// UsageTotals aggregates call counts, tokens, cost, and latency.
type UsageTotals struct {
	Calls       int64    `json:"calls"`
	FailedCalls int64    `json:"failedCalls"`
	TotalInput  int64    `json:"totalInput"`
	Input       int64    `json:"input"`
	CacheRead   int64    `json:"cacheRead"`
	CacheWrite  int64    `json:"cacheWrite"`
	Output      int64    `json:"output"`
	Reasoning   int64    `json:"reasoning"`
	WebSearches int64    `json:"webSearches"`
	Cost        *float64 `json:"cost"`
	DurationMs  int64    `json:"durationMs"`
}

// UsageGroup represents one bucket in a grouped UsageReport.
type UsageGroup struct {
	Key    string       `json:"key"`
	Totals UsageTotals  `json:"totals"`
	Splits []UsageGroup `json:"splits,omitempty"`
}

// UsageReport is returned by GET /v1/usage and GET /v1/actors/{actor}/usage.
type UsageReport struct {
	Totals UsageTotals  `json:"totals"`
	By     string       `json:"by,omitempty"`
	Split  string       `json:"split,omitempty"`
	Groups []UsageGroup `json:"groups,omitempty"`
}

// UsageCallListResponse is returned by GET /v1/usage/calls.
type UsageCallListResponse struct {
	Items      []UsageCall `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

// ActorCounts holds live actor counts by status.
type ActorCounts struct {
	Working  int `json:"working"`
	Idle     int `json:"idle"`
	Archived int `json:"archived"`
	Total    int `json:"total"`
}

// AgentActorCounts pairs an agent with its live actor counts.
type AgentActorCounts struct {
	Agent  string      `json:"agent"`
	Counts ActorCounts `json:"counts"`
}

// TaskCounts holds currently running task counts by kind.
type TaskCounts struct {
	Bash     int `json:"bash"`
	Code     int `json:"code"`
	Schedule int `json:"schedule"`
	Total    int `json:"total"`
}

// MachineStatusCounts holds online/total counts for one machine kind.
type MachineStatusCounts struct {
	Online int `json:"online"`
	Total  int `json:"total"`
}

// EngineMachineCounts breaks down connected vs sandbox machines.
type EngineMachineCounts struct {
	Connected MachineStatusCounts `json:"connected"`
	Sandbox   MachineStatusCounts `json:"sandbox"`
}

// EngineStats is returned by GET /v1/stats.
type EngineStats struct {
	Version  string              `json:"version"`
	Channel  string              `json:"channel"`
	UptimeMs int64               `json:"uptimeMs"`
	Actors   ActorCounts         `json:"actors"`
	ByAgent  []AgentActorCounts  `json:"byAgent"`
	Tasks    TaskCounts          `json:"tasks"`
	Machines EngineMachineCounts `json:"machines"`
}

// --- Audit Log ---

// AuditPrincipal identifies who performed an audited control-plane mutation.
type AuditPrincipal struct {
	Kind  PrincipalKind `json:"kind"`
	ID    string        `json:"id,omitempty"`
	Email string        `json:"email,omitempty"`
	Name  string        `json:"name,omitempty"`
}

// AuditResource identifies the target of an audited control-plane mutation.
type AuditResource struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// AuditEvent is one immutable control-plane mutation log entry.
type AuditEvent struct {
	ID        string          `json:"id"`
	At        int64           `json:"at"`
	Principal AuditPrincipal  `json:"principal"`
	Action    string          `json:"action"`
	Resource  AuditResource   `json:"resource"`
	Details   json.RawMessage `json:"details,omitempty"`
}

// AuditEventListResponse is returned by GET /v1/audit-events.
type AuditEventListResponse struct {
	Items      []AuditEvent `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

// --- Backups ---
//
// The server's own backups: where they go, how often, what became of the last, and those there
// are, on the server and in the bucket they are copied to. A backup is not read through the API:
// it has every conversation and every sealed secret in it, and is had by whoever runs the
// server, from its folder or its bucket.

// BackupKind is why a backup was taken: every so often, before a new version changed the
// database, or when asked for.
type BackupKind string

const (
	BackupScheduled     BackupKind = "scheduled"
	BackupBeforeUpgrade BackupKind = "before-upgrade"
	BackupManual        BackupKind = "manual"
)

// How often one may be taken, at the most and the least, and how many of each kind kept.
const (
	BackupEveryLeastMs int64 = 600_000
	BackupEveryMostMs  int64 = 365 * 86_400_000
	BackupKeepLeast          = 1
	BackupKeepMost           = 1000
)

// Backup is one backup there is.
type Backup struct {
	// Name is its file's name, in the backups' folder.
	Name string     `json:"name"`
	Kind BackupKind `json:"kind"`
	// Version is the version that took it: for one before an upgrade, the version it was
	// upgraded to.
	Version   string `json:"version"`
	CreatedAt int64  `json:"createdAt"`
	Bytes     int64  `json:"bytes"`
	// OnServer is whether it is in the folder on the server.
	OnServer bool `json:"onServer"`
	// InBucket is whether it is in the bucket backups are copied to.
	InBucket bool `json:"inBucket"`
}

// BackupBucketState is the bucket each backup is copied to as well, and what went wrong listing
// it, when something did.
type BackupBucketState struct {
	URL   string  `json:"url"`
	Error *string `json:"error"`
}

// LastBackup is what became of the last backup taken since the server started: Name when it
// was made, Error when it failed.
type LastBackup struct {
	OK    bool    `json:"ok"`
	At    int64   `json:"at"`
	Name  *string `json:"name,omitempty"`
	Error *string `json:"error,omitempty"`
}

// Backups is returned by GET /v1/backups.
type Backups struct {
	// Dir is the folder they go in, on the server.
	Dir string `json:"dir"`
	// SameDisk is whether that is the disk of what they back up: they are lost with it.
	SameDisk bool               `json:"sameDisk"`
	Bucket   *BackupBucketState `json:"bucket"`
	EveryMs  int64              `json:"everyMs"`
	Keep     int                `json:"keep"`
	// Next is when the next is taken.
	Next *int64      `json:"next"`
	Last *LastBackup `json:"last"`
	// Items are those there are, newest first.
	Items []Backup `json:"items"`
}

// BackupBucket is the bucket each backup is copied to as well. Never its secret.
type BackupBucket struct {
	URL string `json:"url"`
	// Endpoint is where a store that is not S3 is reached. Null for S3.
	Endpoint *string `json:"endpoint"`
	Region   *string `json:"region"`
	// AccessKeyID is the access key it is reached with. Null for the environment's own
	// credentials.
	AccessKeyID *string `json:"accessKeyId"`
}

// BackupSettings is returned by GET and PUT /v1/backups/settings.
type BackupSettings struct {
	// Source is where they come from: "environment", its ACENTRIC_BACKUP_*, until they are set
	// through the API, and "api" from then on.
	Source  string `json:"source"`
	Enabled bool   `json:"enabled"`
	EveryMs int64  `json:"everyMs"`
	Keep    int    `json:"keep"`
	// Dir is the folder they go in, on the server: set in the environment only.
	Dir    string        `json:"dir"`
	Bucket *BackupBucket `json:"bucket"`
	// ChangedAt is when they were set through the API. Null for the environment's.
	ChangedAt *int64 `json:"changedAt"`
}

// SetBackupBucket is the bucket asked for in PUT /v1/backups/settings.
type SetBackupBucket struct {
	// URL is the bucket and the folder in it: s3://bucket/folder.
	URL         string  `json:"url"`
	Endpoint    *string `json:"endpoint,omitempty"`
	Region      *string `json:"region,omitempty"`
	AccessKeyID string  `json:"accessKeyId"`
	// SecretAccessKey is absent to keep the one set before, for the same access key.
	SecretAccessKey *string `json:"secretAccessKey,omitempty"`
}

// SetBackupSettingsRequest is the body of PUT /v1/backups/settings.
type SetBackupSettingsRequest struct {
	Enabled bool  `json:"enabled"`
	EveryMs int64 `json:"everyMs"`
	Keep    int   `json:"keep"`
	// Bucket is checked first, by writing to it: null for none.
	Bucket *SetBackupBucket `json:"bucket"`
}

// --- Self-Updates ---

// ReleaseInfo describes one available server release from the release feed.
type ReleaseInfo struct {
	Version     string `json:"version"`
	Channel     string `json:"channel"`
	Notes       string `json:"notes,omitempty"`
	PublishedAt int64  `json:"publishedAt"`
}

// UpdateRequestRecord describes a pending server update request.
type UpdateRequestRecord struct {
	Version     string `json:"version"`
	RequestedAt int64  `json:"requestedAt"`
	ScheduledAt *int64 `json:"scheduledAt,omitempty"`
	Status      string `json:"status"` // "pending" | "applying"
}

// UpdaterStatus reports live state written by the external updater sidecar ([SRV-029]).
type UpdaterStatus struct {
	State     string  `json:"state"` // idle | downloading | downloaded | waiting | updating | done | failed | cancelled
	Version   *string `json:"version"`
	At        *int64  `json:"at"`
	Error     *string `json:"error"`
	ChangedAt *int64  `json:"changedAt"`
}

// UpdatesResponse is returned by GET /v1/updates, POST /v1/updates/request, and DELETE /v1/updates/request.
type UpdatesResponse struct {
	Version   string `json:"version"`
	Channel   string `json:"channel"`
	CheckedAt *int64 `json:"checkedAt"`
	// Check is whether the releases are read: "off" (ACENTRIC_UPDATE_CHECK=off), "ok", or
	// "failed" with Error, when they could not be read the last time they were asked for.
	Check    string               `json:"check"`
	Error    *string              `json:"error"`
	Releases []ReleaseInfo        `json:"releases"`
	Request  *UpdateRequestRecord `json:"request"`
	Updater  *UpdaterStatus       `json:"updater,omitempty"`
}

// RequestUpdateBody is the body of POST /v1/updates/request.
type RequestUpdateBody struct {
	Version     string `json:"version"`
	ScheduledAt *int64 `json:"scheduledAt,omitempty"`
}

// MachineUpdate reports the outcome of upgrading one connected or sandbox machine daemon.
type MachineUpdate struct {
	Machine     string  `json:"machine"`
	Name        string  `json:"name"`
	FromVersion string  `json:"fromVersion,omitempty"`
	ToVersion   string  `json:"toVersion"`
	Status      string  `json:"status"` // "upgraded" | "current" | "offline" | "failed"
	Error       *string `json:"error,omitempty"`
}

// BulkMachineUpgradeResponse is returned by POST /v1/machines/upgrade.
type BulkMachineUpgradeResponse struct {
	Items []MachineUpdate `json:"items"`
}
