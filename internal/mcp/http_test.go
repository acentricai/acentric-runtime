package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
