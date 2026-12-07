package core

import (
	"context"
	"encoding/json"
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

// CodeHost exposes actor tools, MCPs, durable store, and prior task results to `code` mode JS.
type CodeHost interface {
	CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)
	ListServers(ctx context.Context) ([]MCPServerInfo, error)
	SearchTools(ctx context.Context, query string, server string, limit int) ([]MCPTool, error)
	DescribeTool(ctx context.Context, name string) (*MCPTool, error)
	StoreGet(ctx context.Context, key string) (json.RawMessage, bool, error)
	StoreSet(ctx context.Context, key string, value json.RawMessage) error
	StoreDelete(ctx context.Context, key string) error
	StoreList(ctx context.Context) ([]string, error)
	ResultOf(ctx context.Context, taskID string) (json.RawMessage, error)
	LogsOf(ctx context.Context, taskID string) (string, error)
}

// CodeResult holds the return value and captured console logs from one `code` execution.
type CodeResult struct {
	Value   json.RawMessage
	HasVal  bool
	IsFalsy bool // true when script returned null, undefined, or false
	Logs    string
}

// CodeRunner executes isolated `code` mode JavaScript scripts for `machine: false` actors.
type CodeRunner interface {
	Run(ctx context.Context, script string, host CodeHost) (CodeResult, error)
}
