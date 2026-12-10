package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestHTTPClientListAndCallTools(t *testing.T) {
	ctx := context.Background()
	var gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "sum",
							"description": "Adds two numbers",
							"inputSchema": map[string]any{"type": "object"},
						},
					},
				},
			})
		case "tools/call":
			if req.Params["name"] == "fail" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"error":   map[string]any{"code": -32000, "message": "tool boom"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  map[string]any{"answer": 42, "echo": req.Params["arguments"]},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.Client())
	headers := map[string]string{"Authorization": "Bearer secret-123"}

	tools, err := client.ListTools(ctx, srv.URL, headers)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if gotAuth != "Bearer secret-123" {
		t.Fatalf("Authorization header = %q, want Bearer secret-123", gotAuth)
	}
	if len(tools) != 1 || tools[0].Name != "sum" || tools[0].Description != "Adds two numbers" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	res, err := client.CallTool(ctx, srv.URL, headers, "sum", json.RawMessage(`{"a":20,"b":22}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	var out struct {
		Answer int `json:"answer"`
	}
	if err := json.Unmarshal(res, &out); err != nil || out.Answer != 42 {
		t.Fatalf("CallTool result = %s, err=%v", string(res), err)
	}

	// JSON-RPC error responses are surfaced cleanly.
	if _, err := client.CallTool(ctx, srv.URL, nil, "fail", nil); err == nil || !strings.Contains(err.Error(), "tool boom") {
		t.Fatalf("expected JSON-RPC error, got %v", err)
	}
}

func TestHTTPClientPrivateNetworkBlockingAndAllowlist(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"tools": []any{}},
		})
	}))
	defer srv.Close()

	// Blocking private networks refuses loopback httptest server.
	blocked := NewClientWithOptions(Options{BlockPrivateNetworks: true})
	if _, err := blocked.ListTools(ctx, srv.URL, nil); err == nil || !strings.Contains(err.Error(), "egress blocked") {
		t.Fatalf("expected egress blocked error, got %v", err)
	}

	// Explicitly allowlisting loopback permits the request.
	allowed := NewClientWithOptions(Options{
		BlockPrivateNetworks: true,
		Allow:                []string{"127.0.0.0/8", "::1"},
	})
	if tools, err := allowed.ListTools(ctx, srv.URL, nil); err != nil || len(tools) != 0 {
		t.Fatalf("allowlisted ListTools = (%+v, %v), want empty slice + nil error", tools, err)
	}
}

func TestHardeningRestrictedIPsPrecisionAndErrors(t *testing.T) {
	// 1. SSRF restricted IP ranges (including CGNAT, 0.0.0.0/8, IMDS, NAT64, IPv4-mapped IPv6).
	cases := []struct {
		ip         string
		restricted bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"10.0.0.1", true},
		{"169.254.169.254", true},
		{"100.64.0.1", true},
		{"100.100.100.200", true},
		{"0.0.0.0", true},
		{"0.1.2.3", true},
		{"240.0.0.1", true},
		{"64:ff9b::10.0.0.1", true},
		{"::ffff:127.0.0.1", true},
		{"8.8.8.8", false},
		{"2606:4700:4700::1111", false},
	}
	for _, tc := range cases {
		addr := netip.MustParseAddr(tc.ip)
		if got := isPrivateOrRestrictedIP(addr); got != tc.restricted {
			t.Fatalf("isPrivateOrRestrictedIP(%s) = %v, want %v", tc.ip, got, tc.restricted)
		}
	}

	// 2. CallTool preserves exact 64-bit integers and rejects malformed JSON args.
	var receivedRaw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/err" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(strings.Repeat("x", 2048)))
			return
		}
		var body struct {
			Params struct {
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		receivedRaw = string(body.Params.Arguments)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"ok": true}})
	}))
	defer srv.Close()

	client := NewClient(srv.Client())
	if _, err := client.CallTool(context.Background(), srv.URL, nil, "id_tool", json.RawMessage(`{"id":9007199254740993}`)); err != nil {
		t.Fatalf("CallTool int64: %v", err)
	}
	if !strings.Contains(receivedRaw, "9007199254740993") {
		t.Fatalf("int64 precision lost in CallTool arguments: %s", receivedRaw)
	}
	if _, err := client.CallTool(context.Background(), srv.URL, nil, "bad", json.RawMessage(`{invalid`)); err == nil {
		t.Fatal("expected error for malformed CallTool JSON args")
	}

	// 3. Non-2xx error body is truncated.
	_, err := client.ListTools(context.Background(), srv.URL+"/err", nil)
	if err == nil || !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "...(truncated)") {
		t.Fatalf("expected truncated 502 error, got %v", err)
	}
}

func TestStreamableHTTPSSEHandshakePaginationAndSessionExpiry(t *testing.T) {
	ctx := context.Background()
	var initCount, initializedCount int
	activeSession := ""
	expireNext := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Enforce MCP Streamable HTTP Accept header requirement (like real SDK servers).
		acc := r.Header.Get("Accept")
		if !strings.Contains(acc, "application/json") || !strings.Contains(acc, "text/event-stream") {
			w.WriteHeader(http.StatusNotAcceptable)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","error":{"code":-32000,"message":"Not Acceptable"}}`))
			return
		}
		if r.Header.Get("Authorization") == "Bearer bad" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`unauthorized`))
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			initCount++
			activeSession = "sess-" + string(rune('0'+initCount))
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Mcp-Session-Id", activeSession)
			// Use CRLF endings and include an SSE comment, matching DeepWiki/SDK servers.
			_, _ = w.Write([]byte(": keepalive\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"protocolVersion\":\"2025-03-26\",\"capabilities\":{\"tools\":{}}}}\r\n\r\n"))
		case "notifications/initialized":
			if r.Header.Get("Mcp-Session-Id") != activeSession {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			initializedCount++
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != activeSession {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`session not found`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if req.Params["cursor"] == "p2" {
				_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"tools\":[{\"name\":\"t2\",\"description\":\"Page 2\",\"inputSchema\":{\"type\":\"object\"}}]}}\n\n"))
				return
			}
			// Emit a server notification before the actual response to test ID matching.
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"tools\":[{\"name\":\"t1\",\"description\":\"Page 1\",\"inputSchema\":{\"type\":\"object\"}}],\"nextCursor\":\"p2\"}}\n\n"))
		case "tools/call":
			if expireNext {
				expireNext = false
				activeSession = "expired"
			}
			if r.Header.Get("Mcp-Session-Id") != activeSession {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`session expired`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok-from-" + activeSession + "\"}]}}\n\n"))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.Client())

	// 1. 401 on initialize surfaces directly as an error (never downgraded to stateless).
	if _, err := client.ListTools(ctx, srv.URL, map[string]string{"Authorization": "Bearer bad"}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 auth error, got %v", err)
	}

	// 2. Paginated SSE tools/list initializes once and collects both pages.
	tools, err := client.ListTools(ctx, srv.URL, nil)
	if err != nil {
		t.Fatalf("ListTools SSE: %v", err)
	}
	if len(tools) != 2 || tools[0].Name != "t1" || tools[1].Name != "t2" {
		t.Fatalf("unexpected paginated tools: %+v", tools)
	}
	if initCount != 1 || initializedCount != 1 {
		t.Fatalf("expected 1 initialize + 1 initialized, got %d / %d", initCount, initializedCount)
	}

	// 3. CallTool reuses cached session without re-initializing.
	res, err := client.CallTool(ctx, srv.URL, nil, "t1", json.RawMessage(`{}`))
	if err != nil || !strings.Contains(string(res), "ok-from-sess-1") {
		t.Fatalf("CallTool cached session = (%s, %v)", string(res), err)
	}
	if initCount != 1 {
		t.Fatalf("expected cached session reuse, initCount=%d", initCount)
	}

	// 4. Expired session (HTTP 404) automatically re-initializes once and succeeds.
	expireNext = true
	res, err = client.CallTool(ctx, srv.URL, nil, "t1", json.RawMessage(`{}`))
	if err != nil || !strings.Contains(string(res), "ok-from-sess-2") {
		t.Fatalf("CallTool after expiry = (%s, %v)", string(res), err)
	}
	if initCount != 2 || initializedCount != 2 {
		t.Fatalf("expected re-initialize on 404 expiry, got init=%d initialized=%d", initCount, initializedCount)
	}
}
