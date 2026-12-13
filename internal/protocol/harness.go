package protocol

import "encoding/json"

// TaskKind identifies the execution kind of an actor task.
type TaskKind string

const (
	TaskCode     TaskKind = "code"
	TaskBash     TaskKind = "bash"
	TaskSchedule TaskKind = "schedule"
)

// TaskStatus represents the lifecycle state of an actor task.
type TaskStatus string

const (
	TaskRunning TaskStatus = "running"
	TaskDone    TaskStatus = "done"
	TaskFailed  TaskStatus = "failed"
	TaskStopped TaskStatus = "stopped"
	TaskLost    TaskStatus = "lost"
)

// MediaEnvelopeBytes leaves one MiB of JSON framing around a 50 MiB inline audio URL.
const MediaEnvelopeBytes = 51 << 20

// ContentPart represents one structured text, image, file, audio or video part in messages and tool results.
type ContentPart struct {
	Type       string `json:"type"`                 // "text" | "image" | "file" | "audio" | "video"
	SampleRate int    `json:"sampleRate,omitempty"` // Hz for raw mono PCM
	Text       string `json:"text,omitempty"`
	Blob       string `json:"blob,omitempty"`      // content-addressed actor blob digest
	MediaType  string `json:"mediaType,omitempty"` // e.g. image/png, application/pdf
	Filename   string `json:"filename,omitempty"`
	Data       string `json:"data,omitempty"` // base64 bytes (hydrated for providers or inline from bundle)
	URL        string `json:"url,omitempty"`
}

// Task is the summary resource returned by GET /v1/actors/{actor}/tasks.
type Task struct {
	ID                string     `json:"id"` // s1, b1, t1, ...
	Actor             string     `json:"actor"`
	Kind              TaskKind   `json:"kind"`
	Label             string     `json:"label"`
	Status            TaskStatus `json:"status"`
	Runs              int        `json:"runs,omitempty"`
	MaxRuns           int        `json:"maxRuns,omitempty"`
	NextRunAt         *int64     `json:"nextRunAt,omitempty"`
	ConsecutiveErrors int        `json:"consecutiveErrors,omitempty"`
	Error             string     `json:"error,omitempty"`
	CreatedAt         int64      `json:"createdAt"`
	UpdatedAt         int64      `json:"updatedAt"`
}

// TaskDetail extends Task with its input spec, output result, and captured logs.
type TaskDetail struct {
	Task
	Spec   json.RawMessage `json:"spec,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Logs   string          `json:"logs,omitempty"`
}

// TaskListResponse is returned by GET /v1/actors/{actor}/tasks.
type TaskListResponse struct {
	Items []Task `json:"items"`
}

// AbortResponse is returned by POST /v1/actors/{actor}/abort.
type AbortResponse struct {
	Actor       Actor `json:"actor"`
	Interrupted bool  `json:"interrupted"`
	Tasks       int   `json:"tasks"`
	Agents      int   `json:"agents"`
}

// Compaction describes one non-destructive conversation compaction overlay.
type Compaction struct {
	ID          string            `json:"id"`
	Actor       string            `json:"actor"`
	AtSeq       int64             `json:"atSeq"`
	Kind        CompactionMode    `json:"kind"`
	Replacement []json.RawMessage `json:"replacement"`
	KeepFromSeq int64             `json:"keepFromSeq"`
	CreatedAt   int64             `json:"createdAt"`
}

// CompactionListResponse is returned by GET /v1/actors/{actor}/compactions.
type CompactionListResponse struct {
	Items []Compaction `json:"items"`
}

// CompactResponse is returned by POST /v1/actors/{actor}/compact.
type CompactResponse struct {
	Compacted  bool        `json:"compacted"`
	Compaction *Compaction `json:"compaction,omitempty"`
}

// SearchSettings is returned by GET/PUT /v1/settings/search (never includes apiKey).
type SearchSettings struct {
	Provider  *string `json:"provider"`
	Source    string  `json:"source"` // "api" | "env" | "none"
	UpdatedAt *int64  `json:"updatedAt"`
}

// UpdateSearchSettingsRequest is the body of PUT /v1/settings/search.
type UpdateSearchSettingsRequest struct {
	Provider string `json:"provider"` // "exa" | "tavily"
	APIKey   string `json:"apiKey"`
}
