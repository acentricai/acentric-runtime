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
	CachedInput int64        `json:"cachedInput"`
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
	CachedInput int64    `json:"cachedInput"`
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

// BackupLocalConfig configures local filesystem backup archives.
type BackupLocalConfig struct {
	Dir string `json:"dir"`
}

// BackupS3Config configures S3-compatible object storage backups (never returns SecretAccessKey).
type BackupS3Config struct {
	Endpoint        string `json:"endpoint,omitempty"`
	Region          string `json:"region,omitempty"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix,omitempty"`
	AccessKeyID     string `json:"accessKeyId,omitempty"`
	HasSecretKey    bool   `json:"hasSecretKey,omitempty"`
	SecretAccessKey string `json:"secretAccessKey,omitempty"` // write-only on PUT
}

// BackupSettings is returned by GET/PUT /v1/backups/settings.
type BackupSettings struct {
	Destination string             `json:"destination"` // "none" | "local" | "s3"
	Local       *BackupLocalConfig `json:"local,omitempty"`
	S3          *BackupS3Config    `json:"s3,omitempty"`
	Cron        string             `json:"cron,omitempty"`
	TZ          string             `json:"tz,omitempty"`
	Retention   int                `json:"retention,omitempty"`
	UpdatedAt   *int64             `json:"updatedAt"`
}

// UpdateBackupSettingsRequest is the body of PUT /v1/backups/settings.
type UpdateBackupSettingsRequest struct {
	Destination string             `json:"destination"` // "none" | "local" | "s3"
	Local       *BackupLocalConfig `json:"local,omitempty"`
	S3          *BackupS3Config    `json:"s3,omitempty"`
	Cron        string             `json:"cron,omitempty"`
	TZ          string             `json:"tz,omitempty"`
	Retention   int                `json:"retention,omitempty"`
}

// Backup records one completed or failed backup snapshot.
type Backup struct {
	ID          string  `json:"id"`
	Destination string  `json:"destination"`
	Location    string  `json:"location"`
	Status      string  `json:"status"` // "ok" | "failed"
	SizeBytes   int64   `json:"sizeBytes"`
	SHA256      string  `json:"sha256,omitempty"`
	Error       *string `json:"error,omitempty"`
	StartedAt   int64   `json:"startedAt"`
	FinishedAt  *int64  `json:"finishedAt"`
}

// BackupsResponse is returned by GET /v1/backups.
type BackupsResponse struct {
	Items []Backup `json:"items"`
	Last  *Backup  `json:"last"`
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
