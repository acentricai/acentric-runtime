package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

type mcpSession struct {
	sessionID       string
	protocolVersion string
	stateless       bool
	expiresAt       time.Time
}

// HTTPClient implements Client over MCP Streamable HTTP (JSON-RPC 2.0 over JSON or SSE).
type HTTPClient struct {
	httpClient *http.Client
	reqSeq     atomic.Int64

	sessMu   sync.Mutex
	sessions map[string]mcpSession
}

var _ Client = (*HTTPClient)(nil)

const (
	mcpProtocolVersion  = "2025-03-26"
	maxMCPResponseBytes = 8 << 20
	maxErrorBodyBytes   = 512
	maxToolsListPages   = 50
	maxCachedSessions   = 128
	sessionCacheTTL     = 10 * time.Minute
)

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
		hc = &http.Client{Timeout: 60 * time.Second, Transport: transport}
	}
	return &HTTPClient{
		httpClient: hc,
		sessions:   make(map[string]mcpSession),
	}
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
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type httpStatusError struct {
	Status int
	Body   string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("mcp HTTP %d: %s", e.Status, e.Body)
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type initializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ClientInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"clientInfo"`
}

func (c *HTTPClient) ListTools(ctx context.Context, endpoint string, headers map[string]string) ([]Tool, error) {
	var out []Tool
	seenCursors := make(map[string]struct{})
	cursor := ""
	for page := 0; page < maxToolsListPages; page++ {
		var params any = struct{}{}
		if cursor != "" {
			params = map[string]string{"cursor": cursor}
		}
		raw, err := c.rpc(ctx, endpoint, headers, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("decode mcp tools/list: %w", err)
		}
		for _, t := range parsed.Tools {
			out = append(out, Tool{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
		}
		if parsed.NextCursor == "" {
			break
		}
		if _, dup := seenCursors[parsed.NextCursor]; dup {
			break
		}
		seenCursors[parsed.NextCursor] = struct{}{}
		cursor = parsed.NextCursor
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
	sess, err := c.ensureSession(ctx, endpoint, headers)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.doRPC(ctx, endpoint, headers, sess, method, params, true)
	if err == nil {
		return raw, nil
	}
	// Per MCP Streamable HTTP spec, HTTP 404 (or 400 on a stale stateful session) signals the
	// server expired or discarded Mcp-Session-Id: drop cache, re-initialize once, and retry.
	var hErr *httpStatusError
	if errors.As(err, &hErr) && sess.sessionID != "" && (hErr.Status == http.StatusNotFound || hErr.Status == http.StatusBadRequest) {
		c.deleteSession(endpoint, headers)
		sess, err = c.ensureSession(ctx, endpoint, headers)
		if err != nil {
			return nil, err
		}
		raw, _, err = c.doRPC(ctx, endpoint, headers, sess, method, params, true)
		return raw, err
	}
	return nil, err
}

func (c *HTTPClient) ensureSession(ctx context.Context, endpoint string, headers map[string]string) (mcpSession, error) {
	key := sessionCacheKey(endpoint, headers)
	now := time.Now()
	c.sessMu.Lock()
	if s, ok := c.sessions[key]; ok && now.Before(s.expiresAt) {
		c.sessMu.Unlock()
		return s, nil
	}
	c.sessMu.Unlock()

	var p initializeParams
	p.ProtocolVersion = mcpProtocolVersion
	p.Capabilities = map[string]any{}
	p.ClientInfo.Name = "acentric-runtime"
	p.ClientInfo.Version = "1.0.0"

	raw, respHeaders, err := c.doRPC(ctx, endpoint, headers, mcpSession{}, "initialize", p, true)
	if err != nil {
		// Auth, transport, and 5xx failures are real errors and must surface directly.
		var hErr *httpStatusError
		if errors.As(err, &hErr) && (hErr.Status == http.StatusNotFound || hErr.Status == http.StatusMethodNotAllowed || hErr.Status == http.StatusBadRequest) {
			// Minimal stateless JSON-RPC servers that do not implement `initialize`.
			s := mcpSession{stateless: true, expiresAt: now.Add(sessionCacheTTL)}
			c.putSession(key, s)
			return s, nil
		}
		var rErr *rpcMethodError
		if errors.As(err, &rErr) && rErr.Code == -32601 {
			s := mcpSession{stateless: true, expiresAt: now.Add(sessionCacheTTL)}
			c.putSession(key, s)
			return s, nil
		}
		return mcpSession{}, err
	}

	protoVer := mcpProtocolVersion
	var initRes struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &initRes) == nil && strings.TrimSpace(initRes.ProtocolVersion) != "" {
		protoVer = strings.TrimSpace(initRes.ProtocolVersion)
	}
	sess := mcpSession{
		sessionID:       strings.TrimSpace(respHeaders.Get("Mcp-Session-Id")),
		protocolVersion: protoVer,
		expiresAt:       now.Add(sessionCacheTTL),
	}
	// Complete MCP handshake with notifications/initialized (best-effort: servers return 202/204/200).
	_, _, _ = c.doRPC(ctx, endpoint, headers, sess, "notifications/initialized", nil, false)
	c.putSession(key, sess)
	return sess, nil
}

func (c *HTTPClient) putSession(key string, s mcpSession) {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	if c.sessions == nil {
		c.sessions = make(map[string]mcpSession)
	}
	if len(c.sessions) >= maxCachedSessions {
		now := time.Now()
		for k, v := range c.sessions {
			if !now.Before(v.expiresAt) {
				delete(c.sessions, k)
			}
		}
		if len(c.sessions) >= maxCachedSessions {
			for k := range c.sessions {
				delete(c.sessions, k)
				break
			}
		}
	}
	c.sessions[key] = s
}

func (c *HTTPClient) deleteSession(endpoint string, headers map[string]string) {
	key := sessionCacheKey(endpoint, headers)
	c.sessMu.Lock()
	delete(c.sessions, key)
	c.sessMu.Unlock()
}

func sessionCacheKey(endpoint string, headers map[string]string) string {
	h := sha256.New()
	h.Write([]byte(endpoint))
	h.Write([]byte{0})
	if len(headers) > 0 {
		keys := make([]string, 0, len(headers))
		for k := range headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h.Write([]byte(strings.ToLower(k)))
			h.Write([]byte{'='})
			h.Write([]byte(headers[k]))
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

type rpcMethodError struct {
	Code    int
	Message string
}

func (e *rpcMethodError) Error() string {
	return fmt.Sprintf("mcp error (%d): %s", e.Code, e.Message)
}

func (c *HTTPClient) doRPC(
	ctx context.Context,
	endpoint string,
	headers map[string]string,
	sess mcpSession,
	method string,
	params any,
	expectReply bool,
) (json.RawMessage, http.Header, error) {
	reqPayload := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	var reqID int64
	if expectReply {
		reqID = c.reqSeq.Add(1)
		reqPayload.ID = reqID
	}
	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sess.protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", sess.protocolVersion)
	}
	if sess.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sess.sessionID)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPResponseBytes+1))
	if err != nil {
		return nil, resp.Header, err
	}
	if len(respBytes) > maxMCPResponseBytes {
		return nil, resp.Header, fmt.Errorf("mcp response exceeded %d bytes", maxMCPResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.Header, &httpStatusError{
			Status: resp.StatusCode,
			Body:   truncateErrorBody(respBytes),
		}
	}
	if !expectReply || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(respBytes)) == 0 {
		return nil, resp.Header, nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var rpcResp rpcResponse
	if strings.Contains(ct, "text/event-stream") {
		parsed, err := parseSSEResponse(respBytes, reqID)
		if err != nil {
			return nil, resp.Header, err
		}
		rpcResp = parsed
	} else {
		if err := json.Unmarshal(respBytes, &rpcResp); err != nil {
			return nil, resp.Header, fmt.Errorf("decode mcp response: %w", err)
		}
	}
	if rpcResp.Error != nil {
		return nil, resp.Header, &rpcMethodError{Code: rpcResp.Error.Code, Message: rpcResp.Error.Message}
	}
	return rpcResp.Result, resp.Header, nil
}

// parseSSEResponse extracts the JSON-RPC response matching wantID from an MCP Streamable HTTP
// text/event-stream body, handling both LF and CRLF line endings, multi-line data blocks, and
// ignoring server-initiated notifications or comments that precede the response.
func parseSSEResponse(raw []byte, wantID int64) (rpcResponse, error) {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), maxMCPResponseBytes+1024)

	var dataLines []string
	var fallback *rpcResponse
	wantIDStr := fmt.Sprintf("%d", wantID)

	flush := func() (*rpcResponse, error) {
		if len(dataLines) == 0 {
			return nil, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" {
			return nil, nil
		}
		var env rpcResponse
		if err := json.Unmarshal([]byte(payload), &env); err != nil {
			return nil, nil
		}
		// Skip server notifications (no id, no result, no error).
		trimmedID := strings.TrimSpace(string(env.ID))
		if trimmedID == wantIDStr {
			return &env, nil
		}
		if (len(env.Result) > 0 || env.Error != nil) && fallback == nil {
			cp := env
			fallback = &cp
		}
		return nil, nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if match, err := flush(); err != nil {
				return rpcResponse{}, err
			} else if match != nil {
				return *match, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "data:"); ok {
			rest = strings.TrimPrefix(rest, " ")
			dataLines = append(dataLines, rest)
		}
	}
	if err := scanner.Err(); err != nil {
		return rpcResponse{}, fmt.Errorf("read mcp sse stream: %w", err)
	}
	if match, err := flush(); err != nil {
		return rpcResponse{}, err
	} else if match != nil {
		return *match, nil
	}
	if fallback != nil {
		return *fallback, nil
	}
	return rpcResponse{}, fmt.Errorf("decode mcp sse response: no JSON-RPC message found")
}

func truncateErrorBody(b []byte) string {
	if len(b) <= maxErrorBodyBytes {
		return string(b)
	}
	return string(b[:maxErrorBodyBytes]) + "...(truncated)"
}
