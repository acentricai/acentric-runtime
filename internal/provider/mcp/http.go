// Package mcp implements a Streamable HTTP JSON-RPC 2.0 MCP client for core.MCPClient.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// Client implements core.MCPClient over HTTP JSON-RPC 2.0.
type Client struct {
	httpClient *http.Client
}

var _ core.MCPClient = (*Client)(nil)

// NewClient constructs an HTTP MCP client.
func NewClient(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{httpClient: httpClient}
}

func (c *Client) ListTools(ctx context.Context, endpoint string, headers map[string]string) ([]core.MCPTool, error) {
	raw, err := c.rpc(ctx, endpoint, headers, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode mcp tools/list: %w", err)
	}
	out := make([]core.MCPTool, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		out = append(out, core.MCPTool{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	return out, nil
}

func (c *Client) CallTool(ctx context.Context, endpoint string, headers map[string]string, toolName string, args json.RawMessage) (json.RawMessage, error) {
	var parsedArgs any = map[string]any{}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &parsedArgs)
	}
	return c.rpc(ctx, endpoint, headers, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": parsedArgs,
	})
}

func (c *Client) rpc(ctx context.Context, endpoint string, headers map[string]string, method string, params any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp HTTP %d: %s", resp.StatusCode, string(respBytes))
	}
	var rpcResp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &rpcResp); err != nil {
		return nil, fmt.Errorf("decode mcp response: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("mcp error (%d): %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}
