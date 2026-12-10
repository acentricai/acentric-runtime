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
)

// Options configures HTTP MCP transport and SSRF egress rules ([HAR-024]).
type Options struct {
	HTTPClient           *http.Client
	BlockPrivateNetworks bool
	// Allow are private addresses and ranges reached although private ones are blocked
	// (ACENTRIC_AGENT_NETWORK_ALLOW).
	Allow []string
}

// HTTPClient implements Client over HTTP JSON-RPC 2.0.
type HTTPClient struct {
	httpClient *http.Client
}

var _ Client = (*HTTPClient)(nil)

// NewClient constructs an HTTP MCP client (for custom transports or loopback tests).
func NewClient(httpClient *http.Client) *HTTPClient {
	return NewClientWithOptions(Options{HTTPClient: httpClient})
}

// NewClientWithOptions constructs an HTTP MCP client with optional private-network egress blocking.
func NewClientWithOptions(opts Options) *HTTPClient {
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
				if len(ips) == 0 {
					return nil, fmt.Errorf("egress blocked: %s resolved to no addresses", host)
				}
				// Dial validated IPs directly in order (fallback across IPv6/IPv4) to prevent DNS rebinding.
				var lastErr error
				for _, ip := range ips {
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
					lastErr = err
				}
				return nil, lastErr
			}
		}
		hc = &http.Client{Timeout: 30 * time.Second, Transport: transport}
	}
	return &HTTPClient{httpClient: hc}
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

var restrictedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // "this network" (routes to localhost on Linux)
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT / Tailscale / Alibaba Cloud IMDS
	netip.MustParsePrefix("240.0.0.0/4"),   // reserved / broadcast
	netip.MustParsePrefix("64:ff9b::/96"),  // NAT64 well-known prefix
}

func isPrivateOrRestrictedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return true
	}
	for _, p := range restrictedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

const (
	maxMCPResponseBytes = 8 << 20
	maxErrorBodyBytes   = 512
)

func (c *HTTPClient) ListTools(ctx context.Context, endpoint string, headers map[string]string) ([]Tool, error) {
	raw, err := c.rpc(ctx, endpoint, headers, "tools/list", struct{}{})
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
	out := make([]Tool, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		out = append(out, Tool{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	return out, nil
}

func (c *HTTPClient) CallTool(ctx context.Context, endpoint string, headers map[string]string, toolName string, args json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 {
		trimmed = json.RawMessage("{}")
	} else if !json.Valid(trimmed) {
		return nil, fmt.Errorf("invalid mcp tool arguments JSON for %q", toolName)
	}
	return c.rpc(ctx, endpoint, headers, "tools/call", callToolParams{
		Name:      toolName,
		Arguments: trimmed,
	})
}

func (c *HTTPClient) rpc(ctx context.Context, endpoint string, headers map[string]string, method string, params any) (json.RawMessage, error) {
	body, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  method,
		Params:  params,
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

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(respBytes) > maxMCPResponseBytes {
		return nil, fmt.Errorf("mcp response exceeded %d bytes", maxMCPResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp HTTP %d: %s", resp.StatusCode, truncateErrorBody(respBytes))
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

func truncateErrorBody(b []byte) string {
	if len(b) <= maxErrorBodyBytes {
		return string(b)
	}
	return string(b[:maxErrorBodyBytes]) + "...(truncated)"
}
