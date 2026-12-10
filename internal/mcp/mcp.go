// Package mcp defines Acentric's remote MCP tool discovery/invocation contracts
// and provides a Streamable HTTP JSON-RPC 2.0 client with optional SSRF egress blocking.
//
// Architectural Law (enforced by tools/lint):
// internal/mcp is an independent module and may import ONLY Go stdlib,
// internal/protocol, and internal/kit.
package mcp

import (
	"context"
	"encoding/json"
)

// ServerInfo describes an attached MCP server visible inside `code` mode.
type ServerInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Tool describes one tool discovered from an MCP server or agent definition.
type Tool struct {
	Name        string         `json:"name"`
	Server      string         `json:"server,omitempty"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema,omitempty"`
}

// Client discovers and invokes tools on remote HTTP MCP servers.
type Client interface {
	ListTools(ctx context.Context, endpoint string, headers map[string]string) ([]Tool, error)
	CallTool(ctx context.Context, endpoint string, headers map[string]string, toolName string, args json.RawMessage) (json.RawMessage, error)
}
