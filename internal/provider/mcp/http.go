// Package mcp implements a Streamable HTTP JSON-RPC 2.0 MCP client for core.MCPClient
// with optional SSRF / private-network egress blocking at dial time ([HAR-024]).
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// Options configures HTTP MCP transport and SSRF egress rules.
type Options struct {
	HTTPClient           *http.Client
	BlockPrivateNetworks bool
	// Allow are private addresses and ranges reached although private ones are blocked
	// (ACENTRIC_AGENT_NETWORK_ALLOW).
	Allow []string
}

// Client implements core.MCPClient over HTTP JSON-RPC 2.0.
type Client struct {
	httpClient *http.Client
}

var _ core.MCPClient = (*Client)(nil)

// NewClient constructs an HTTP MCP client (for custom transports or loopback tests).
func NewClient(httpClient *http.Client) *Client {
	return NewClientWithOptions(Options{HTTPClient: httpClient})
}

// NewClientWithOptions constructs an HTTP MCP client with optional private-network egress blocking.
func NewClientWithOptions(opts Options) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if opts.BlockPrivateNetworks {
			allowed := allowedPrefixes(opts.Allow)
			dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
				if err != nil {
					return nil, err
				}
				for _, ip := range ips {
					if isPrivateOrRestrictedIP(ip) && !inAny(ip, allowed) {
						return nil, fmt.Errorf("egress blocked: %s resolves to restricted address %s", host, ip.String())
					}
				}
				// Dial the first validated IP directly to prevent DNS rebinding.
				if len(ips) == 0 {
					return nil, fmt.Errorf("egress blocked: %s resolved to no addresses", host)
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
			}
		}
		hc = &http.Client{Timeout: 30 * time.Second, Transport: transport}
	}
	return &Client{httpClient: hc}
}

// allowedPrefixes are the addresses and ranges given, as ranges; what is not one is left out.
func allowedPrefixes(given []string) []netip.Prefix {
	var out []netip.Prefix
	for _, each := range given {
		each = strings.TrimSpace(each)
		if p, err := netip.ParsePrefix(each); err == nil {
			out = append(out, p.Masked())
		} else if a, err := netip.ParseAddr(each); err == nil {
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
		}
	}
	return out
}

func inAny(ip netip.Addr, prefixes []netip.Prefix) bool {
	ip = ip.Unmap()
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func isPrivateOrRestrictedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return !ip.IsValid() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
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
