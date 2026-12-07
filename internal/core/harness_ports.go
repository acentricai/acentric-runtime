package core

import (
	"context"
	"encoding/json"
	"time"
)

// MCPServerInfo describes an attached MCP server visible inside `code` mode.
type MCPServerInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// MCPTool describes one tool discovered from an MCP server or agent definition.
type MCPTool struct {
	Name        string         `json:"name"`
	Server      string         `json:"server,omitempty"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema,omitempty"`
}

// MCPClient discovers and invokes tools on remote HTTP MCP servers.
type MCPClient interface {
	ListTools(ctx context.Context, endpoint string, headers map[string]string) ([]MCPTool, error)
	CallTool(ctx context.Context, endpoint string, headers map[string]string, toolName string, args json.RawMessage) (json.RawMessage, error)
}

// SearchResult is one normalized result returned by a fallback search provider.
type SearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// SearchClient executes fallback web search queries (exa, tavily, brave).
type SearchClient interface {
	Search(ctx context.Context, provider string, apiKey string, query string) ([]SearchResult, error)
}

// CodeTool is one tool a `code` script can call, as `tools.<JS>` and as `tools[Name]`.
type CodeTool struct {
	Name        string `json:"name"`
	JS          string `json:"js"`
	Description string `json:"description"`
}

// CodeGlobal is one engine function a script can call. A dotted name such as `store.get` is a
// member of a frozen namespace object. Spread passes all arguments as a JSON array; otherwise
// only the first argument is passed.
type CodeGlobal struct {
	Name   string `json:"name"`
	Spread bool   `json:"spread,omitempty"`
}

// CodeStart is everything a script runs with. Run with the same CodeStart and handed the same
// results in the same order, a script makes the same calls: its clock starts at StartedAt and
// only moves to the `at` of each result it is handed, and its random numbers come from Seed.
type CodeStart struct {
	Script    string
	StartedAt int64 // unix ms
	Seed      uint32
	Tools     []CodeTool
	Globals   []CodeGlobal
	// Timeout is how long, in wall time from now, the script may run before it is stopped.
	Timeout time.Duration
}

// CodeCall is one call a script made, numbered from 1 in the order it made them.
type CodeCall struct {
	ID     int
	Global bool // an engine function (CodeGlobal) rather than a tool
	Name   string
	Args   json.RawMessage // nil when the script passed undefined
}

// CodeOutcome is what a script is told of one of its calls. A nil Value on success is undefined.
type CodeOutcome struct {
	OK      bool            `json:"ok"`
	Value   json.RawMessage `json:"value,omitempty"`
	Message string          `json:"message,omitempty"`
}

// CodeOutput is one thing a script gave besides what it returned: text(), console.*, or image().
type CodeOutput struct {
	Type     string `json:"type"` // "text" or "image"
	Text     string `json:"text,omitempty"`
	Console  bool   `json:"console,omitempty"`
	Data     string `json:"data,omitempty"` // base64, for an image
	MimeType string `json:"mimeType,omitempty"`
}

// Kinds of CodeEnd.ErrKind.
const (
	CodeErrScript  = "script"  // the script threw or rejected
	CodeErrSandbox = "sandbox" // the VM could not run it
	CodeErrTimeout = "timeout"
	CodeErrAborted = "aborted"
)

// CodeEnd is how a script ended.
type CodeEnd struct {
	OK         bool
	Value      json.RawMessage // what it returned, as JSON; nil when it returned undefined
	Output     []CodeOutput
	ErrKind    string
	ErrName    string
	ErrMessage string
	ErrStack   string
}

// CodeRun is one running script.
type CodeRun interface {
	// Deliver hands the script the result of its call id. Results are applied strictly in seq
	// order, from 1; one that arrives early waits for those before it. at is the unix ms the
	// result is dated: the script's clock moves to it.
	Deliver(seq int, at int64, id int, outcome CodeOutcome) error
	// Stop ends the script as aborted.
	Stop()
	// Done is closed once the script has ended.
	Done() <-chan struct{}
	// End is how the script ended, once Done is closed.
	End() CodeEnd
}

// CodeRunner runs `code` scripts in an isolated, deterministic JavaScript VM with no files,
// network, or imports: what a script can reach is the calls it makes, each of which goes to
// onCall. onCall is called in the order the calls are made, from the VM's own goroutine, and
// must not block.
type CodeRunner interface {
	Start(ctx context.Context, req CodeStart, onCall func(CodeCall)) (CodeRun, error)
}
